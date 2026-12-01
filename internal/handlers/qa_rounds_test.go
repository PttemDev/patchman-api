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

// QA_MR_LOOP_RFC Q1.b: an MR that goes back and forth, round by round.
// Round 1 (h1) finds a blocker (posted) and a major (left undecided); round 2
// (h2) fixes the blocker and carries the major; a rebase (h3, new base) makes
// round 3 read the whole diff.
func TestQARoundsFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	var mu sync.Mutex
	head, base := "h1", "b1"
	var calls []string
	var compareQ string
	versions := []map[string]string{{"head_commit_sha": "h1", "base_commit_sha": "b1", "created_at": "2026-12-01T08:00:00Z"}}
	state := func() (string, string) { mu.Lock(); defer mu.Unlock(); return head, base }
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		h, b := state()
		w.Header().Set("Content-Type", "application/json")
		mr := `{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","target_branch":"main","web_url":"u","sha":"` + h +
			`","updated_at":"2026-12-01T10:00:00Z","author":{"username":"bo"},"reviewers":[{"username":"ada"}],"blocking_discussions_resolved":true,"head_pipeline":{"status":"success"},` +
			`"diff_refs":{"base_sha":"` + b + `","start_sha":"s","head_sha":"` + h + `"}}`
		switch {
		case p == "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case p == "/api/v4/projects/7/merge_requests" && r.URL.Query().Get("state") == "opened":
			w.Header().Set("X-Total", "1")
			_, _ = w.Write([]byte("[" + mr + "]"))
		case p == "/api/v4/projects/7/merge_requests":
			_, _ = w.Write([]byte(`[]`))
		case p == "/api/v4/projects/7/merge_requests/1" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(mr))
		case p == "/api/v4/projects/7/merge_requests/1/diffs":
			_, _ = w.Write([]byte(`[{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-x\n+FULL\n"}]`))
		case p == "/api/v4/projects/7/repository/compare":
			mu.Lock()
			compareQ = r.URL.RawQuery
			mu.Unlock()
			_, _ = w.Write([]byte(`{"diffs":[{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-x\n+DELTA\n"}]}`))
		case p == "/api/v4/projects/7/merge_requests/1/versions":
			mu.Lock()
			out := []map[string]string{}
			for i := len(versions) - 1; i >= 0; i-- { // newest first, like GitLab
				out = append(out, versions[i])
			}
			mu.Unlock()
			bb, _ := json.Marshal(out)
			_, _ = w.Write(bb)
		case strings.HasSuffix(p, "/approvals"):
			_, _ = w.Write([]byte(`{"approvals_left":1,"approved_by":[]}`))
		case strings.HasPrefix(p, "/api/v4/projects/7/merge_requests/1/discussions") && r.Method != http.MethodGet:
			bb, _ := io.ReadAll(r.Body)
			mu.Lock()
			calls = append(calls, r.Method+" "+p+" "+string(bb))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"disc-1","notes":[{"id":11}]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gl.Close()

	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "rounds.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db.Create(&models.User{ID: "alice", Email: "alice@example.com", Name: "alice"})
	cipher, _ := services.NewTokenCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{6}, 32)))
	enc, _ := cipher.Encrypt("tok")
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", GitConnectionID: "gl1", GitProject: "7"})

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "alice"); c.Next() })
	r.GET("/qa/review-queue", h.ReviewQueue)
	r.GET("/qa/round-context", h.RoundContext)
	r.POST("/qa/rounds/:id/submit", h.SubmitRound)
	r.POST("/qa/reviews/:id/submit", h.Submit)
	r.PATCH("/qa/reviews/:id/findings/:fid", h.Decide)
	r.POST("/qa/reviews/:id/post", h.Post)
	r.POST("/qa/verifications/:id/apply", h.ApplyVerification)
	r.GET("/qa/radar", h.Radar)
	r.GET("/qa/mr-timeline", h.MRTimeline)
	do := func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		d, _ := out["data"].(map[string]any)
		if d == nil {
			d = out
		}
		return w.Code, d
	}
	queue := func(rounds bool) []map[string]any {
		resetQACaches()
		path := "/qa/review-queue"
		if rounds {
			path += "?rounds=1"
		}
		_, q := do("GET", path, "")
		out := []map[string]any{}
		for _, it := range q["items"].([]any) {
			out = append(out, it.(map[string]any))
		}
		return out
	}
	kinds := func(items []map[string]any) string {
		ks := []string{}
		for _, it := range items {
			ks = append(ks, it["kind"].(string))
		}
		return strings.Join(ks, ",")
	}
	claim := func() map[string]any {
		resetQACaches()
		code, ctx := do("GET", "/qa/round-context?linkId=l1&iid=1&claim=1", "")
		if code != 200 {
			t.Fatalf("round-context %d %v", code, ctx)
		}
		return ctx
	}

	// ── Round 1 (h1): the whole diff, nothing open.
	if k := kinds(queue(true)); k != "round" {
		t.Fatalf("round 1 queue: %s", k)
	}
	c1 := claim()
	rd := c1["round"].(map[string]any)
	if rd["first"] != true || rd["fullDiff"] != true || len(c1["open"].([]any)) != 0 || !strings.Contains(toJSON(c1), "FULL") {
		t.Fatalf("round 1 context: %v", c1)
	}
	cl := c1["claim"].(map[string]any)
	if cl["claimed"] != true {
		t.Fatalf("round 1 claim: %v", cl)
	}
	r1 := cl["roundId"].(string)
	// The full-review submit refuses a round.
	if code, _ := do("POST", "/qa/reviews/"+r1+"/submit", `{"findings":[]}`); code != http.StatusBadRequest {
		t.Fatalf("qa_submit_review on a round: %d", code)
	}
	code, s1 := do("POST", "/qa/rounds/"+r1+"/submit", `{"summary":"r1","findings":[
		{"severity":"major","file":"a.go","line":1,"title":"no timeout","body":"add one"},
		{"severity":"blocker","file":"a.go","line":1,"title":"sql injection","body":"use params"}]}`)
	if code != 200 || s1["status"] != "draft" || s1["kind"] != "round" {
		t.Fatalf("round 1 submit %d %v", code, s1)
	}
	// Sorted by severity: 1 = blocker, 2 = major. Post the blocker, leave the major undecided.
	if code, _ := do("PATCH", "/qa/reviews/"+r1+"/findings/1", `{"status":"approved"}`); code != 200 {
		t.Fatalf("approve: %d", code)
	}
	if code, p := do("POST", "/qa/reviews/"+r1+"/post", ""); code != 200 || p["posted"].(float64) < 1 {
		t.Fatalf("post %d %v", code, p)
	}
	// A submitted round can't be submitted again.
	if code, _ := do("POST", "/qa/rounds/"+r1+"/submit", `{}`); code != http.StatusConflict {
		t.Fatalf("resubmit: %d", code)
	}

	// ── Round 2 (h2): one round item; the old queue still offers review + verify.
	mu.Lock()
	head = "h2"
	versions = append(versions, map[string]string{"head_commit_sha": "h2", "base_commit_sha": "b1", "created_at": "2026-12-01T09:00:00Z"})
	mu.Unlock()
	if k := kinds(queue(true)); k != "round" {
		t.Fatalf("round 2 queue: %s", k)
	}
	if k := kinds(queue(false)); k != "verify,review" {
		t.Fatalf("legacy queue: %s", k)
	}
	c2 := claim()
	rd = c2["round"].(map[string]any)
	mu.Lock()
	cq := compareQ
	mu.Unlock()
	if rd["first"] != false || rd["fullDiff"] != false || rd["sinceSha"] != "h1" || !strings.Contains(cq, "from=h1") || !strings.Contains(toJSON(c2), "DELTA") {
		t.Fatalf("round 2 context: %v (compare %s)", rd, cq)
	}
	open := []string{}
	for _, o := range c2["open"].([]any) {
		m := o.(map[string]any)
		open = append(open, m["findingId"].(string)+":"+map[bool]string{true: "posted", false: "unposted"}[m["posted"].(bool)])
	}
	if strings.Join(open, ",") != r1+"/1:posted,"+r1+"/2:unposted" {
		t.Fatalf("round 2 open: %v", open)
	}
	cl = c2["claim"].(map[string]any)
	r2, vid := cl["roundId"].(string), cl["verificationId"]
	if cl["claimed"] != true || vid == nil {
		t.Fatalf("round 2 claim: %v", cl)
	}
	// While the round is claimed, the head's fix check is claimed too: an
	// old-style agent sees it as taken (others don't see it at all).
	for _, it := range queue(false) {
		if it["kind"] == "verify" && it["claimedBy"] != "alice" {
			t.Fatalf("verify during the round: %v", it)
		}
	}
	var held models.MRVerification
	db.First(&held, "id = ?", vid)
	if held.Status != "claimed" || held.ClaimedBy != "alice" {
		t.Fatalf("round did not claim the fix check: %+v", held)
	}
	// Every open finding needs a verdict.
	if code, e := do("POST", "/qa/rounds/"+r2+"/submit", `{"verdicts":[{"findingId":"`+r1+`/1","verdict":"fixed","evidence":"x"}]}`); code != 400 || !strings.Contains(toJSON(e), r1+"/2") {
		t.Fatalf("missing verdict: %d %v", code, e)
	}
	code, s2 := do("POST", "/qa/rounds/"+r2+"/submit", `{"summary":"r2","verdicts":[
		{"findingId":"`+r1+`/1","verdict":"fixed","evidence":"params now"},
		{"findingId":"`+r1+`/2","verdict":"not_fixed","evidence":"still no timeout"}],
		"findings":[{"severity":"minor","file":"a.go","line":1,"title":"naming","body":"rename"}]}`)
	if code != 200 {
		t.Fatalf("round 2 submit %d %v", code, s2)
	}
	fs := s2["findings"].([]any)
	if len(fs) != 2 || fs[0].(map[string]any)["carriedFrom"] != r1+"/2" || fs[0].(map[string]any)["severity"] != "major" {
		t.Fatalf("round 2 findings: %v", fs)
	}
	var row1 models.MRReview
	db.First(&row1, "id = ?", r1)
	f1 := reviewFindings(&row1)
	if f1[0].Verdict != "fixed" || f1[0].VerifiedSHA != "h2" || f1[1].CarriedTo != r2+"/1" {
		t.Fatalf("round 1 findings after round 2: %+v", f1)
	}
	var v models.MRVerification
	db.First(&v, "id = ?", vid)
	if v.Status != "submitted" || !strings.Contains(v.VerdictsJSON, r1+"/1") || strings.Contains(v.VerdictsJSON, r1+"/2") {
		t.Fatalf("verification: %+v", v)
	}

	// Readiness at h2: the carried major waits for a decision → reviewer's turn.
	resetQACaches()
	_, rad := do("GET", "/qa/radar", "")
	mr0 := rad["mrs"].([]any)[0].(map[string]any)
	rdy := mr0["readiness"].(map[string]any)
	if rdy["ball"] != "reviewer" || rdy["status"] != "red" || rdy["ai"] != "done" {
		t.Fatalf("readiness: %v", rdy)
	}
	for _, it := range rdy["items"].([]any) {
		m := it.(map[string]any)
		if m["key"] == "findings" && (m["state"] != "red" || m["code"] != "undecided") {
			t.Fatalf("findings item: %v", m)
		}
	}

	// Apply sends only the posted finding's reply; a stray verdict on an
	// unposted finding never reaches GitLab.
	var vs []models.FindingVerdict
	_ = json.Unmarshal([]byte(v.VerdictsJSON), &vs)
	vs = append(vs, models.FindingVerdict{FindingID: r2 + "/2", ReviewID: r2, Verdict: "fixed"})
	b, _ := json.Marshal(vs)
	db.Model(&v).Update("verdicts_json", string(b))
	mu.Lock()
	before := len(calls)
	mu.Unlock()
	code, ap := do("POST", "/qa/verifications/"+v.ID+"/apply", `{"resolve":["`+r1+`/1","`+r2+`/2"]}`)
	mu.Lock()
	sent := calls[before:]
	mu.Unlock()
	if code != 200 || ap["sent"].(float64) != 1 || len(sent) != 2 { // reply + resolve for r1/1 only
		t.Fatalf("apply %d %v calls=%v", code, ap, sent)
	}

	// ── Timeline: two rounds from GitLab versions, newest first.
	_, tl := do("GET", "/qa/mr-timeline?linkId=l1&iid=1", "")
	rounds := tl["rounds"].([]any)
	if tl["source"] != "versions" || len(rounds) != 2 {
		t.Fatalf("timeline: %v", toJSON(tl))
	}
	top := rounds[0].(map[string]any)
	if top["n"].(float64) != 2 || top["sha"] != "h2" || top["current"] != true || top["check"].(map[string]any)["carried"].(float64) != 1 || top["verify"] == nil {
		t.Fatalf("round 2 in timeline: %v", top)
	}
	if tl["mr"].(map[string]any)["readiness"] == nil {
		t.Fatal("timeline mr has no readiness")
	}

	// ── Round 3 (h3, rebased onto b2): whole diff, the carried major still open.
	mu.Lock()
	head, base = "h3", "b2"
	versions = append(versions, map[string]string{"head_commit_sha": "h3", "base_commit_sha": "b2", "created_at": "2026-12-01T10:00:00Z"})
	mu.Unlock()
	c3 := claim()
	rd = c3["round"].(map[string]any)
	if rd["fullDiff"] != true || c3["compareNote"] == nil || !strings.Contains(toJSON(c3), "FULL") {
		t.Fatalf("round 3 (rebase) context: %v", rd)
	}
	open3 := c3["open"].([]any)
	if len(open3) != 1 || open3[0].(map[string]any)["findingId"] != r2+"/1" {
		t.Fatalf("round 3 open: %v", open3)
	}
	_, tl3 := do("GET", "/qa/mr-timeline?linkId=l1&iid=1", "")
	if r3 := tl3["rounds"].([]any)[0].(map[string]any); r3["n"].(float64) != 3 || r3["rebase"] != true {
		t.Fatalf("round 3 in timeline: %v", r3)
	}
	var nEv int64
	db.Model(&models.QAMREvent{}).Where("link_id = ? AND kind = ?", "l1", "round_checked").Count(&nEv)
	if nEv != 2 {
		t.Fatalf("round_checked events: %d", nEv)
	}
}

