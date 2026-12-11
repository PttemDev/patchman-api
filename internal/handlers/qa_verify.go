package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"patchman-be/internal/models"
	"patchman-be/internal/notecards"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// Fix verification (CR_QA_P4_RFC §1). After findings were posted and the
// author pushed, a person's agent checks each open finding against the
// changes since the reviewed commit and gives a verdict. Replies and thread
// resolution go to GitLab / GitHub only on a person's click, under their
// own name.

var verifyVerdicts = map[string]bool{"fixed": true, "not_fixed": true, "partly": true, "obsolete": true}

// verifySrc is one posted review at an older commit with findings still open.
type verifySrc struct {
	review *models.MRReview
	open   []models.ReviewFinding
}

// verifySources: every posted review of the MR made at a commit older than
// head ("" head = any) that still has open findings, newest first (by
// creation: saving verdicts must not reorder them). A fix check covers all of
// them (QA_MR_LOOP_RFC Q1.a); a new one is stored under the first, the
// primary (unique per review + head; looked up per MR + head).
func (h *QARadarHandler) verifySources(linkID string, iid int64, head string) []verifySrc {
	var rows []models.MRReview
	h.db.Where("link_id = ? AND iid = ? AND status = ?", linkID, iid, "posted").Order("created_at DESC").Find(&rows)
	out := []verifySrc{}
	for i := range rows {
		if head != "" && rows[i].HeadSHA == head {
			continue
		}
		open := []models.ReviewFinding{}
		for _, f := range reviewFindings(&rows[i]) {
			if f.FindingOpen() {
				open = append(open, f)
			}
		}
		if len(open) > 0 {
			out = append(out, verifySrc{review: &rows[i], open: open})
		}
	}
	return out
}

// verifyRef is a finding's id inside a fix check: the bare id for the
// primary review (as before multi-review checks) and "<reviewId>/<id>" for
// the others — finding ids are only unique within one review.
func verifyRef(primaryID, reviewID, findingID string) string {
	if reviewID == primaryID {
		return findingID
	}
	return reviewID + "/" + findingID
}

// splitVerifyRef reverses verifyRef.
func splitVerifyRef(primaryID, ref string) (reviewID, findingID string) {
	if i := strings.LastIndex(ref, "/"); i > 0 {
		return ref[:i], ref[i+1:]
	}
	return primaryID, ref
}

// verifyReviews loads the posted reviews of one MR a fix check points at,
// by id, with their findings (cached per call).
type verifyReviews struct {
	h      *QARadarHandler
	linkID string
	iid    int64
	rows   map[string]*models.MRReview
	fs     map[string][]models.ReviewFinding
}

func (h *QARadarHandler) newVerifyReviews(linkID string, iid int64) *verifyReviews {
	return &verifyReviews{h: h, linkID: linkID, iid: iid, rows: map[string]*models.MRReview{}, fs: map[string][]models.ReviewFinding{}}
}

// finding returns the review and the index of one of its findings (-1 = unknown).
func (vr *verifyReviews) finding(reviewID, findingID string) (*models.MRReview, int) {
	r, ok := vr.rows[reviewID]
	if !ok {
		var row models.MRReview
		if err := vr.h.db.Where("id = ? AND link_id = ? AND iid = ?", reviewID, vr.linkID, vr.iid).First(&row).Error; err != nil {
			vr.rows[reviewID] = nil
			return nil, -1
		}
		r = &row
		vr.rows[reviewID] = r
		vr.fs[reviewID] = reviewFindings(r)
	}
	if r == nil {
		return nil, -1
	}
	for i, f := range vr.fs[reviewID] {
		if f.ID == findingID {
			return r, i
		}
	}
	return r, -1
}

// save writes back every loaded review's findings.
func (vr *verifyReviews) save() {
	for id, r := range vr.rows {
		if r != nil {
			setReviewFindings(r, vr.fs[id])
			vr.h.db.Save(r)
		}
	}
}

