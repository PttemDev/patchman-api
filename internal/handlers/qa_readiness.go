package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"patchman-be/internal/models"
	"patchman-be/internal/qalink"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// "Hazır mı?" / "Top kimde?" for open MRs, the round timeline of one MR and
// the Git tool's link lookup (QA_MR_LOOP_RFC Q1.b).

func isSerious(sev string) bool { return sev == "blocker" || sev == "major" }

// mrTests: linked active cases and the latest MR test run at head, per MR.
type mrTests struct {
	executable, manual, ranAtHead, failedAtHead int
}

// attachReadiness fills Readiness on each open MR. Two extra queries per
// radar (test cases, test runs); review rows are read once.
func (h *QARadarHandler) attachReadiness(mrs []*radarMR, userID string, ws *string) {
	if len(mrs) == 0 {
		return
	}
	linkSet := map[string]bool{}
	iidSet := map[int64]bool{}
	refs, keys := []string{}, []string{}
	for _, m := range mrs {
		linkSet[m.LinkID] = true
		iidSet[m.IID] = true
		refs = append(refs, reviewRef(m.LinkID, m.IID))
		if m.JiraKey != "" {
			keys = append(keys, m.JiraKey)
		}
	}
	ids := make([]string, 0, len(linkSet))
	for id := range linkSet {
		ids = append(ids, id)
	}
	iids := make([]int64, 0, len(iidSet))
	for n := range iidSet {
		iids = append(iids, n)
	}
	var rows []models.MRReview
	h.db.Where("link_id IN ? AND iid IN ? AND status <> ?", ids, iids, "discarded").Order("created_at ASC").Find(&rows)
	byMR := map[string][]*models.MRReview{}
	for i := range rows {
		k := reviewRef(rows[i].LinkID, rows[i].IID)
		byMR[k] = append(byMR[k], &rows[i])
	}
	tests := h.mrTestsAt(mrs, refs, keys, userID, ws)
	now := h.now()
	for _, m := range mrs {
		ref := reviewRef(m.LinkID, m.IID)
		in := readinessFrom(m, byMR[ref], tests[ref], now)
		r := qalink.ComputeReadiness(in)
		m.Readiness = &r
	}
}

// readinessFrom gathers the facts for one MR at its head commit.
func readinessFrom(m *radarMR, rows []*models.MRReview, t mrTests, now time.Time) qalink.ReadinessIn {
	in := qalink.ReadinessIn{
		Draft: m.Draft, Pipeline: m.Pipeline, HasConflicts: m.HasConflicts,
		NeedsRebase:       m.DetailedMergeStatus == "need_rebase",
		UnresolvedThreads: m.UnresolvedThreads, ThreadsAnswered: m.threadsAnswered,
		TestsExecutable: t.executable, TestsManual: t.manual, TestsRanAtHead: t.ranAtHead, TestsFailedHead: t.failedAtHead,
	}
	if m.ApprovalsGiven != nil {
		n := 0
		for _, u := range m.ApprovedBy {
			if !strings.EqualFold(u, m.Author.Username) {
				n++
			}
		}
		in.NonAuthorApprovals = &n
	}
	// A full review (made before rounds) at head re-read the whole MR: older
	// unposted findings it didn't repeat are not waiting on anyone.
	fullAtHead := false
	for _, r := range rows {
		if r.HeadSHA == m.HeadSHA && r.Kind == "" && submitted(r) {
			fullAtHead = true
		}
	}
	for _, r := range rows {
		fs := reviewFindings(r)
		if r.HeadSHA == m.HeadSHA {
			switch {
			case r.Status == "claimed" && now.Sub(r.UpdatedAt) < reviewClaimTTL:
				in.Check = "claimed"
			case submitted(r):
				in.Check = "done"
				for _, f := range fs {
					if !isSerious(f.Severity) {
						continue
					}
					switch {
					case f.Status == "pending":
						in.PendingAtHead++
					case f.Status == "approved":
						in.ApprovedUnposted++
					case f.FindingOpen():
						in.PostedAtHead++
						if m.repliedNotes[f.NoteID] {
							in.AuthorAnswered++
						}
					}
				}
			}
			continue
		}
		if !submitted(r) {
			continue
		}
		for _, f := range fs {
			switch {
			case f.VerifiedSHA == m.HeadSHA && f.Status == "posted" && !f.Resolved && (f.Verdict == "not_fixed" || f.Verdict == "partly"):
				in.NotFixed++
				if m.repliedNotes[f.NoteID] {
					in.AuthorAnswered++
				}
			case f.VerifiedSHA == m.HeadSHA:
				// judged at head: fixed / obsolete, or carried into the round
			case f.FindingOpen() || (carriesForward(f) && !fullAtHead):
				in.UnjudgedOld++
			}
		}
	}
	return in
}