// Webhook MR events feed the timeline: approved and merged.
func TestQAWebhookRecordsMREvents(t *testing.T) {
	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "wh.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	l := models.QAProjectLink{ID: "l1", UserID: "alice", GitConnectionID: "gl1", GitProject: "7"}
	db.Create(&l)
	h := NewQAWebhookHandler(db)
	ev := gitlabEvent{ObjectKind: "merge_request"}
	ev.ObjectAttributes.IID, ev.ObjectAttributes.LastCommit.ID = 1, "h1"
	ev.User.Username = "ada"
	for _, a := range []string{"update", "approved", "merge"} {
		ev.ObjectAttributes.Action = a
		h.handle(l, ev)
	}
	var kinds []string
	db.Model(&models.QAMREvent{}).Where("link_id = ?", "l1").Order("at ASC").Pluck("kind", &kinds)
	if strings.Join(kinds, ",") != "approved,merged" {
		t.Fatalf("events: %v", kinds)
	}
	// round_seen is recorded once per commit.
	for i := 0; i < 3; i++ {
		recordMREvent(db, nil, "l1", 1, "h2", "round_seen", "", "", nil)
	}
	var n int64
	db.Model(&models.QAMREvent{}).Where("kind = ?", "round_seen").Count(&n)
	if n != 1 {
		t.Fatalf("round_seen rows: %d", n)
	}
}