// compareFiles: files changed between two commits (the diff since the
// reviewed commit), secret-redacted by the caller.
func (lc *linkCtx) compareFiles(ctx context.Context, from, to string) ([]mrFile, error) {
	out := []mrFile{}
	if isGitHub(lc.conn) {
		repo, err := lc.ghRepo(ctx)
		if err != nil {
			return nil, err
		}
		var raw struct {
			Files []struct {
				Filename         string `json:"filename"`
				PreviousFilename string `json:"previous_filename"`
				Status           string `json:"status"`
				Patch            string `json:"patch"`
			} `json:"files"`
		}
		if _, err := lc.f.get(ctx, lc.f.h.ghBase(lc.conn)+repo+"/compare/"+from+"..."+to, &raw); err != nil {
			return nil, err
		}
		for _, f := range raw.Files {
			out = append(out, mrFile{Path: f.Filename, OldPath: f.PreviousFilename, Status: f.Status, Diff: f.Patch})
		}
		return out, nil
	}
	var raw struct {
		Diffs []struct {
			OldPath     string `json:"old_path"`
			NewPath     string `json:"new_path"`
			NewFile     bool   `json:"new_file"`
			DeletedFile bool   `json:"deleted_file"`
			Diff        string `json:"diff"`
		} `json:"diffs"`
	}
	u := lc.f.glBase + projectPath(lc.link.GitProject) + "/repository/compare?straight=true&from=" + from + "&to=" + to
	if _, err := lc.f.get(ctx, u, &raw); err != nil {
		return nil, err
	}
	for _, d := range raw.Diffs {
		st := "modified"
		if d.NewFile {
			st = "added"
		} else if d.DeletedFile {
			st = "deleted"
		}
		f := mrFile{Path: d.NewPath, Status: st, Diff: d.Diff}
		if d.OldPath != d.NewPath {
			f.OldPath = d.OldPath
		}
		out = append(out, f)
	}
	return out, nil
}

// threadResolved reads a GitLab discussion's resolved flag (nil = unknown).
func (lc *linkCtx) threadResolved(ctx context.Context, iid int64, discussionID string) *bool {
	if isGitHub(lc.conn) || discussionID == "" {
		return nil
	}
	var d struct {
		Notes []struct {
			Resolvable bool `json:"resolvable"`
			Resolved   bool `json:"resolved"`
		} `json:"notes"`
	}
	if _, err := lc.f.get(ctx, lc.mrBase(iid)+"/discussions/"+discussionID, &d); err != nil || len(d.Notes) == 0 || !d.Notes[0].Resolvable {
		return nil
	}
	v := d.Notes[0].Resolved
	return &v
}

