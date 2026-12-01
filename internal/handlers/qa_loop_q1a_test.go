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

// QA_MR_LOOP_RFC Q1.a: a fix check covers the open findings of every older
// posted review, not only the latest one. Two reviews (h0, h1) each left a
// finding with the same positional id "f1"; the MR is now at h2.
func TestQAVerifyCoversEveryReview(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	var mu sync.Mutex
	var calls []string
	var compareQuery string
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case p == "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case p == "/api/v4/projects/7/merge_requests" && r.URL.Query().Get("state") == "opened":
			w.Header().Set("X-Total", "1")
			_, _ = w.Write([]byte(`[{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","sha":"h2","updated_at":"2026-11-27T10:00:00Z","author":{"username":"bo"},"reviewers":[{"username":"ada"}]}]`))
		case p == "/api/v4/projects/7/merge_requests/1" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","target_branch":"main","web_url":"u","sha":"h2","author":{"username":"bo"},"reviewers":[{"username":"ada"}],"diff_refs":{"base_sha":"b1","start_sha":"s1","head_sha":"h2"}}`))
		case p == "/api/v4/projects/7/repository/compare":
			mu.Lock()
			compareQuery = r.URL.RawQuery
			mu.Unlock()
			_, _ = w.Write([]byte(`{"diffs":[{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-x\n+y\n"}]}`))
		case strings.HasPrefix(p, "/api/v4/projects/7/merge_requests/1/discussions/") && r.Method != http.MethodGet:
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			calls = append(calls, r.Method+" "+r.URL.RequestURI()+" "+string(b))
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"n1"}`))
		case strings.HasSuffix(p, "/approvals"):
			_, _ = w.Write([]byte(`{"approvals_left":1,"approved_by":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gl.Close()

	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "q1a.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db.Create(&models.User{ID: "alice", Email: "alice@example.com", Name: "alice"})
	cipher, _ := services.NewTokenCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32)))
	enc, _ := cipher.Encrypt("tok")
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", GitConnectionID: "gl1", GitProject: "7"})
	mk := func(id, sha, noteID, title string, updated time.Time) {
		rev := models.MRReview{ID: id, LinkID: "l1", GitConnectionID: "gl1", Provider: "gitlab", Project: "7", IID: 1, HeadSHA: sha,
			Title: "MER-1 login", Status: "posted", ClaimedBy: "alice", AuthorUsername: "bo", ReviewerUsernames: "ada", UpdatedAt: updated, CreatedAt: updated}
		setReviewFindings(&rev, []models.ReviewFinding{{ID: "f1", Severity: "major", File: "a.go", Line: 1, Title: title, Body: title, Status: "posted", NoteID: noteID, Inline: true}})
		if err := db.Create(&rev).Error; err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	mk("r0", "h0", "d0", "old finding", now.Add(-3*time.Hour))
	mk("r1", "h1", "d1", "new finding", now.Add(-2*time.Hour))
	// A review at the current head: not part of the fix check.
	mk("r2", "h2", "d2", "head finding", now.Add(-time.Hour))

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-User")); c.Next() })
	r.GET("/qa/radar", h.Radar)
	r.GET("/qa/verify-context", h.VerifyContext)
	r.POST("/qa/verifications/:id/submit", h.SubmitVerification)
	r.POST("/qa/verifications/:id/apply", h.ApplyVerification)
	do := func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-User", "alice")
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

	// The radar counts both reviews' open findings.
	if _, rad := do("GET", "/qa/radar", ""); !strings.Contains(toJSON(rad), `"openFindings":2`) {
		t.Fatalf("radar: %s", toJSON(rad))
	}

	// The context lists both findings, the older one under "<reviewId>/<id>",
	// and the diff starts at the oldest reviewed commit.
	code, ctx := do("GET", "/qa/verify-context?linkId=l1&iid=1&claim=1", "")
	if code != 200 {
		t.Fatalf("verify-context %d %v", code, ctx)
	}
	ids := []string{}
	for _, f := range ctx["findings"].([]any) {
		ids = append(ids, f.(map[string]any)["id"].(string))
	}
	if strings.Join(ids, ",") != "f1,r0/f1" || ctx["reviewId"] != "r1" || ctx["fromSha"] != "h0" || !strings.Contains(toJSON(ctx), `"raisedAt":"h0"`) {
		t.Fatalf("context ids=%v reviewId=%v fromSha=%v", ids, ctx["reviewId"], ctx["fromSha"])
	}
	mu.Lock()
	cq := compareQuery
	mu.Unlock()
	if !strings.Contains(cq, "from=h0") || !strings.Contains(cq, "to=h2") {
		t.Fatalf("compare range: %s", cq)
	}
	vid := ctx["verification"].(map[string]any)["id"].(string)

	// A finding of a review of another MR can't be smuggled in.
	if code, _ := do("POST", "/qa/verifications/"+vid+"/submit", `{"verdicts":[{"findingId":"rX/f1","verdict":"fixed"}]}`); code != http.StatusBadRequest {
		t.Fatalf("unknown review: %d", code)
	}
	// Nor a finding of the review at the check's own head.
	if code, _ := do("POST", "/qa/verifications/"+vid+"/submit", `{"verdicts":[{"findingId":"r2/f1","verdict":"fixed"}]}`); code != http.StatusBadRequest {
		t.Fatalf("head review's finding: %d", code)
	}
	code, sub := do("POST", "/qa/verifications/"+vid+"/submit",
		`{"verdicts":[{"findingId":"f1","verdict":"fixed","evidence":"a.go:1 gone"},{"findingId":"r0/f1","verdict":"not_fixed","evidence":"a.go:1"}]}`)
	if code != 200 || sub["status"] != "submitted" {
		t.Fatalf("submit %d %v", code, sub)
	}

	// Each verdict landed on its own review.
	verdictOf := func(id string) string {
		var rv models.MRReview
		db.First(&rv, "id = ?", id)
		return reviewFindings(&rv)[0].Verdict
	}
	if verdictOf("r1") != "fixed" || verdictOf("r0") != "not_fixed" {
		t.Fatalf("verdicts r1=%q r0=%q", verdictOf("r1"), verdictOf("r0"))
	}

	// One check per commit: only r0 is still open now (r1 fixed), yet claiming
	// again at h2 finds the existing check instead of opening a second one,
	// and the ids keep resolving against its primary (r1).
	_, again := do("GET", "/qa/verify-context?linkId=l1&iid=1&claim=1", "")
	if ver := again["verification"].(map[string]any); ver["claimed"] != false || ver["id"] != vid || again["reviewId"] != "r1" {
		t.Fatalf("re-claim: %v reviewId=%v", ver, again["reviewId"])
	}
	if fs := again["findings"].([]any); len(fs) != 1 || fs[0].(map[string]any)["id"] != "r0/f1" {
		t.Fatalf("re-claim findings: %v", fs)
	}
	var n int64
	db.Model(&models.MRVerification{}).Where("link_id = ? AND iid = ? AND head_sha = ?", "l1", 1, "h2").Count(&n)
	if n != 1 {
		t.Fatalf("%d checks at h2", n)
	}

	// Checked at this head: nothing left for the radar to flag.
	resetQACaches()
	if _, rad := do("GET", "/qa/radar", ""); !strings.Contains(toJSON(rad), `"openFindings":0`) || !strings.Contains(toJSON(rad), `"signals":[]`) {
		t.Fatalf("radar after check: %s", toJSON(rad))
	}

	// Apply reaches both threads: d1 resolved (fixed), d0 replied (not fixed).
	code, ap := do("POST", "/qa/verifications/"+vid+"/apply", `{"resolve":["f1"],"reply":["r0/f1"]}`)
	if code != 200 || ap["sent"].(float64) != 2 {
		t.Fatalf("apply %d %v", code, ap)
	}
	mu.Lock()
	got := strings.Join(calls, "\n")
	mu.Unlock()
	if !strings.Contains(got, "discussions/d1?resolved=true") || !strings.Contains(got, "discussions/d0/notes") || strings.Contains(got, "d0?resolved=true") {
		t.Fatalf("apply calls:\n%s", got)
	}
	var r1 models.MRReview
	db.First(&r1, "id = ?", "r1")
	if !reviewFindings(&r1)[0].Resolved {
		t.Fatal("r1's finding not marked resolved")
	}
}