// mrTestsAt counts each MR's linked active cases and how the latest MR test
// run at its head went.
func (h *QARadarHandler) mrTestsAt(mrs []*radarMR, refs, keys []string, userID string, ws *string) map[string]mrTests {
	out := map[string]mrTests{}
	q := h.db.Where("status = ?", "active")
	if len(keys) > 0 {
		q = q.Where("mr_ref IN ? OR jira_key IN ?", refs, keys)
	} else {
		q = q.Where("mr_ref IN ?", refs)
	}
	if ws != nil && *ws != "" {
		q = q.Where("workspace_id = ?", *ws)
	} else {
		q = q.Where("user_id = ? AND (workspace_id IS NULL OR workspace_id = '')", userID)
	}
	var cases []models.TestCase
	q.Limit(2000).Find(&cases)
	var runs []models.TestRun
	h.db.Where("mr_ref IN ? AND head_sha <> ''", refs).Order("created_at DESC").Limit(2000).Find(&runs)
	latest := map[string]*models.TestRun{}
	for i := range runs {
		k := runs[i].MRRef + "@" + runs[i].HeadSHA
		if _, ok := latest[k]; !ok {
			latest[k] = &runs[i]
		}
	}
	for _, m := range mrs {
		ref := reviewRef(m.LinkID, m.IID)
		t := mrTests{}
		exec := map[string]bool{}
		for _, c := range cases {
			if c.MRRef != ref && (m.JiraKey == "" || !strings.EqualFold(c.JiraKey, m.JiraKey)) {
				continue
			}
			if hasExecutableSteps(c.Steps) {
				t.executable++
				exec[c.ID] = true
			} else {
				t.manual++
			}
		}
		if run := latest[ref+"@"+m.HeadSHA]; run != nil {
			var res []struct {
				TestCaseID string `json:"testCaseId"`
				Status     string `json:"status"`
			}
			_ = json.Unmarshal([]byte(run.Results), &res)
			for _, r := range res {
				if !exec[r.TestCaseID] {
					continue
				}
				t.ranAtHead++
				if r.Status != "passed" {
					t.failedAtHead++
				}
			}
		}
		out[ref] = t
	}
	return out
}

// ── one MR ────────────────────────────────────────────────────────────

// oneMR reads a single open MR the way the radar does (detail, pipeline,
// approvals), without computing the whole space.
func (h *QARadarHandler) oneMR(ctx context.Context, lc *linkCtx, iid int64) (*radarMR, error) {
	var m *radarMR
	if isGitHub(lc.conn) {
		repo, err := lc.ghRepo(ctx)
		if err != nil {
			return nil, err
		}
		base := lc.f.h.ghBase(lc.conn) + repo
		var p ghPull
		if _, err := lc.f.get(ctx, base+"/pulls/"+strconv.FormatInt(iid, 10), &p); err != nil {
			return nil, err
		}
		m = p.toRadar()
		lc.f.ghEnrich(ctx, base, &lc.link, m)
	} else {
		var raw glRadarMR
		if _, err := lc.f.get(ctx, lc.mrBase(iid), &raw); err != nil {
			return nil, err
		}
		m = raw.toRadar()
		lc.f.glEnrich(ctx, &lc.link, m)
	}
	m.LinkID, m.GitConnectionID, m.Project = lc.link.ID, lc.conn.ID, lc.link.GitProject
	m.Ref = "mr:" + lc.link.ID + ":" + strconv.FormatInt(iid, 10)
	m.link = &lc.link
	return m, nil
}

type glVersion struct {
	HeadSHA   string `json:"head_commit_sha"`
	BaseSHA   string `json:"base_commit_sha"`
	CreatedAt string `json:"created_at"`
}