// VerifyContext — GET /api/qa/verify-context?linkId=&iid=&claim=1: the open
// findings of the last posted review, what changed since it, and the team's
// review guide.
func (h *QARadarHandler) VerifyContext(c *gin.Context) {
	userID := c.GetString("userID")
	iid, ok := mrIID(c, c.Query("iid"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	lc, ok := h.linkAccess(ctx, c, userID, c.Query("linkId"))
	if !ok {
		return
	}
	snap, err := lc.snapshot(ctx, iid, false)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	srcs := h.verifySources(lc.link.ID, iid, snap.HeadSHA)
	if len(srcs) == 0 {
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"nothingToVerify": true, "mr": gin.H{"iid": iid, "headSha": snap.HeadSHA, "title": snap.Title}}})
		return
	}
	// One fix check per MR + head: an existing one keeps its primary review,
	// so the bare finding ids the agent gets resolve the same way at submit.
	var v models.MRVerification
	found := false
	if q := h.db.Where("link_id = ? AND iid = ? AND head_sha = ?", lc.link.ID, iid, snap.HeadSHA).Limit(1).Find(&v); q.Error == nil && q.RowsAffected > 0 {
		found = true
	}
	primaryID := srcs[0].review.ID
	if found {
		primaryID = v.ReviewID
	}
	// The changes since the oldest reviewed commit cover every open finding.
	fromSHA := srcs[len(srcs)-1].review.HeadSHA
	redactions := 0
	red := func(s string) string {
		o, n := notecards.Redact(s)
		redactions += n
		return o
	}
	// A rebase / force-push can drop the reviewed commit: then the agent gets
	// the findings and a note to read the whole MR diff instead.
	compareNote := ""
	files, err := lc.compareFiles(ctx, fromSHA, snap.HeadSHA)
	if err != nil {
		files = nil
		compareNote = "The changes since the reviewed commit could not be read (the branch was probably rebased or force-pushed). Read the MR's current diff with qa_mr_context (without claim) and judge each finding against it."
	}
	kept, omitted := []mrFile{}, []string{}
	budget := reviewDiffBudget
	for _, f := range files {
		d := red(f.Diff)
		if len(d) > reviewFileBudget {
			d, f.Truncated = d[:reviewFileBudget], true
		}
		if budget-len(d) < 0 {
			omitted = append(omitted, f.Path)
			continue
		}
		budget -= len(d)
		f.Diff = d
		kept = append(kept, f)
	}
	threads, posted := h.agentThreads(ctx, lc, iid)
	fs := []gin.H{}
	for _, s := range srcs {
		for _, f := range s.open {
			item := gin.H{"id": verifyRef(primaryID, s.review.ID, f.ID), "severity": f.Severity, "file": f.File, "line": f.Line, "title": f.Title, "body": f.Body, "suggestion": f.Suggestion, "raisedAt": s.review.HeadSHA}
			if th := threadOf(threads, f.NoteID); th != nil && th.Resolved != nil {
				item["threadResolved"] = *th.Resolved
			} else if v := lc.threadResolved(ctx, iid, f.NoteID); v != nil {
				item["threadResolved"] = *v
			}
			addReplies(item, threads, f.NoteID, posted.author, red)
			if f.Verdict != "" {
				item["previousVerdict"] = f.Verdict
			}
			fs = append(fs, item)
		}
	}
	out := gin.H{
		"link":         gin.H{"id": lc.link.ID, "project": lc.link.GitProject, "provider": providerOf(lc.conn)},
		"mr":           gin.H{"iid": iid, "title": red(snap.Title), "headSha": snap.HeadSHA, "webUrl": snap.WebURL, "author": snap.Author},
		"reviewId":     primaryID,
		"fromSha":      fromSHA,
		"findings":     fs,
		"files":        kept,
		"omittedFiles": omitted,
		"verdicts":     []string{"fixed", "not_fixed", "partly", "obsolete"},
		"guidance":     "For each finding decide from the changes made after the commit it was raised at (raisedAt; the diff below may start earlier when several reviews are open): fixed (the problem is gone), not_fixed (still there), partly (improved but not done) or obsolete (the code it was about was removed or rewritten so it no longer applies). Give one line of evidence (file:line or what changed). Don't raise new findings here." + threadGuidance,
	}
	if threads != nil {
		if cs := commentsSince(threads.general, reviewPostedTime(srcs[0].review)); len(cs) > 0 {
			out["comments"] = agentNotes(cs, agentCommentCount, red)
		}
	}
	if compareNote != "" {
		out["compareNote"] = compareNote
	}
	vpaths := append(filePaths(kept), omitted...)
	for _, s := range srcs {
		for _, f := range s.open {
			vpaths = append(vpaths, f.File)
		}
	}
	rules, rn, _ := h.composeRulesFor(ctx, c, userID, lc, snap, vpaths)
	redactions += rn
	applyRules(out, rules)
	if c.Query("claim") == "1" {
		rechecking := found && h.recheckFresh(&v)
		switch {
		case rechecking && v.RecheckBy == userID:
			// A person asked for a re-check (D2): their agent takes it; the
			// earlier verdicts stay until it submits.
			now := h.now()
			v.RecheckAt = &now
			if err := h.db.Model(&v).Update("recheck_at", now).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to claim"})
				return
			}
			h.saveRules(rules, "", v.ID)
			out["verification"] = gin.H{"id": v.ID, "status": v.Status, "claimed": true, "recheck": true}
		case rechecking:
			out["verification"] = gin.H{"id": v.ID, "status": v.Status, "claimed": false, "note": "Another person's agent is re-checking this commit"}
		case found && v.Status != "claimed":
			out["verification"] = gin.H{"id": v.ID, "status": v.Status, "claimed": false, "note": "This commit was already verified; a person can ask for a re-check in the Hub"}
		case found && v.ClaimedBy != userID && h.now().Sub(v.UpdatedAt) < reviewClaimTTL:
			out["verification"] = gin.H{"id": v.ID, "status": v.Status, "claimed": false, "note": "Another person's agent is verifying this commit"}
		default:
			if !found {
				v = models.MRVerification{ID: uuid.NewString(), WorkspaceID: lc.ws, LinkID: lc.link.ID, IID: iid, ReviewID: primaryID, FromSHA: fromSHA, HeadSHA: snap.HeadSHA}
			}
			v.Status, v.ClaimedBy, v.Agent = "claimed", userID, noteAgent(c)
			if err := h.db.Save(&v).Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to claim"})
				return
			}
			h.saveRules(rules, "", v.ID)
			out["verification"] = gin.H{"id": v.ID, "status": v.Status, "claimed": true}
			invalidateQACaches(userID, lc.ws)
		}
	} else {
		h.recordContextRules(userID, rules, lc.link.ID, iid, snap.HeadSHA, true)
	}
	out["redactions"] = redactions
	h.audit(userID, srcs[0].review, lc.link.ID, iid, snap.HeadSHA, "verify_context", noteAgent(c), "", fmt.Sprintf("%d findings, %d files", len(fs), len(kept)))
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func verificationDTO(v *models.MRVerification) gin.H {
	vs := []models.FindingVerdict{}
	if v.VerdictsJSON != "" {
		_ = json.Unmarshal([]byte(v.VerdictsJSON), &vs)
	}
	counts := map[string]int{}
	for _, x := range vs {
		counts[x.Verdict]++
	}
	return gin.H{"id": v.ID, "linkId": v.LinkID, "iid": v.IID, "reviewId": v.ReviewID, "fromSha": v.FromSHA, "headSha": v.HeadSHA,
		"status": v.Status, "claimedBy": v.ClaimedBy, "agent": v.Agent, "model": v.Model, "summary": v.Summary,
		"verdicts": vs, "counts": counts, "rules": rulesOf(v.RulesJSON), "createdAt": v.CreatedAt, "updatedAt": v.UpdatedAt,
		"recheckBy": v.RecheckBy, "recheckAt": v.RecheckAt}
}