// The Git tool knows a project by its numeric id; a QA link may store the
// path. The lookup matches either, after the caller's own mapping.
func TestQALinkLookup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.EscapedPath() {
		case "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case "/api/v4/projects/grp%2Fapp":
			_, _ = w.Write([]byte(`{"id":7}`))
		case "/api/v4/projects/grp%2Fother":
			_, _ = w.Write([]byte(`{"id":9}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer gl.Close()
	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "lk.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db.Create(&models.User{ID: "alice", Email: "alice@example.com", Name: "alice"})
	cipher, _ := services.NewTokenCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	enc, _ := cipher.Encrypt("tok")
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.GitConnection{ID: "gl2", UserID: "alice", Name: "gl2", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", GitConnectionID: "gl1", GitProject: "grp/app"})
	db.Create(&models.QAProjectLink{ID: "l2", UserID: "alice", GitConnectionID: "gl1", GitProject: "grp/other"})
	// l3 is on gl2, but alice maps it to her own gl1.
	db.Create(&models.QAProjectLink{ID: "l3", UserID: "alice", GitConnectionID: "gl2", GitProject: "7"})
	db.Create(&models.QALinkConnectionMap{ID: "m1", LinkID: "l3", UserID: "alice", GitConnectionID: "gl1"})
	// Someone else's personal link is never visible.
	db.Create(&models.QAProjectLink{ID: "l4", UserID: "bob", GitConnectionID: "gl1", GitProject: "7"})

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "alice"); c.Next() })
	r.GET("/qa/links/lookup", h.LinkLookup)
	ids := func(q string) string {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/qa/links/lookup?"+q, nil))
		var out struct {
			Data []map[string]any `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		got := []string{}
		for _, d := range out.Data {
			got = append(got, d["linkId"].(string))
		}
		return strings.Join(got, ",")
	}
	if got := ids("gitConnectionId=gl1&project=7"); got != "l1,l3" {
		t.Fatalf("by id: %q", got)
	}
	// The path resolves to id 7 (case-insensitive, cached), so l3 — stored
	// as "7" — is the same project.
	if got := ids("gitConnectionId=gl1&project=GRP/APP"); got != "l1,l3" {
		t.Fatalf("by path: %q", got)
	}
	if got := ids("gitConnectionId=gl1&project=grp/other"); got != "l2" {
		t.Fatalf("other project: %q", got)
	}
	if got := ids("gitConnectionId=gl2&project=7"); got != "" {
		t.Fatalf("mapped away from gl2: %q", got)
	}
}

// Discarding a round reopens the unposted findings it closed or carried, so
// the next check at that commit judges them again.
func TestQARoundDiscardReopens(t *testing.T) {
	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "undo.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	h := &QARadarHandler{db: db}
	r1 := models.MRReview{ID: "r1", LinkID: "l1", IID: 1, HeadSHA: "h1", Kind: "round", Status: "stale"}
	setReviewFindings(&r1, []models.ReviewFinding{
		{ID: "1", Severity: "major", Title: "carried", Status: "pending", Verdict: "not_fixed", VerifiedSHA: "h2", CarriedTo: "r2/1"},
		{ID: "2", Severity: "blocker", Title: "closed", Status: "approved", Verdict: "fixed", VerifiedSHA: "h2"},
		{ID: "3", Severity: "major", Title: "posted", Status: "posted", Verdict: "fixed", VerifiedSHA: "h2", NoteID: "d"},
	})
	r2 := models.MRReview{ID: "r2", LinkID: "l1", IID: 1, HeadSHA: "h2", Kind: "round", Status: "discarded"}
	setReviewFindings(&r2, []models.ReviewFinding{{ID: "1", Severity: "major", Title: "carried", Status: "pending", CarriedFrom: "r1/1"}})
	db.Create(&r1)
	db.Create(&r2)
	if n := len(h.roundOpenFindings("l1", 1, "h2")); n != 0 {
		t.Fatalf("before undo: %d open", n)
	}
	h.undoRound(&r2)
	got := []string{}
	for _, o := range h.roundOpenFindings("l1", 1, "h2") {
		got = append(got, o.ref())
	}
	// The posted one keeps its verdict (it lives in the head's fix check).
	if strings.Join(got, ",") != "r1/1,r1/2" {
		t.Fatalf("after undo: %v", got)
	}
}

// A full review (made before rounds) at head re-read the whole MR: older
// unposted findings don't keep the MR red with no job for anyone.
func TestReadinessAfterFullReview(t *testing.T) {
	old := &models.MRReview{ID: "r0", HeadSHA: "h1", Status: "stale"}
	setReviewFindings(old, []models.ReviewFinding{{ID: "1", Severity: "major", Title: "undecided", Status: "pending"}})
	full := &models.MRReview{ID: "r1", HeadSHA: "h2", Status: "draft"}
	setReviewFindings(full, []models.ReviewFinding{})
	m := &radarMR{HeadSHA: "h2"}
	if in := readinessFrom(m, []*models.MRReview{old, full}, mrTests{}, time.Now()); in.UnjudgedOld != 0 || in.Check != "done" {
		t.Fatalf("full review at head: %+v", in)
	}
	full.Kind = "round"
	if in := readinessFrom(m, []*models.MRReview{old, full}, mrTests{}, time.Now()); in.UnjudgedOld != 1 {
		t.Fatalf("round at head that skipped it: %+v", in)
	}
}