// MRTimeline — GET /api/qa/mr-timeline?linkId=&iid=: the MR with "Hazır
// mı?" / "Top kimde?" and its rounds, newest first.
func (h *QARadarHandler) MRTimeline(c *gin.Context) {
	userID := c.GetString("userID")
	iid, ok := mrIID(c, c.Query("iid"))
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	lc, ok := h.linkAccess(ctx, c, userID, c.Query("linkId"))
	if !ok {
		return
	}
	m, err := h.oneMR(ctx, lc, iid)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}
	if lc.link.JiraProjectKey != "" {
		m.JiraKey = qalink.ExtractJiraKey(m.Title, m.SourceBranch, m.description, []string{lc.link.JiraProjectKey}, lc.link.KeyPattern)
	}
	h.attachReviews([]*radarMR{m})
	// The turn matches the radar's: threads the author answered last are the
	// reviewer's move (D4), unless the space turned the signal off.
	if !radarSettings(loadQASettings(h.db, userID, lc.ws)).Disabled[qalink.SigAuthorReplied] {
		m.f = lc.f
		h.attachReplies(ctx, []*radarMR{m})
	}
	h.attachReadiness([]*radarMR{m}, userID, lc.ws)

	// Rounds: GitLab's MR versions (one per push, with its base); GitHub /
	// fallback: the commits PatchMan saw (rows, runs, round_seen events).
	type round struct {
		N       int                `json:"n"`
		SHA     string             `json:"sha"`
		At      string             `json:"at"`
		Rebase  bool               `json:"rebase,omitempty"`
		Check   gin.H              `json:"check,omitempty"`
		Verify  gin.H              `json:"verify,omitempty"`
		Tests   gin.H              `json:"tests,omitempty"`
		Events  []models.QAMREvent `json:"events"`
		current bool
	}
	order := []*round{}
	bySHA := map[string]*round{}
	get := func(sha, at string) *round {
		if r, ok := bySHA[sha]; ok {
			if at != "" && (r.At == "" || at < r.At) {
				r.At = at
			}
			return r
		}
		r := &round{SHA: sha, At: at, Events: []models.QAMREvent{}}
		bySHA[sha] = r
		order = append(order, r)
		return r
	}
	source := "rows"
	if !isGitHub(lc.conn) {
		var vs []glVersion
		if _, err := lc.f.get(ctx, lc.mrBase(iid)+"/versions?per_page=100", &vs); err == nil && len(vs) > 0 {
			source = "versions"
			for i := len(vs) - 1; i >= 0; i-- { // oldest first
				r := get(vs[i].HeadSHA, vs[i].CreatedAt)
				if i < len(vs)-1 && vs[i].BaseSHA != vs[i+1].BaseSHA {
					r.Rebase = true
				}
			}
		}
	}
	var rows []models.MRReview
	h.db.Where("link_id = ? AND iid = ? AND status <> ?", lc.link.ID, iid, "discarded").Order("created_at ASC").Find(&rows)
	for i := range rows {
		r := &rows[i]
		rd := get(r.HeadSHA, r.CreatedAt.UTC().Format(time.RFC3339))
		sev, carried := map[string]int{}, 0
		for _, f := range reviewFindings(r) {
			if f.CarriedFrom != "" {
				carried++
			} else {
				sev[f.Severity]++
			}
		}
		kind := r.Kind
		if kind == "" {
			kind = "review"
		}
		rd.Check = gin.H{"id": r.ID, "kind": kind, "status": r.Status, "agent": r.Agent, "model": r.Model, "at": r.UpdatedAt, "new": sev, "carried": carried, "summary": r.Summary, "rules": rulesOf(r.RulesJSON)}
	}
	var vrows []models.MRVerification
	h.db.Where("link_id = ? AND iid = ? AND status <> ?", lc.link.ID, iid, "claimed").Find(&vrows)
	for i := range vrows {
		v := &vrows[i]
		var vs []models.FindingVerdict
		_ = json.Unmarshal([]byte(v.VerdictsJSON), &vs)
		counts, applied := map[string]int{}, 0
		for _, x := range vs {
			counts[x.Verdict]++
			if x.Applied != "" {
				applied++
			}
		}
		get(v.HeadSHA, v.CreatedAt.UTC().Format(time.RFC3339)).Verify = gin.H{"id": v.ID, "status": v.Status, "verdicts": counts, "applied": applied, "at": v.UpdatedAt, "rules": rulesOf(v.RulesJSON)}
	}
	var runs []models.TestRun
	h.db.Where("mr_ref = ? AND head_sha <> ''", reviewRef(lc.link.ID, iid)).Order("created_at ASC").Find(&runs)
	for i := range runs {
		run := &runs[i]
		passed, failed := 0, 0
		var res []struct {
			Status string `json:"status"`
		}
		_ = json.Unmarshal([]byte(run.Results), &res)
		for _, x := range res {
			if x.Status == "passed" {
				passed++
			} else {
				failed++
			}
		}
		get(run.HeadSHA, run.CreatedAt.UTC().Format(time.RFC3339)).Tests = gin.H{"runId": run.ID, "passed": passed, "failed": failed, "at": run.CreatedAt}
	}
	var evs []models.QAMREvent
	h.db.Where("link_id = ? AND iid = ?", lc.link.ID, iid).Order("at ASC").Limit(500).Find(&evs)
	for _, e := range evs {
		sha := e.SHA
		if sha == "" {
			sha = m.HeadSHA
		}
		rd := get(sha, e.At.UTC().Format(time.RFC3339))
		if e.Kind != "round_seen" {
			rd.Events = append(rd.Events, e)
		}
	}
	if m.HeadSHA != "" {
		get(m.HeadSHA, "").current = true
	}
	// Order by when each commit was first seen (versions order wins).
	if source != "versions" {
		sort.SliceStable(order, func(a, b int) bool { return order[a].At < order[b].At })
	}
	out := make([]gin.H, 0, len(order))
	for i, r := range order {
		r.N = i + 1
		out = append(out, gin.H{"n": r.N, "sha": r.SHA, "at": r.At, "rebase": r.Rebase, "current": r.current,
			"check": r.Check, "verify": r.Verify, "tests": r.Tests, "events": r.Events})
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 { // newest first
		out[i], out[j] = out[j], out[i]
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"mr": m, "rounds": out, "source": source}})
}