// recheckFresh: a re-check a person asked for is running (its claim has not
// expired).
func (h *QARadarHandler) recheckFresh(v *models.MRVerification) bool {
	return v.RecheckBy != "" && v.RecheckAt != nil && h.now().Sub(*v.RecheckAt) < reviewClaimTTL
}

// mergeVerdicts puts new verdicts into a check's rows (D2). A resolved row
// stays as it is; any other row takes the new verdict and evidence, and a
// replied row can be applied again. A changed verdict keeps the old one in
// Previous. Rows the new verdicts don't name stay.
func mergeVerdicts(vs, in []models.FindingVerdict) []models.FindingVerdict {
	pos := map[string]int{}
	for i := range vs {
		pos[vs[i].FindingID] = i
	}
	for _, x := range in {
		i, ok := pos[x.FindingID]
		if !ok {
			pos[x.FindingID] = len(vs)
			vs = append(vs, x)
			continue
		}
		old := vs[i]
		if old.Applied == "resolved" {
			continue
		}
		x.Previous = old.Previous
		if old.Verdict != "" && old.Verdict != x.Verdict {
			x.Previous = old.Verdict
		}
		vs[i] = x
	}
	return vs
}

// unapplied: some row still waits for a person's Resolve / Reply.
func unapplied(vs []models.FindingVerdict) bool {
	for _, x := range vs {
		if x.Applied == "" {
			return true
		}
	}
	return false
}

type verifySubmitInput struct {
	Summary  string `json:"summary"`
	Model    string `json:"model"`
	Verdicts []struct {
		FindingID string `json:"findingId"`
		Verdict   string `json:"verdict"`
		Evidence  string `json:"evidence"`
	} `json:"verdicts"`
}

