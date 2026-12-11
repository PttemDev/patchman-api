package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"patchman-be/internal/jira"
	"patchman-be/internal/models"
	"patchman-be/internal/notecards"
	"patchman-be/internal/qalink"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Rounds (QA_MR_LOOP_RFC Q1.b): every push to an MR is a round, and each
// round gets one agent job — a verdict on every finding still open from
// earlier rounds plus a look at what changed since the last check. A round
// check is an MRReview row with Kind "round" (its new and carried findings);
// verdicts on posted findings go to the head's MRVerification, so the Q1.a
// fix-check flow (radar, Inbox, Resolve / Reply) works unchanged.

// ── shared context parts (also used by MRContext) ─────────────────────

// budgetFiles redacts and caps diffs; files past the budget are listed.
func budgetFiles(in []mrFile, red func(string) string) ([]mrFile, []string) {
	files, omitted := []mrFile{}, []string{}
	budget := reviewDiffBudget
	for i, f := range in {
		if i >= reviewMaxFiles {
			omitted = append(omitted, f.Path)
			continue
		}
		d := red(f.Diff)
		if len(d) > reviewFileBudget {
			d, f.Truncated = d[:reviewFileBudget], true
		}
		if budget-len(d) < 0 {
			f.Diff = ""
			omitted = append(omitted, f.Path)
			continue
		}
		budget -= len(d)
		f.Diff = d
		files = append(files, f)
	}
	return files, omitted
}

// mrContextExtras adds the Jira issue (with acceptance criteria), the linked
// test cases and earlier reviews to out; it returns the MR's Jira key.
func (h *QARadarHandler) mrContextExtras(ctx context.Context, userID string, lc *linkCtx, iid int64, snap *mrSnapshot, red func(string) string, out gin.H) string {
	key := ""
	if lc.link.JiraProjectKey != "" {
		key = qalink.ExtractJiraKey(snap.Title, snap.SourceBranch, snap.Description, []string{lc.link.JiraProjectKey}, lc.link.KeyPattern)
	}
	if key != "" && lc.link.JiraConnectionID != "" {
		if jc, _, err := h.jira.loadAccessible(lc.link.JiraConnectionID, userID); err == nil {
			if cl, err := h.jira.client(*jc); err == nil {
				opt := jira.IssueOptions{AcceptanceFieldID: jiraOpt(*jc, "acFieldId")}
				if is, err := cl.Issue(ctx, key, opt); err == nil {
					ac := ""
					if is.AcceptanceCriteria != nil {
						ac = red(*is.AcceptanceCriteria)
					}
					d, _ := capRunes(red(is.Description), reviewTextCap)
					out["jira"] = gin.H{"key": is.Key, "summary": red(is.Summary), "status": is.Status, "statusCategory": is.StatusCategory, "acceptanceCriteria": ac, "description": d, "url": is.WebURL}
				} else {
					out["jira"] = gin.H{"key": key, "error": err.Error()}
				}
			}
		} else {
			out["jira"] = gin.H{"key": key, "error": "You can't use this link's Jira connection"}
		}
	}

	// Linked test cases (by MR ref or Jira key), visible in the link's space.
	tc := []gin.H{}
	cases := mrCases(h.db, userID, lc.ws, reviewRef(lc.link.ID, iid), key)
	if len(cases) > 50 {
		cases = cases[:50]
	}
	for _, t := range cases {
		tc = append(tc, gin.H{"id": t.ID, "title": t.Title, "status": t.Status, "jiraKey": t.JiraKey, "mrRef": t.MRRef})
	}
	out["testCases"] = tc

	// Earlier reviews / rounds of this MR (other commits).
	var prev []models.MRReview
	h.db.Where("link_id = ? AND iid = ? AND head_sha <> ? AND status IN ?", lc.link.ID, iid, snap.HeadSHA, []string{"draft", "posted", "stale"}).
		Order("created_at DESC").Limit(5).Find(&prev)
	pv := []gin.H{}
	for i := range prev {
		fs := []gin.H{}
		for _, f := range reviewFindings(&prev[i]) {
			fs = append(fs, gin.H{"severity": f.Severity, "file": f.File, "line": f.Line, "title": f.Title, "status": f.Status, "verdict": f.Verdict})
		}
		pv = append(pv, gin.H{"headSha": prev[i].HeadSHA, "kind": prev[i].Kind, "status": prev[i].Status, "summary": prev[i].Summary, "findings": fs})
	}
	out["previousReviews"] = pv
	return key
}