// ── link lookup (Git tool → "Kalite" tab) ──────────────────────────────

// LinkLookup — GET /api/qa/links/lookup?gitConnectionId=&project=: the QA
// links the caller can see for one Git project (by id or path), after their
// own connection mappings. Empty list = the project isn't linked.
func (h *QARadarHandler) LinkLookup(c *gin.Context) {
	userID := c.GetString("userID")
	connID := strings.TrimSpace(c.Query("gitConnectionId"))
	project := strings.TrimSpace(c.Query("project"))
	if connID == "" || project == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "gitConnectionId and project are required"})
		return
	}
	// Asked on every MR opened in the Git tool: remember the answer briefly.
	ck := "lookup|" + userID + "|" + connID + "|" + strings.ToLower(project)
	if v, ok := cacheGet(ck); ok {
		c.JSON(http.StatusOK, gin.H{"data": v})
		return
	}
	links := visibleQALinks(h.db, userID)
	maps := qaLinkMaps(h.db, userID, links)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	want := strings.ToLower(project)
	var wantID string
	resolved := map[string]string{} // link project → id on this connection
	out := []gin.H{}
	for _, l := range links {
		eff := l.GitConnectionID
		if m, ok := maps[l.ID]; ok && m.GitConnectionID != "" {
			eff = m.GitConnectionID
		}
		if eff != connID {
			continue
		}
		match := strings.EqualFold(l.GitProject, project)
		if !match {
			lc, ok := h.linkAccessQuiet(ctx, userID, l.ID)
			if !ok {
				continue
			}
			if wantID == "" {
				wantID = lc.projectID(ctx, project)
			}
			id, seen := resolved[strings.ToLower(l.GitProject)]
			if !seen {
				id = lc.projectID(ctx, l.GitProject)
				resolved[strings.ToLower(l.GitProject)] = id
			}
			match = id != "" && (id == want || id == wantID)
		}
		if match {
			out = append(out, gin.H{"linkId": l.ID, "workspaceId": l.WorkspaceID, "gitProject": l.GitProject, "provider": providerOfID(h, eff)})
		}
	}
	cachePutShort(ck, out)
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func providerOfID(h *QARadarHandler, connID string) string {
	var conn models.GitConnection
	if err := h.db.Where("id = ?", connID).First(&conn).Error; err == nil {
		return providerOf(&conn)
	}
	return ""
}

// projectID resolves a project path (or id) to its numeric id on the link's
// connection; cached. "" = unknown.
func (lc *linkCtx) projectID(ctx context.Context, project string) string {
	if _, err := strconv.ParseInt(project, 10, 64); err == nil {
		return project
	}
	key := "pid|" + lc.conn.ID + "|" + strings.ToLower(project)
	if v, ok := cacheGet(key); ok {
		return v.(string)
	}
	var raw struct {
		ID int64 `json:"id"`
	}
	endpoint := lc.f.glBase + projectPath(project)
	if isGitHub(lc.conn) {
		endpoint = lc.f.h.ghBase(lc.conn) + "/repos/" + strings.Trim(project, "/")
	}
	if _, err := lc.f.get(ctx, endpoint, &raw); err != nil || raw.ID == 0 {
		return ""
	}
	id := strconv.FormatInt(raw.ID, 10)
	cachePut(key, id)
	return id
}

// visibleQALinks: the caller's personal links and those of every workspace
// they belong to (owner or team member).
func visibleQALinks(db *gorm.DB, userID string) []models.QAProjectLink {
	var wsIDs []string
	db.Table("workspaces").Where("owner_id = ? OR team_id IN (?)", userID,
		db.Table("team_members").Select("team_id").Where("user_id = ?", userID)).Pluck("id", &wsIDs)
	q := db.Where("user_id = ? AND (workspace_id IS NULL OR workspace_id = '')", userID)
	if len(wsIDs) > 0 {
		q = db.Where("(user_id = ? AND (workspace_id IS NULL OR workspace_id = '')) OR workspace_id IN ?", userID, wsIDs)
	}
	links := []models.QAProjectLink{}
	q.Order("created_at ASC").Find(&links)
	return links
}