// SubmitVerification — POST /api/qa/verifications/:id/submit (the claimer).
func (h *QARadarHandler) SubmitVerification(c *gin.Context) {
	userID := c.GetString("userID")
	var v models.MRVerification
	if !qaLoad(h.db, c, userID, c.Param("id"), &v, ViewerRole, "Verification not found") {
		return
	}
	recheck := v.RecheckBy != "" && v.RecheckBy == userID
	if !recheck {
		switch {
		case h.recheckFresh(&v):
			c.JSON(http.StatusConflict, gin.H{"error": "Another person's agent is re-checking this commit"})
			return
		case v.ClaimedBy != userID:
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the person who claimed this check can submit it"})
			return
		case v.Status == "applied":
			c.JSON(http.StatusConflict, gin.H{"error": "This check was already applied; ask for a re-check in the Hub to run it again"})
			return
		}
	}
	var in verifySubmitInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	vr := h.newVerifyReviews(v.LinkID, v.IID)
	r, _ := vr.finding(v.ReviewID, "")
	if r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "The review is gone"})
		return
	}
	out := []models.FindingVerdict{}
	for i, x := range in.Verdicts {
		if !verifyVerdicts[x.Verdict] {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("verdict %d: must be fixed, not_fixed, partly or obsolete", i+1)})
			return
		}
		rid, fid := splitVerifyRef(v.ReviewID, x.FindingID)
		fr, idx := vr.finding(rid, fid)
		if fr == nil || idx < 0 || fr.HeadSHA == v.HeadSHA || vr.fs[rid][idx].Status != "posted" {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("verdict %d: unknown finding %q", i+1, x.FindingID)})
			return
		}
		if vr.fs[rid][idx].Resolved {
			continue // a person already closed it: nothing to judge
		}
		ev, _ := capRunes(strings.TrimSpace(x.Evidence), 1000)
		ev, _ = notecards.Redact(ev)
		out = append(out, models.FindingVerdict{FindingID: x.FindingID, ReviewID: rid, Verdict: x.Verdict, Evidence: ev})
		vr.fs[rid][idx].Verdict, vr.fs[rid][idx].VerifiedSHA = x.Verdict, v.HeadSHA
	}
	var prev []models.FindingVerdict
	if v.VerdictsJSON != "" {
		_ = json.Unmarshal([]byte(v.VerdictsJSON), &prev)
	}
	all := mergeVerdicts(prev, out)
	b, _ := json.Marshal(all)
	v.VerdictsJSON = string(b)
	if v.Status != "applied" || unapplied(all) {
		v.Status = "submitted"
	}
	v.RecheckBy, v.RecheckAt = "", nil
	v.Summary, _ = capRunes(in.Summary, reviewTextCap)
	v.Summary, _ = notecards.Redact(v.Summary)
	v.Model, _ = capRunes(strings.TrimSpace(in.Model), 100)
	if a := noteAgent(c); a != "" {
		v.Agent = a
	}
	vr.save()
	h.db.Save(&v)
	invalidateQACaches(userID, v.WorkspaceID)
	action := "verify_submit"
	if recheck {
		action = "verify_recheck"
	}
	h.audit(userID, r, v.LinkID, v.IID, v.HeadSHA, action, v.Agent, v.Model, fmt.Sprintf("%d verdicts", len(out)))
	vc := map[string]int{}
	for _, x := range out {
		vc[x.Verdict]++
	}
	recordMREvent(h.db, v.WorkspaceID, v.LinkID, v.IID, v.HeadSHA, "round_checked", userID, v.Agent, gin.H{"kind": "verify", "verdicts": vc})
	c.JSON(http.StatusOK, gin.H{"data": verificationDTO(&v)})
}