func TestVerifyRefRoundTrip(t *testing.T) {
	for _, tc := range []struct{ primary, review, id string }{{"r1", "r1", "f1"}, {"r1", "r0", "f1"}, {"r1", "6f1c-uuid", "3"}} {
		ref := verifyRef(tc.primary, tc.review, tc.id)
		if rv, id := splitVerifyRef(tc.primary, ref); rv != tc.review || id != tc.id {
			t.Fatalf("%v: ref %q → %q %q", tc, ref, rv, id)
		}
	}
}

// D10: the MR's author gets the fix check in their Inbox even when someone
// else's agent wrote and posted the review.
func TestInboxVerifyReachesAuthor(t *testing.T) {
	m := &radarMR{Ref: "mr:l1:1", GitConnectionID: "gl1", Author: radarUser{Username: "Bo"}, OpenFindings: 2, verifyOwners: []string{"alice"}}
	res := &radarResult{MRs: []*radarMR{m}, Me: map[string]string{"gl1": "bo"}}
	has := func(items []inboxItem) bool {
		for _, it := range items {
			if it.Kind == "verify" {
				return true
			}
		}
		return false
	}
	if !has(inboxFromRadar(res, "bob")) {
		t.Fatal("author (bob, git user bo) got no verify item")
	}
	if !has(inboxFromRadar(&radarResult{MRs: []*radarMR{m}, Me: map[string]string{}}, "alice")) {
		t.Fatal("review owner lost the verify item")
	}
	if has(inboxFromRadar(&radarResult{MRs: []*radarMR{m}, Me: map[string]string{"gl1": "zed"}}, "carol")) {
		t.Fatal("a stranger got the verify item")
	}
}

