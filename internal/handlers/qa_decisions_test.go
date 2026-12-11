package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"patchman-be/internal/config"
	"patchman-be/internal/database"
	"patchman-be/internal/models"
	"patchman-be/internal/services"

	"github.com/gin-gonic/gin"
)

// A person's own decisions on posted findings (QA_FINDING_DECISIONS_PLAN):
// D1 resolve / reply whatever the verdict, D2 re-run the fix check at the
// same commit, D3 no Discard once findings are on the MR, D4 the turn goes
// to the reviewer when the author answered last.
func TestQAFindingDecisions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	var mu sync.Mutex
	var calls []string
	head := "h2"
	resolved := map[string]bool{}
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			b, _ := io.ReadAll(r.Body)
			calls = append(calls, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		}
		disc := func(id, last string) string {
			r := "false"
			if resolved[id] {
				r = "true"
			}
			return `{"id":"` + id + `","notes":[{"id":1,"body":"finding","system":false,"created_at":"2026-12-07T10:00:00Z","author":{"username":"ada"},"resolvable":true,"resolved":` + r + `},` +
				`{"id":2,"body":"reply","system":false,"created_at":"2026-12-07T11:00:00Z","author":{"username":"` + last + `"}}]}`
		}
		blocking := "true"
		for _, id := range []string{"d1", "d2", "d3"} {
			if !resolved[id] {
				blocking = "false"
			}
		}
		switch {
		case p == "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case p == "/api/v4/projects/7/merge_requests" && r.URL.Query().Get("state") == "opened":
			w.Header().Set("X-Total", "1")
			_, _ = w.Write([]byte(`[{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","sha":"` + head + `","updated_at":"2026-12-07T13:00:00Z","blocking_discussions_resolved":` + blocking + `,"author":{"username":"bo"},"reviewers":[{"username":"ada"}]}]`))
		case p == "/api/v4/projects/7/merge_requests/1" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","target_branch":"main","web_url":"u","sha":"` + head + `","blocking_discussions_resolved":` + blocking + `,"author":{"username":"bo"},"reviewers":[{"username":"ada"}],"diff_refs":{"base_sha":"b1","start_sha":"s1","head_sha":"` + head + `"}}`))
		case p == "/api/v4/projects/7/merge_requests/1/discussions" && r.Method == http.MethodGet:
			// d1: the reviewer wrote last; d2 / d3: the author answered.
			_, _ = w.Write([]byte(`[` + disc("d1", "ada") + `,` + disc("d2", "bo") + `,` + disc("d3", "bo") + `]`))
		case strings.HasPrefix(p, "/api/v4/projects/7/merge_requests/1/discussions/") && r.Method == http.MethodPut:
			resolved[strings.TrimPrefix(p, "/api/v4/projects/7/merge_requests/1/discussions/")] = true
			_, _ = w.Write([]byte(`{}`))
		case strings.HasSuffix(p, "/notes") && r.Method == http.MethodPost:
			_, _ = w.Write([]byte(`{"id":99}`))
		case p == "/api/v4/projects/7/repository/compare":
			_, _ = w.Write([]byte(`{"diffs":[{"old_path":"a.go","new_path":"a.go","diff":"@@ -2 +2 @@\n-x\n+y\n"}]}`))
		case strings.HasSuffix(p, "/approvals"):
			_, _ = w.Write([]byte(`{"approvals_left":1,"approved_by":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gl.Close()
	setHead := func(s string) { mu.Lock(); head = s; mu.Unlock() }
	takeCalls := func() []string { mu.Lock(); defer mu.Unlock(); c := calls; calls = nil; return c }

	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "dec.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alice", "bob"} {
		db.Create(&models.User{ID: id, Email: id + "@example.com", Name: id})
	}
	teamID := "team-1"
	db.Create(&models.Team{ID: teamID, Name: "QA", CreatedBy: "alice"})
	db.Create(&models.TeamMember{TeamID: teamID, UserID: "alice", Role: "admin"})
	db.Create(&models.TeamMember{TeamID: teamID, UserID: "bob", Role: "member"})
	db.Create(&models.Workspace{ID: "ws-1", Name: "Team", OwnerID: "alice", TeamID: &teamID, Type: "team"})
	cipher, _ := services.NewTokenCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32)))
	enc, _ := cipher.Encrypt("tok")
	// alice's own PAT: bob may read through it but never write as alice.
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.GitConnectionGrant{ConnectionID: "gl1", SubjectKind: "user", SubjectID: "bob", Role: "write"})
	ws := "ws-1"
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", WorkspaceID: &ws, GitConnectionID: "gl1", GitProject: "7"})
	posted := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	r1 := models.MRReview{ID: "r1", WorkspaceID: &ws, LinkID: "l1", GitConnectionID: "gl1", Provider: "gitlab", Project: "7", IID: 1, HeadSHA: "h1", Kind: "round",
		Title: "MER-1 login", Status: "posted", ClaimedBy: "alice", PostedBy: "alice", PostedAt: &posted, AuthorUsername: "bo", ReviewerUsernames: "ada"}
	setReviewFindings(&r1, []models.ReviewFinding{
		{ID: "f1", Severity: "major", File: "a.go", Line: 2, Title: "secret in code", Body: "b", Status: "posted", NoteID: "d1", Inline: true, Verdict: "fixed", VerifiedSHA: "h2"},
		{ID: "f2", Severity: "major", File: "b.go", Line: 9, Title: "IBAN in logs", Body: "b", Status: "posted", NoteID: "d2", Inline: true, Verdict: "partly", VerifiedSHA: "h2"},
		{ID: "f3", Severity: "minor", Title: "naming", Body: "rename", Status: "pending"},
	})
	db.Create(&r1)
	// The round at head: its own finding was raised here (no fix check can
	// judge it before a new commit) and bob claimed it.
	r2 := models.MRReview{ID: "r2", WorkspaceID: &ws, LinkID: "l1", GitConnectionID: "gl1", Provider: "gitlab", Project: "7", IID: 1, HeadSHA: "h2", Kind: "round", BaseSHA: "b1",
		Title: "MER-1 login", Status: "posted", ClaimedBy: "bob", PostedBy: "alice", PostedAt: &posted, AuthorUsername: "bo", ReviewerUsernames: "ada"}
	setReviewFindings(&r2, []models.ReviewFinding{{ID: "1", Severity: "minor", Title: "periodic job", Body: "who calls expire?", Status: "posted", NoteID: "d3"}})
	db.Create(&r2)
	vs, _ := json.Marshal([]models.FindingVerdict{
		{FindingID: "f1", ReviewID: "r1", Verdict: "fixed", Evidence: "removed"},
		{FindingID: "f2", ReviewID: "r1", Verdict: "partly", Evidence: "still logs the IBAN"},
	})
	db.Create(&models.MRVerification{ID: "v1", WorkspaceID: &ws, LinkID: "l1", IID: 1, ReviewID: "r1", FromSHA: "h1", HeadSHA: "h2", Status: "submitted", ClaimedBy: "alice", VerdictsJSON: string(vs)})

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-User")); c.Next() })
	r.GET("/qa/radar", h.Radar)
	r.GET("/qa/mr-timeline", h.MRTimeline)
	r.GET("/qa/verify-context", h.VerifyContext)
	r.GET("/qa/verifications", h.ListVerifications)
	r.POST("/qa/verifications/:id/submit", h.SubmitVerification)
	r.POST("/qa/verifications/:id/apply", h.ApplyVerification)
	r.POST("/qa/verifications/:id/rerun", h.RerunVerification)
	r.POST("/qa/reviews/:id/discard", h.Discard)
	r.POST("/qa/reviews/:id/findings/:fid/thread", h.FindingThread)
	do := func(user, method, path string, body any) (int, string) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rd)
		req.Header.Set("X-User", user)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		resetQACaches()
		return w.Code, w.Body.String()
	}
	finding := func(id, fid string) models.ReviewFinding {
		var row models.MRReview
		db.First(&row, "id = ?", id)
		for _, f := range reviewFindings(&row) {
			if f.ID == fid {
				return f
			}
		}
		t.Fatalf("no finding %s/%s", id, fid)
		return models.ReviewFinding{}
	}
	verdicts := func() []models.FindingVerdict {
		var v models.MRVerification
		db.First(&v, "id = ?", "v1")
		var out []models.FindingVerdict
		_ = json.Unmarshal([]byte(v.VerdictsJSON), &out)
		return out
	}

	// D3: findings on the MR — Discard is refused and the row stays posted.
	if code, body := do("alice", "POST", "/qa/reviews/r1/discard", nil); code != http.StatusConflict || !strings.Contains(body, "already on the MR") {
		t.Fatalf("discard: %d %s", code, body)
	}
	if code, _ := do("alice", "POST", "/qa/reviews/r2/discard", nil); code != http.StatusConflict {
		t.Fatalf("discard r2: %d", code)
	}

	// D4: d1's thread waits on the author (the reviewer wrote last): author's turn.
	if _, body := do("alice", "GET", "/qa/radar?workspaceId=ws-1", nil); !strings.Contains(body, `"ball":"author"`) {
		t.Fatalf("radar before: %s", body)
	}
	if _, body := do("alice", "GET", "/qa/mr-timeline?linkId=l1&iid=1", nil); !strings.Contains(body, `"ball":"author"`) {
		t.Fatalf("MR page before: %s", body)
	}
	if code, body := do("alice", "POST", "/qa/verifications/v1/apply", gin.H{"resolve": []string{"f1"}}); code != 200 || !strings.Contains(body, `"sent":1`) {
		t.Fatalf("apply f1: %d %s", code, body)
	}
	takeCalls()
	// Now the author answered last on every open thread: the reviewer's move,
	// though the partly-fixed finding and the open threads keep it red.
	if _, body := do("alice", "GET", "/qa/radar?workspaceId=ws-1", nil); !strings.Contains(body, `"ball":"reviewer"`) || !strings.Contains(body, `"code":"threads"`) {
		t.Fatalf("radar after: %s", body)
	}
	// The MR page says the same.
	if _, body := do("alice", "GET", "/qa/mr-timeline?linkId=l1&iid=1", nil); !strings.Contains(body, `"ball":"reviewer"`) {
		t.Fatalf("MR page after: %s", body)
	}

	// The bulk reply on f2, so a re-check can make its row appliable again.
	if code, body := do("alice", "POST", "/qa/verifications/v1/apply", gin.H{"reply": []string{"f2"}}); code != 200 || !strings.Contains(body, `"sent":1`) {
		t.Fatalf("apply f2: %d %s", code, body)
	}
	takeCalls()

	// D2 guards: not an approver; a new commit means a new round.
	if code, body := do("bob", "POST", "/qa/verifications/v1/rerun", nil); code != http.StatusForbidden || !strings.Contains(body, "Only the MR") {
		t.Fatalf("bob rerun: %d %s", code, body)
	}
	setHead("h3")
	if code, body := do("alice", "POST", "/qa/verifications/v1/rerun", nil); code != http.StatusConflict || !strings.Contains(body, "new commits") {
		t.Fatalf("rerun moved head: %d %s", code, body)
	}
	setHead("h2")
	// Without a re-check the agent can't claim the commit again.
	if _, body := do("alice", "GET", "/qa/verify-context?linkId=l1&iid=1&claim=1", nil); !strings.Contains(body, "already verified") {
		t.Fatalf("claim before rerun: %s", body)
	}
	if code, body := do("alice", "POST", "/qa/verifications/v1/rerun", nil); code != 200 || !strings.Contains(body, `"recheckBy":"alice"`) {
		t.Fatalf("rerun: %d %s", code, body)
	}
	code, body := do("alice", "GET", "/qa/verify-context?linkId=l1&iid=1&claim=1", nil)
	if code != 200 || !strings.Contains(body, `"recheck":true`) || !strings.Contains(body, `"claimed":true`) || !strings.Contains(body, "IBAN in logs") || strings.Contains(body, "secret in code") {
		t.Fatalf("recheck claim: %d %s", code, body)
	}
	// The earlier verdicts stay visible while the agent works.
	if _, body := do("alice", "GET", "/qa/verifications?linkId=l1&iid=1", nil); !strings.Contains(body, `"verdict":"partly"`) || !strings.Contains(body, `"applied":"replied"`) {
		t.Fatalf("list during recheck: %s", body)
	}
	// The merge: f1 (resolved) keeps its row; f2 takes the new verdict, keeps
	// the old one as previous and can be applied again.
	if code, body := do("alice", "POST", "/qa/verifications/v1/submit", gin.H{"summary": "again", "verdicts": []gin.H{
		{"findingId": "f2", "verdict": "not_fixed", "evidence": "the author says it is the collection account"},
		{"findingId": "f1", "verdict": "not_fixed", "evidence": "ignored: resolved"},
	}}); code != 200 || !strings.Contains(body, `"recheckBy":""`) {
		t.Fatalf("recheck submit: %d %s", code, body)
	}
	got := verdicts()
	if len(got) != 2 || got[0].Verdict != "fixed" || got[0].Applied != "resolved" ||
		got[1].Verdict != "not_fixed" || got[1].Previous != "partly" || got[1].Applied != "" {
		t.Fatalf("merged verdicts: %+v", got)
	}
	var v models.MRVerification
	db.First(&v, "id = ?", "v1")
	if v.Status != "submitted" || v.RecheckBy != "" || v.RecheckAt != nil {
		t.Fatalf("after recheck: %+v", v)
	}

	// Another approver's re-check is running: alice can neither start one,
	// claim it nor submit into it; once its claim expired she can.
	now := time.Now()
	db.Model(&models.MRVerification{}).Where("id = ?", "v1").Updates(map[string]any{"recheck_by": "bob", "recheck_at": now})
	if code, body := do("alice", "POST", "/qa/verifications/v1/rerun", nil); code != http.StatusConflict || !strings.Contains(body, "Another person") {
		t.Fatalf("rerun during bob's: %d %s", code, body)
	}
	if _, body := do("alice", "GET", "/qa/verify-context?linkId=l1&iid=1&claim=1", nil); !strings.Contains(body, "Another person's agent is re-checking") || strings.Contains(body, `"claimed":true`) {
		t.Fatalf("claim during bob's: %s", body)
	}
	if code, body := do("alice", "POST", "/qa/verifications/v1/submit", gin.H{"verdicts": []gin.H{{"findingId": "f2", "verdict": "fixed", "evidence": "x"}}}); code != http.StatusConflict {
		t.Fatalf("submit during bob's: %d %s", code, body)
	}
	db.Model(&models.MRVerification{}).Where("id = ?", "v1").Update("recheck_at", now.Add(-31*time.Minute))
	// A re-check that never completes: the earlier verdicts can still be acted on.
	if code, body := do("alice", "POST", "/qa/verifications/v1/rerun", nil); code != 200 || !strings.Contains(body, `"recheckBy":"alice"`) {
		t.Fatalf("rerun after bob's expired: %d %s", code, body)
	}

	// D1 guards.
	if code, body := do("bob", "POST", "/qa/reviews/r1/findings/f2/thread", gin.H{"action": "reply", "body": "x"}); code != http.StatusForbidden || !strings.Contains(body, "Only the MR") {
		t.Fatalf("bob on r1: %d %s", code, body)
	}
	if code, body := do("bob", "POST", "/qa/reviews/r2/findings/1/thread", gin.H{"action": "reply", "body": "x"}); code != http.StatusForbidden || !strings.Contains(body, "token belongs to its owner") {
		t.Fatalf("bob with alice's token: %d %s", code, body)
	}
	if code, _ := do("alice", "POST", "/qa/reviews/r1/findings/f3/thread", gin.H{"action": "reply", "body": "x"}); code != http.StatusConflict {
		t.Fatalf("unposted: %d", code)
	}
	if code, _ := do("alice", "POST", "/qa/reviews/r1/findings/f2/thread", gin.H{"action": "reply", "body": "  "}); code != http.StatusBadRequest {
		t.Fatalf("empty reply: %d", code)
	}
	if code, _ := do("alice", "POST", "/qa/reviews/r1/findings/f2/thread", gin.H{"action": "close"}); code != http.StatusBadRequest {
		t.Fatalf("bad action: %d", code)
	}
	setHead("h3")
	if code, body := do("alice", "POST", "/qa/reviews/r1/findings/f2/thread", gin.H{"action": "resolve", "verificationId": "v1"}); code != http.StatusConflict || !strings.Contains(body, "new commits") {
		t.Fatalf("moved head: %d %s", code, body)
	}
	setHead("h2")
	if c := takeCalls(); len(c) != 0 {
		t.Fatalf("a refused action reached GitLab: %v", c)
	}

	// D1: the person accepts the author's explanation and resolves the
	// not-fixed finding from the fix check.
	code, body = do("alice", "POST", "/qa/reviews/r1/findings/f2/thread", gin.H{"action": "resolve", "body": "Collection account, not personal data", "verificationId": "v1"})
	if code != 200 {
		t.Fatalf("resolve f2: %d %s", code, body)
	}
	c := strings.Join(takeCalls(), "\n")
	if !strings.Contains(c, "POST /api/v4/projects/7/merge_requests/1/discussions/d2/notes") || !strings.Contains(c, "✅ Resolved: Collection account") ||
		!strings.Contains(c, "PUT /api/v4/projects/7/merge_requests/1/discussions/d2?resolved=true") {
		t.Fatalf("resolve calls: %s", c)
	}
	if f := finding("r1", "f2"); !f.Resolved || f.ResolvedBy != "alice" {
		t.Fatalf("f2 after resolve: %+v", f)
	}
	if got := verdicts(); got[1].Applied != "resolved" || got[1].PersonAction != "resolve" || got[1].Verdict != "not_fixed" {
		t.Fatalf("f2 row: %+v", got[1])
	}
	// The bulk buttons skip it now; a second click is refused.
	if code, body := do("alice", "POST", "/qa/verifications/v1/apply", gin.H{"reply": []string{"f2"}}); code != 200 || !strings.Contains(body, `"sent":0`) {
		t.Fatalf("bulk after person: %d %s", code, body)
	}
	if code, _ := do("alice", "POST", "/qa/reviews/r1/findings/f2/thread", gin.H{"action": "resolve"}); code != http.StatusConflict {
		t.Fatalf("resolve twice: %d", code)
	}
	// That resolve closed the last open finding: the idle re-check ends.
	db.First(&v, "id = ?", "v1")
	if v.RecheckBy != "" || v.RecheckAt != nil {
		t.Fatalf("idle re-check kept: %+v", v)
	}
	// Nothing open at older commits any more: nothing to re-check.
	if code, body := do("alice", "POST", "/qa/verifications/v1/rerun", nil); code != http.StatusConflict || !strings.Contains(body, "Nothing left") {
		t.Fatalf("rerun with nothing open: %d %s", code, body)
	}

	// D1 on the round's own finding at head (no fix check can judge it yet):
	// a reply in the person's words, then a resolve without a note.
	takeCalls()
	if code, body := do("alice", "POST", "/qa/reviews/r2/findings/1/thread", gin.H{"action": "reply", "body": "Thanks, the airflow DAG calls expire first."}); code != 200 {
		t.Fatalf("reply head finding: %d %s", code, body)
	}
	c = strings.Join(takeCalls(), "\n")
	if !strings.Contains(c, "discussions/d3/notes") || !strings.Contains(c, "the airflow DAG calls expire first.") || strings.Contains(c, "PUT") || strings.Contains(c, "_PatchMan") {
		t.Fatalf("reply calls: %s", c)
	}
	if f := finding("r2", "1"); f.Resolved {
		t.Fatalf("a reply must not resolve: %+v", f)
	}
	if code, body := do("alice", "POST", "/qa/reviews/r2/findings/1/thread", gin.H{"action": "resolve"}); code != 200 {
		t.Fatalf("resolve head finding: %d %s", code, body)
	}
	c = strings.Join(takeCalls(), "\n")
	if !strings.Contains(c, "✅ Resolved by a person") || !strings.Contains(c, "discussions/d3?resolved=true") {
		t.Fatalf("resolve head calls: %s", c)
	}
	// All threads closed: Discard stays refused (the findings are still on the MR).
	if code, _ := do("alice", "POST", "/qa/reviews/r2/discard", nil); code != http.StatusConflict {
		t.Fatalf("discard after resolve: %d", code)
	}
}

// mergeVerdicts on its own (the round submit uses it too): resolved rows
// stay, replied rows reopen, a changed verdict keeps the previous one.
func TestMergeVerdicts(t *testing.T) {
	old := []models.FindingVerdict{
		{FindingID: "a", Verdict: "fixed", Applied: "resolved"},
		{FindingID: "b", Verdict: "partly", Applied: "replied"},
		{FindingID: "c", Verdict: "not_fixed"},
	}
	got := mergeVerdicts(old, []models.FindingVerdict{
		{FindingID: "a", Verdict: "not_fixed"},
		{FindingID: "b", Verdict: "partly", Evidence: "same"},
		{FindingID: "d", Verdict: "obsolete"},
	})
	if len(got) != 4 || got[0].Verdict != "fixed" || got[0].Applied != "resolved" ||
		got[1].Applied != "" || got[1].Previous != "" || got[1].Evidence != "same" ||
		got[2].Verdict != "not_fixed" || got[3].FindingID != "d" {
		t.Fatalf("merge: %+v", got)
	}
	got = mergeVerdicts(got, []models.FindingVerdict{{FindingID: "c", Verdict: "fixed"}})
	if got[2].Previous != "not_fixed" || got[2].Verdict != "fixed" {
		t.Fatalf("previous: %+v", got[2])
	}
	if unapplied([]models.FindingVerdict{{Applied: "resolved"}}) || !unapplied(got) {
		t.Fatal("unapplied")
	}
}