// ListVerifications — GET /api/qa/verifications?linkId=&iid=.
func (h *QARadarHandler) ListVerifications(c *gin.Context) {
	userID := c.GetString("userID")
	linkID := c.Query("linkId")
	if !h.canSeeLink(userID, linkID, nil) {
		c.JSON(http.StatusOK, gin.H{"data": []gin.H{}})
		return
	}
	var l models.QAProjectLink
	if !qaLoad(h.db, c, userID, linkID, &l, ViewerRole, "Link not found") {
		return
	}
	var rows []models.MRVerification
	h.db.Where("link_id = ? AND iid = ?", linkID, c.Query("iid")).Order("updated_at DESC").Limit(20).Find(&rows)
	out := make([]gin.H, 0, len(rows))
	for i := range rows {
		out = append(out, verificationDTO(&rows[i]))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

type verifyApplyInput struct {
	Resolve []string `json:"resolve"` // finding ids judged fixed / obsolete: reply + resolve the thread
	Reply   []string `json:"reply"`   // finding ids judged not_fixed / partly: reply with the evidence
}

// ApplyVerification — POST /api/qa/verifications/:id/apply: the person's
// click that sends the replies (and resolves GitLab threads of fixed
// findings) under their own name.
func (h *QARadarHandler) ApplyVerification(c *gin.Context) {
	userID := c.GetString("userID")
	var v models.MRVerification
	if !qaLoad(h.db, c, userID, c.Param("id"), &v, ViewerRole, "Verification not found") {
		return
	}
	var in verifyApplyInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 60*time.Second)
	defer cancel()
	lc, ok := h.linkAccess(ctx, c, userID, v.LinkID)
	if !ok {
		return
	}
	vr := h.newVerifyReviews(v.LinkID, v.IID)
	r, _ := vr.finding(v.ReviewID, "")
	if r == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "The review is gone"})
		return
	}
	if !canApprove(r, userID, lc.me) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only the MR's author, its reviewers or the review's owner can apply a fix check"})
		return
	}
	if !lc.ownIdentity(userID) {
		c.JSON(http.StatusForbidden, gin.H{"error": errNotYourIdentity})
		return
	}
	// Like posting a stale review: verdicts are about one commit.
	if snap, err := lc.snapshot(ctx, v.IID, false); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	} else if snap.HeadSHA != v.HeadSHA {
		c.JSON(http.StatusConflict, gin.H{"error": "The MR got new commits since this fix check; run it again"})
		return
	}
	var vs []models.FindingVerdict
	_ = json.Unmarshal([]byte(v.VerdictsJSON), &vs)
	want := map[string]string{}
	for _, id := range in.Resolve {
		want[id] = "resolve"
	}
	for _, id := range in.Reply {
		want[id] = "reply"
	}
	short := v.HeadSHA
	if len(short) > 8 {
		short = short[:8]
	}
	sent, failed := 0, 0
	resolved := [][2]string{} // review id, finding id
	for i := range vs {
		action := want[vs[i].FindingID]
		if action == "" || vs[i].Applied != "" {
			continue
		}
		rid, fid := splitVerifyRef(v.ReviewID, vs[i].FindingID)
		if vs[i].ReviewID != "" {
			rid = vs[i].ReviewID
		}
		fr, fi := vr.finding(rid, fid)
		// Only posted findings have a thread to reply on: verdicts on
		// unposted ones (rounds, Q1.b) never reach GitLab / GitHub.
		if fr == nil || fi < 0 || vr.fs[rid][fi].Status != "posted" {
			continue
		}
		if !canApprove(fr, userID, lc.me) {
			vs[i].ApplyError = "Only the MR's author, its reviewers or that review's owner can apply this verdict"
			failed++
			continue
		}
		f := &vr.fs[rid][fi]
		var body string
		if action == "resolve" {
			if vs[i].Verdict != "fixed" && vs[i].Verdict != "obsolete" {
				continue
			}
			body = fmt.Sprintf("✅ Verified %s in %s: %s\n\n_PatchMan fix check, applied by a person_", strings.ReplaceAll(vs[i].Verdict, "_", " "), short, vs[i].Evidence)
		} else {
			if vs[i].Verdict != "not_fixed" && vs[i].Verdict != "partly" {
				continue
			}
			body = fmt.Sprintf("🔁 Still open in %s (%s): %s\n\n_PatchMan fix check, applied by a person_", short, strings.ReplaceAll(vs[i].Verdict, "_", " "), vs[i].Evidence)
		}
		if err := lc.replyThread(ctx, v.IID, f, body, action == "resolve"); err != nil {
			vs[i].ApplyError, _ = capRunes(err.Error(), 300)
			failed++
			continue
		}
		if action == "resolve" {
			vs[i].Applied = "resolved"
			resolved = append(resolved, [2]string{rid, fid})
		} else {
			vs[i].Applied = "replied"
		}
		vs[i].ApplyError = ""
		sent++
	}
	// Re-read the check before writing: a re-check submit may have landed
	// while GitLab / GitHub answered; only this click's rows change.
	touched := map[string]models.FindingVerdict{}
	for _, x := range vs {
		if want[x.FindingID] != "" {
			touched[x.FindingID] = x
		}
	}
	var fresh models.MRVerification
	if err := h.db.First(&fresh, "id = ?", v.ID).Error; err == nil {
		var cur []models.FindingVerdict
		_ = json.Unmarshal([]byte(fresh.VerdictsJSON), &cur)
		for i := range cur {
			if x, ok := touched[cur[i].FindingID]; ok && cur[i].Applied == "" {
				cur[i].Applied, cur[i].ApplyError = x.Applied, x.ApplyError
			}
		}
		vs, v = cur, fresh
	}
	b, _ := json.Marshal(vs)
	v.VerdictsJSON = string(b)
	if sent > 0 {
		v.Status = "applied"
	}
	// Mark the resolved findings on freshly read reviews (same reason).
	if len(resolved) > 0 {
		fr := h.newVerifyReviews(v.LinkID, v.IID)
		for _, x := range resolved {
			if _, i := fr.finding(x[0], x[1]); i >= 0 {
				fr.fs[x[0]][i].Resolved = true
			}
		}
		fr.save()
	}
	h.db.Model(&v).Updates(map[string]any{"verdicts_json": v.VerdictsJSON, "status": v.Status})
	if sent > 0 {
		h.endIdleRechecks(v.LinkID, v.IID)
	}
	invalidateQACaches(userID, v.WorkspaceID)
	h.audit(userID, r, v.LinkID, v.IID, v.HeadSHA, "verify_apply", "", "", fmt.Sprintf("%d sent, %d failed", sent, failed))
	if sent > 0 {
		recordMREvent(h.db, v.WorkspaceID, v.LinkID, v.IID, v.HeadSHA, "verdicts_applied", userID, "", gin.H{"sent": sent})
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"verification": verificationDTO(&v), "sent": sent, "failed": failed}})
}