// D9: an agent (MCP) can't save an MR / Jira-linked test case as active;
// people can, and agents' unlinked cases are untouched.
func TestAgentLinkedTestCasesStayDraft(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "d9.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db.Create(&models.User{ID: "alice", Email: "alice@example.com", Name: "alice"})
	h := NewTestCaseHandler(db)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "alice"); c.Next() })
	r.POST("/test-cases", h.Create)
	r.PUT("/test-cases/:id", h.Update)
	do := func(agent bool, method, path, body string) map[string]any {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if agent {
			req.Header.Set(mcpClientHeader, mcpClientHeaderValue)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var out struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if out.Data == nil {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return out.Data
	}
	steps := `"[{\"stepNo\":1,\"type\":\"wait\",\"wait\":{\"ms\":1}}]"`

	agentMR := do(true, "POST", "/test-cases", `{"title":"t1","status":"active","mrRef":"l1:1","steps":`+steps+`}`)
	if agentMR["status"] != "draft" {
		t.Fatalf("agent + mrRef: %v", agentMR["status"])
	}
	if c := do(true, "POST", "/test-cases", `{"title":"t2","status":"active","jiraKey":"mer-1"}`); c["status"] != "draft" {
		t.Fatalf("agent + jiraKey: %v", c["status"])
	}
	if c := do(true, "POST", "/test-cases", `{"title":"t3","status":"active"}`); c["status"] != "active" {
		t.Fatalf("agent, unlinked: %v", c["status"])
	}
	person := do(false, "POST", "/test-cases", `{"title":"t4","status":"active","mrRef":"l1:1"}`)
	if person["status"] != "active" {
		t.Fatalf("person + mrRef: %v", person["status"])
	}

	id := person["id"].(string)
	// An agent renaming an active linked case leaves it active…
	if c := do(true, "PUT", "/test-cases/"+id, `{"title":"renamed"}`); c["status"] != "active" {
		t.Fatalf("agent rename: %v", c["status"])
	}
	// …but changing its steps or status makes it a draft again.
	if c := do(true, "PUT", "/test-cases/"+id, `{"steps":`+steps+`}`); c["status"] != "draft" {
		t.Fatalf("agent steps: %v", c["status"])
	}
	if c := do(true, "PUT", "/test-cases/"+id, `{"status":"active"}`); c["status"] != "draft" {
		t.Fatalf("agent activates: %v", c["status"])
	}
	// A person activates it.
	if c := do(false, "PUT", "/test-cases/"+id, `{"status":"active"}`); c["status"] != "active" {
		t.Fatalf("person activates: %v", c["status"])
	}
	// Two-step bypass: an unlinked active case, then an agent links it.
	plain := do(true, "POST", "/test-cases", `{"title":"t5","status":"active","steps":`+steps+`}`)
	if plain["status"] != "active" {
		t.Fatalf("unlinked: %v", plain["status"])
	}
	if c := do(true, "PUT", "/test-cases/"+plain["id"].(string), `{"mrRef":"l1:1"}`); c["status"] != "draft" {
		t.Fatalf("agent links an active case: %v", c["status"])
	}
}