// ── events ────────────────────────────────────────────────────────────

// recordMREvent appends one timeline event; round_seen is unique per
// (link, iid, SHA). Failures are ignored: the timeline is a convenience.
func recordMREvent(db *gorm.DB, ws *string, linkID string, iid int64, sha, kind, userID, agent string, detail any) {
	ev := models.QAMREvent{ID: uuid.NewString(), WorkspaceID: ws, LinkID: linkID, IID: iid, SHA: sha, Kind: kind, UserID: userID, Agent: agent, At: time.Now()}
	if detail != nil {
		if b, err := json.Marshal(detail); err == nil && len(b) <= 2000 {
			ev.Detail = string(b)
		}
	}
	if kind == "round_seen" {
		k := "seen"
		ev.SeenKey = &k
		db.Clauses(clause.OnConflict{DoNothing: true}).Create(&ev)
		return
	}
	db.Create(&ev)
}

// ── findings ──────────────────────────────────────────────────────────

type findingIn struct {
	Severity   string `json:"severity"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Suggestion string `json:"suggestion"`
}

// parseFindings validates, caps and redacts an agent's findings (pending,
// no ids yet).
func parseFindings(in []findingIn) ([]models.ReviewFinding, error) {
	if len(in) > reviewMaxFindings {
		return nil, fmt.Errorf("At most %d findings", reviewMaxFindings)
	}
	fs := make([]models.ReviewFinding, 0, len(in))
	for i, f := range in {
		sev := strings.ToLower(strings.TrimSpace(f.Severity))
		if _, ok := reviewSeverities[sev]; !ok {
			return nil, fmt.Errorf("finding %d: severity must be one of %s", i+1, reviewSeverityList)
		}
		title, _ := capRunes(strings.TrimSpace(f.Title), 300)
		if title == "" {
			return nil, fmt.Errorf("finding %d: title is required", i+1)
		}
		body, _ := capRunes(f.Body, reviewFindingCap)
		sug, _ := capRunes(f.Suggestion, reviewFindingCap)
		title, _ = notecards.Redact(title)
		body, _ = notecards.Redact(body)
		sug, _ = notecards.Redact(sug)
		line := f.Line
		if line < 0 {
			line = 0
		}
		fs = append(fs, models.ReviewFinding{Severity: sev, File: strings.TrimSpace(f.File), Line: line, Title: title, Body: body, Suggestion: sug, Status: "pending"})
	}
	return fs, nil
}

// numberFindings sorts by severity and gives ids "1".."n".
func numberFindings(fs []models.ReviewFinding) {
	sort.SliceStable(fs, func(a, b int) bool { return reviewSeverities[fs[a].Severity] < reviewSeverities[fs[b].Severity] })
	for i := range fs {
		fs[i].ID = strconv.Itoa(i + 1)
	}
}

// roundOpen is a finding of an earlier round that the next round must judge.
type roundOpen struct {
	review *models.MRReview
	f      models.ReviewFinding
}

func (o roundOpen) ref() string { return o.review.ID + "/" + o.f.ID }

// carriesForward: an unposted finding a person never rejected, serious
// enough to keep (minor / nit ones are dropped at the next round).
func carriesForward(f models.ReviewFinding) bool {
	return (f.Status == "pending" || f.Status == "approved") && (f.Severity == "blocker" || f.Severity == "major") &&
		f.Verdict != "fixed" && f.Verdict != "obsolete" && f.CarriedTo == ""
}

// submitted: the row's agent submitted it (a bare claim has no findings JSON).
func submitted(r *models.MRReview) bool {
	return r.FindingsJSON != "" && (r.Status == "draft" || r.Status == "posted" || r.Status == "stale")
}

// roundOpenFindings: every finding of a submitted row at an older commit that
// is still open (posted and not fixed) or carries forward (unposted, not
// rejected, blocker / major), minus those already judged at head.
func (h *QARadarHandler) roundOpenFindings(linkID string, iid int64, head string) []roundOpen {
	var rows []models.MRReview
	h.db.Where("link_id = ? AND iid = ? AND head_sha <> ? AND status IN ?", linkID, iid, head, []string{"posted", "draft", "stale"}).
		Order("created_at ASC").Find(&rows)
	out := []roundOpen{}
	for i := range rows {
		if !submitted(&rows[i]) {
			continue
		}
		for _, f := range reviewFindings(&rows[i]) {
			if f.VerifiedSHA == head && head != "" {
				continue
			}
			if f.FindingOpen() || carriesForward(f) {
				out = append(out, roundOpen{review: &rows[i], f: f})
			}
		}
	}
	return out
}

// lastChecked: the newest submitted row at an older commit (nil = none: the
// next check is the MR's first round).
func (h *QARadarHandler) lastChecked(linkID string, iid int64, head string) *models.MRReview {
	var rows []models.MRReview
	h.db.Where("link_id = ? AND iid = ? AND head_sha <> ? AND status IN ?", linkID, iid, head, []string{"posted", "draft", "stale"}).
		Order("created_at DESC").Limit(20).Find(&rows)
	for i := range rows {
		if submitted(&rows[i]) {
			return &rows[i]
		}
	}
	return nil
}

// ── round context ─────────────────────────────────────────────────────

const roundGuidance = "This is one round of an MR that goes back and forth. 1) For EVERY finding under \"open\" give a verdict — fixed (the problem is gone), not_fixed (still there), partly (improved, not done) or obsolete (the code was removed or rewritten so it no longer applies) — with one line of evidence (file:line or what changed). Judge each only by changes after the commit it was raised at (raisedAt). 2) Then review only the changes under \"files\" for new real problems (blocker/major first; don't repeat open or rejected findings). Each new finding: severity, file, line (new side), title, body, optional suggestion. Submit both with qa_submit_round."

// RoundContext — GET /api/qa/round-context?linkId=&iid=&claim=1.
func (h *QARadarHandler) RoundContext(c *gin.Context) {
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
	agent := noteAgent(c)
	redactions := 0
	red := func(s string) string {
		o, n := notecards.Redact(s)
		redactions += n
		return o
	}

	open := h.roundOpenFindings(lc.link.ID, iid, snap.HeadSHA)
	last := h.lastChecked(lc.link.ID, iid, snap.HeadSHA)
	round := gin.H{"first": last == nil, "headSha": snap.HeadSHA, "baseSha": snap.BaseSHA}

	// What to read: the whole MR on the first round, after a rebase (the
	// base moved) or when compare fails; otherwise only what changed since
	// the last checked commit.
	var files []mrFile
	full, note := last == nil, ""
	if last != nil {
		round["sinceSha"] = last.HeadSHA
		switch {
		case last.BaseSHA != "" && snap.BaseSHA != "" && last.BaseSHA != snap.BaseSHA:
			full, note = true, "The MR's base changed since the last check (rebased, or the target branch was merged in), so the changes below are the whole MR diff. Judge open findings against it and report only problems that are new."
		default:
			fs, cerr := lc.compareFiles(ctx, last.HeadSHA, snap.HeadSHA)
			if cerr != nil {
				full, note = true, "The changes since the last check could not be read (the branch was probably rebased or force-pushed), so the changes below are the whole MR diff. Report only problems that are new."
			} else {
				files = fs
			}
		}
	}
	if full {
		fsnap, ferr := lc.snapshot(ctx, iid, true)
		if ferr != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": ferr.Error()})
			return
		}
		files = fsnap.Files
	}
	round["fullDiff"] = full
	kept, omitted := budgetFiles(files, red)

	threads, posted := h.agentThreads(ctx, lc, iid)
	ofs := []gin.H{}
	for _, o := range open {
		item := gin.H{"findingId": o.ref(), "severity": o.f.Severity, "file": o.f.File, "line": o.f.Line, "title": o.f.Title, "body": o.f.Body,
			"raisedAt": o.review.HeadSHA, "posted": o.f.Status == "posted"}
		if o.f.Verdict != "" {
			item["previousVerdict"] = o.f.Verdict
		}
		if o.f.Status == "posted" {
			addReplies(item, threads, o.f.NoteID, posted.author, red)
		}
		ofs = append(ofs, item)
	}
	desc, _ := capRunes(red(snap.Description), reviewTextCap)
	out := gin.H{
		"link":         gin.H{"id": lc.link.ID, "project": lc.link.GitProject, "provider": providerOf(lc.conn), "jiraProjectKey": lc.link.JiraProjectKey},
		"mr":           gin.H{"iid": iid, "title": red(snap.Title), "description": desc, "state": snap.State, "draft": snap.Draft, "sourceBranch": snap.SourceBranch, "targetBranch": snap.TargetBranch, "webUrl": snap.WebURL, "headSha": snap.HeadSHA, "author": snap.Author, "reviewers": nonNil(snap.Reviewers)},
		"round":        round,
		"open":         ofs,
		"files":        kept,
		"omittedFiles": omitted,
		"severities":   strings.Split(reviewSeverityList, ","),
		"verdicts":     []string{"fixed", "not_fixed", "partly", "obsolete"},
		"guidance":     roundGuidance + threadGuidance,
	}
	if threads != nil {
		var since time.Time
		if last != nil {
			since = reviewPostedTime(last)
		}
		if cs := commentsSince(threads.general, since); len(cs) > 0 {
			out["comments"] = agentNotes(cs, agentCommentCount, red)
		}
	}
	if note != "" {
		out["compareNote"] = note
	}
	h.mrContextExtras(ctx, userID, lc, iid, snap, red, out)
	paths := append(filePaths(kept), omitted...)
	for _, o := range open {
		paths = append(paths, o.f.File)
	}
	rules, rn, _ := h.composeRulesFor(ctx, c, userID, lc, snap, paths)
	redactions += rn
	applyRules(out, rules)

	if c.Query("claim") == "1" {
		cl := h.claimRound(userID, agent, lc, iid, snap, open, last)
		if cl["claimed"] == true {
			rid, _ := cl["roundId"].(string)
			vid, _ := cl["verificationId"].(string)
			h.saveRules(rules, rid, vid)
		}
		out["claim"] = cl
	} else {
		h.recordContextRules(userID, rules, lc.link.ID, iid, snap.HeadSHA, false)
	}
	out["redactions"] = redactions
	h.audit(userID, nil, lc.link.ID, iid, snap.HeadSHA, "round_context", agent, "", fmt.Sprintf("%d open, %d files, %d omitted, full=%v", len(ofs), len(kept), len(omitted), full))
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// claimRound claims the round row at head and, when posted findings are
// open, the head's fix check too (one per MR + head), so the old-style verify
// job leaves the queue.
func (h *QARadarHandler) claimRound(userID, agent string, lc *linkCtx, iid int64, snap *mrSnapshot, open []roundOpen, last *models.MRReview) gin.H {
	posted := []roundOpen{}
	for _, o := range open {
		if o.f.Status == "posted" {
			posted = append(posted, o)
		}
	}
	var v models.MRVerification
	vFound := false
	if q := h.db.Where("link_id = ? AND iid = ? AND head_sha = ?", lc.link.ID, iid, snap.HeadSHA).Limit(1).Find(&v); q.Error == nil && q.RowsAffected > 0 {
		vFound = true
	}
	if len(posted) > 0 && vFound && v.Status == "claimed" && v.ClaimedBy != userID && h.now().Sub(v.UpdatedAt) < reviewClaimTTL {
		return gin.H{"claimed": false, "note": "Another person's agent is checking the fixes on this commit"}
	}
	r, code, msg := h.claimReview(userID, agent, lc, iid, snap)
	if code != 0 {
		out := gin.H{"claimed": false, "note": msg}
		if r != nil {
			out["roundId"] = r.ID
			if r.Kind == "" && (r.Status == "draft" || r.Status == "posted") {
				out["note"] = msg + " (a full review, made before rounds; check the fixes with qa_verify_context)"
			}
		}
		return out
	}
	r.Kind, r.BaseSHA = "round", snap.BaseSHA
	h.db.Model(r).Updates(map[string]any{"kind": r.Kind, "base_sha": r.BaseSHA})
	out := gin.H{"claimed": true, "roundId": r.ID}
	if len(posted) > 0 {
		from := posted[0].review.HeadSHA
		if last != nil {
			from = last.HeadSHA
		}
		if !vFound {
			v = models.MRVerification{ID: uuid.NewString(), WorkspaceID: lc.ws, LinkID: lc.link.ID, IID: iid, ReviewID: posted[len(posted)-1].review.ID, FromSHA: from, HeadSHA: snap.HeadSHA}
		}
		if v.Status == "" || v.Status == "claimed" {
			v.Status, v.ClaimedBy, v.Agent = "claimed", userID, agent
			h.db.Save(&v)
		}
		out["verificationId"] = v.ID
	}
	return out
}

// undoRound: a discarded round's verdicts on unposted findings don't stand —
// the originals it closed or carried are open again, so the next check at
// this commit judges them anew. (Verdicts on posted findings live in the
// head's fix check, which people apply or ignore on their own.)
func (h *QARadarHandler) undoRound(r *models.MRReview) {
	var rows []models.MRReview
	h.db.Where("link_id = ? AND iid = ? AND head_sha <> ?", r.LinkID, r.IID, r.HeadSHA).Find(&rows)
	prefix := r.ID + "/"
	for i := range rows {
		fs := reviewFindings(&rows[i])
		changed := false
		for j := range fs {
			f := &fs[j]
			if f.Status == "posted" {
				continue
			}
			if strings.HasPrefix(f.CarriedTo, prefix) || f.VerifiedSHA == r.HeadSHA {
				f.CarriedTo, f.Verdict, f.VerifiedSHA = "", "", ""
				changed = true
			}
		}
		if changed {
			setReviewFindings(&rows[i], fs)
			h.db.Save(&rows[i])
		}
	}
}

// ── round submit ──────────────────────────────────────────────────────

type roundSubmitInput struct {
	Summary  string `json:"summary"`
	Model    string `json:"model"`
	Verdicts []struct {
		FindingID string `json:"findingId"`
		Verdict   string `json:"verdict"`
		Evidence  string `json:"evidence"`
	} `json:"verdicts"`
	Findings []findingIn `json:"findings"`
}

// SubmitRound — POST /api/qa/rounds/:id/submit (the claimer's agent).
func (h *QARadarHandler) SubmitRound(c *gin.Context) {
	userID := c.GetString("userID")
	var r models.MRReview
	if !qaLoad(h.db, c, userID, c.Param("id"), &r, ViewerRole, "Round not found") {
		return
	}
	if r.Kind != "round" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This is a full review, not a round; submit it with qa_submit_review"})
		return
	}
	if r.ClaimedBy != userID {
		c.JSON(http.StatusForbidden, gin.H{"error": "Only the person who claimed this round can submit it"})
		return
	}
	if r.Status != "claimed" {
		c.JSON(http.StatusConflict, gin.H{"error": "This round was already submitted (" + r.Status + ")"})
		return
	}
	var in roundSubmitInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	newFs, err := parseFindings(in.Findings)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Every open finding needs a verdict, and only open findings take one.
	open := h.roundOpenFindings(r.LinkID, r.IID, r.HeadSHA)
	byRef := map[string]roundOpen{}
	for _, o := range open {
		byRef[o.ref()] = o
	}
	given := map[string]bool{}
	for i, x := range in.Verdicts {
		if !verifyVerdicts[x.Verdict] {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("verdict %d: must be fixed, not_fixed, partly or obsolete", i+1)})
			return
		}
		if _, ok := byRef[x.FindingID]; !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("verdict %d: %q is not an open finding of this MR", i+1, x.FindingID)})
			return
		}
		given[x.FindingID] = true
	}
	missing := []string{}
	for _, o := range open {
		if !given[o.ref()] {
			missing = append(missing, o.ref())
		}
	}
	if len(missing) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Give a verdict for every open finding; missing: " + strings.Join(missing, ", "), "missing": missing})
		return
	}

	// Apply verdicts: posted ones go to the head's fix check (Resolve /
	// Reply); unposted not-fixed ones are carried into this round.
	vr := h.newVerifyReviews(r.LinkID, r.IID)
	postedVs := []models.FindingVerdict{}
	carried := []models.ReviewFinding{}
	for _, x := range in.Verdicts {
		o := byRef[x.FindingID]
		ev, _ := capRunes(strings.TrimSpace(x.Evidence), 1000)
		ev, _ = notecards.Redact(ev)
		rid, fid := o.review.ID, o.f.ID
		_, idx := vr.finding(rid, fid)
		if idx < 0 {
			continue
		}
		f := &vr.fs[rid][idx]
		f.Verdict, f.VerifiedSHA = x.Verdict, r.HeadSHA
		if f.Status == "posted" {
			postedVs = append(postedVs, models.FindingVerdict{FindingID: x.FindingID, ReviewID: rid, Verdict: x.Verdict, Evidence: ev})
			continue
		}
		if x.Verdict == "not_fixed" || x.Verdict == "partly" {
			cp := models.ReviewFinding{Severity: f.Severity, File: f.File, Line: f.Line, Title: f.Title, Body: f.Body, Suggestion: f.Suggestion,
				Status: "pending", CarriedFrom: x.FindingID}
			carried = append(carried, cp)
		}
	}
	all := append(newFs, carried...)
	numberFindings(all)
	for _, f := range all {
		if f.CarriedFrom == "" {
			continue
		}
		rid, fid := splitVerifyRef("", f.CarriedFrom)
		if _, idx := vr.finding(rid, fid); idx >= 0 {
			vr.fs[rid][idx].CarriedTo = r.ID + "/" + f.ID
		}
	}
	summary, _ := capRunes(in.Summary, reviewTextCap)
	summary, _ = notecards.Redact(summary)
	model, _ := capRunes(strings.TrimSpace(in.Model), 100)
	r.Summary, r.Model, r.Status = summary, model, "draft"
	if a := noteAgent(c); a != "" {
		r.Agent = a
	}
	setReviewFindings(&r, all)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	if lc, ok := h.linkAccessQuiet(ctx, userID, r.LinkID); ok {
		if snap, err := lc.snapshot(ctx, r.IID, false); err == nil && snap.HeadSHA != r.HeadSHA {
			r.Status = "stale"
		}
	}

	err = h.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Save(&r).Error; err != nil {
			return err
		}
		for id, row := range vr.rows {
			if row != nil {
				setReviewFindings(row, vr.fs[id])
				if err := tx.Save(row).Error; err != nil {
					return err
				}
			}
		}
		if len(postedVs) == 0 {
			return nil
		}
		var v models.MRVerification
		found := false
		if q := tx.Where("link_id = ? AND iid = ? AND head_sha = ?", r.LinkID, r.IID, r.HeadSHA).Limit(1).Find(&v); q.Error == nil && q.RowsAffected > 0 {
			found = true
		}
		if !found {
			v = models.MRVerification{ID: uuid.NewString(), WorkspaceID: r.WorkspaceID, LinkID: r.LinkID, IID: r.IID, ReviewID: postedVs[len(postedVs)-1].ReviewID, HeadSHA: r.HeadSHA, ClaimedBy: userID}
		}
		var vs []models.FindingVerdict
		if v.VerdictsJSON != "" {
			_ = json.Unmarshal([]byte(v.VerdictsJSON), &vs)
		}
		vs = mergeVerdicts(vs, postedVs)
		b, _ := json.Marshal(vs)
		v.VerdictsJSON = string(b)
		if v.Status != "applied" || unapplied(vs) {
			v.Status = "submitted"
		}
		if v.Summary == "" {
			v.Summary = summary
		}
		v.Model, v.Agent = model, r.Agent
		return tx.Save(&v).Error
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save the round"})
		return
	}
	counts := map[string]int{}
	for _, x := range in.Verdicts {
		counts[x.Verdict]++
	}
	sev := map[string]int{}
	for _, f := range newFs {
		sev[f.Severity]++
	}
	recordMREvent(h.db, r.WorkspaceID, r.LinkID, r.IID, r.HeadSHA, "round_checked", userID, r.Agent,
		gin.H{"kind": "round", "verdicts": counts, "new": sev, "carried": len(carried)})
	h.audit(userID, &r, r.LinkID, r.IID, r.HeadSHA, "round_submit", r.Agent, r.Model, fmt.Sprintf("%d verdicts, %d new, %d carried", len(in.Verdicts), len(newFs), len(carried)))
	invalidateQACaches(userID, r.WorkspaceID)
	c.JSON(http.StatusOK, gin.H{"data": reviewDTO(&r)})
}