// replyThread replies to a finding's thread and, with resolve, resolves it
// (GitLab). GitHub: a reply to the review comment (or a new comment);
// GitHub threads are not resolved from here.
func (lc *linkCtx) replyThread(ctx context.Context, iid int64, f *models.ReviewFinding, body string, resolve bool) error {
	n := strconv.FormatInt(iid, 10)
	if isGitHub(lc.conn) {
		repo, err := lc.ghRepo(ctx)
		if err != nil {
			return err
		}
		base := lc.f.h.ghBase(lc.conn) + repo
		if f.Inline && f.NoteID != "" {
			b, st, err := lc.f.send(ctx, http.MethodPost, base+"/pulls/"+n+"/comments/"+f.NoteID+"/replies", map[string]any{"body": body})
			if err == nil && st/100 == 2 {
				return nil
			}
			if err == nil {
				_ = b
			}
		}
		b, st, err := lc.f.send(ctx, http.MethodPost, base+"/issues/"+n+"/comments", map[string]any{"body": "> " + f.Title + "\n\n" + body})
		if err != nil {
			return err
		}
		if st/100 != 2 {
			return fmt.Errorf("github %d: %s", st, remoteMessage(b))
		}
		return nil
	}
	mr := lc.mrBase(iid)
	if f.NoteID == "" {
		b, st, err := lc.f.send(ctx, http.MethodPost, mr+"/discussions", map[string]any{"body": "> " + f.Title + "\n\n" + body})
		if err != nil {
			return err
		}
		if st/100 != 2 {
			return fmt.Errorf("gitlab %d: %s", st, remoteMessage(b))
		}
		return nil
	}
	b, st, err := lc.f.send(ctx, http.MethodPost, mr+"/discussions/"+f.NoteID+"/notes", map[string]any{"body": body})
	if err != nil {
		return err
	}
	if st/100 != 2 {
		return fmt.Errorf("gitlab %d: %s", st, remoteMessage(b))
	}
	if resolve {
		b, st, err = lc.f.send(ctx, http.MethodPut, mr+"/discussions/"+f.NoteID+"?resolved=true", nil)
		if err != nil {
			return err
		}
		if st/100 != 2 {
			return fmt.Errorf("replied, but resolving failed: gitlab %d: %s", st, remoteMessage(b))
		}
	}
	return nil
}
