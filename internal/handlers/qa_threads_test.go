package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"patchman-be/internal/config"
	"patchman-be/internal/database"
	"patchman-be/internal/models"
	"patchman-be/internal/services"

	"github.com/gin-gonic/gin"
)

// Thread replies: the author answers on a finding's thread (and once outside
// any thread). The Hub, the radar / Inbox and the agents' contexts see it;
// system notes and PatchMan's own notes never count as a reply.
func TestQAThreadReplies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	const (
		find1 = `{"id":1,"body":"finding one","system":false,"created_at":"2026-12-07T10:00:00Z","author":{"name":"Ada","username":"ada"},"resolvable":true,"resolved":false}`
		sys1  = `{"id":2,"body":"changed this line in version 2","system":true,"created_at":"2026-12-07T10:30:00Z","author":{"name":"Bo","username":"bo"}}`
		rep1  = `{"id":3,"body":"Fixed; DB_PASSWORD=Sup3rS3cret! was test data","system":false,"created_at":"2026-12-07T11:00:00Z","author":{"name":"Bo","username":"bo"}}`
		find2 = `{"id":4,"body":"finding two","system":false,"created_at":"2026-12-07T10:00:00Z","author":{"name":"Ada","username":"ada"},"resolvable":true,"resolved":false}`
		rep2  = `{"id":5,"body":"why?","system":false,"created_at":"2026-12-07T11:00:00Z","author":{"name":"Bo","username":"bo"}}`
		rep2b = `{"id":6,"body":"because the timeout is unbounded","system":false,"created_at":"2026-12-07T12:00:00Z","author":{"name":"Ada","username":"ada"}}`
	)
	page2 := `[{"id":"d1","notes":[` + find1 + `,` + sys1 + `,` + rep1 + `]},` +
		`{"id":"d2","notes":[` + find2 + `,` + rep2 + `,` + rep2b + `]},` +
		`{"id":"s1","notes":[{"id":7,"body":"**AI review summary**","system":false,"created_at":"2026-12-07T10:00:00Z","author":{"username":"ada"}}]},` +
		`{"id":"g0","notes":[{"id":8,"body":"old remark","system":false,"created_at":"2026-12-06T09:00:00Z","author":{"username":"bo"}}]},` +
		`{"id":"g1","notes":[{"id":9,"body":"top-level answer: the IBAN is ours","system":false,"created_at":"2026-12-07T12:30:00Z","author":{"name":"Bo","username":"bo"}}]},` +
		`{"id":"g2","notes":[{"id":10,"body":"> x\n\n✅ Verified\n\n_PatchMan fix check, applied by a person_","system":false,"created_at":"2026-12-07T13:00:00Z","author":{"username":"ada"}}]}]`
	page1 := make([]string, 100)
	for i := range page1 {
		page1[i] = fmt.Sprintf(`{"id":"sys%d","notes":[{"id":%d,"body":"added 1 commit","system":true,"created_at":"2026-12-07T09:00:00Z","author":{"username":"bo"}}]}`, i, 1000+i)
	}
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case p == "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case p == "/api/v4/projects/7/merge_requests" && r.URL.Query().Get("state") == "opened":
			w.Header().Set("X-Total", "1")
			_, _ = w.Write([]byte(`[{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","sha":"h2","updated_at":"2026-12-07T13:00:00Z","author":{"username":"bo"},"reviewers":[{"username":"ada"}]}]`))
		case p == "/api/v4/projects/7/merge_requests/1" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","target_branch":"main","web_url":"u","sha":"h2","author":{"username":"bo"},"reviewers":[{"username":"ada"}],"diff_refs":{"base_sha":"b1","start_sha":"s1","head_sha":"h2"}}`))
		case p == "/api/v4/projects/7/merge_requests/1/discussions":
			if r.URL.Query().Get("page") == "2" {
				w.Header().Set("X-Page", "2")
				w.Header().Set("X-Next-Page", "")
				_, _ = w.Write([]byte(page2))
				return
			}
			w.Header().Set("X-Page", "1")
			w.Header().Set("X-Next-Page", "2")
			_, _ = w.Write([]byte("[" + strings.Join(page1, ",") + "]"))
		case p == "/api/v4/projects/7/repository/compare":
			_, _ = w.Write([]byte(`{"diffs":[{"old_path":"a.go","new_path":"a.go","diff":"@@ -2 +2 @@\n-x\n+y\n"}]}`))
		case strings.HasSuffix(p, "/approvals"):
			_, _ = w.Write([]byte(`{"approvals_left":1,"approved_by":[]}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gl.Close()

	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "thr.db"), "")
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
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	ws := "ws-1"
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", WorkspaceID: &ws, GitConnectionID: "gl1", GitProject: "7"})
	posted := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	rev := models.MRReview{ID: "r1", WorkspaceID: &ws, LinkID: "l1", GitConnectionID: "gl1", Provider: "gitlab", Project: "7", IID: 1, HeadSHA: "h1",
		Title: "MER-1 login", Status: "posted", ClaimedBy: "alice", PostedBy: "alice", PostedAt: &posted, SummaryNoteID: "s1", AuthorUsername: "bo", ReviewerUsernames: "ada"}
	setReviewFindings(&rev, []models.ReviewFinding{
		{ID: "f1", Severity: "major", File: "a.go", Line: 2, Title: "secret in code", Body: "password committed", Status: "posted", NoteID: "d1", Inline: true},
		{ID: "f2", Severity: "major", File: "b.go", Line: 9, Title: "no timeout", Body: "http call without timeout", Status: "posted", NoteID: "d2", Inline: true},
		{ID: "f3", Severity: "minor", Title: "naming", Body: "rename", Status: "pending"},
	})
	db.Create(&rev)

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-User")); c.Next() })
	r.GET("/qa/threads", h.Threads)
	r.GET("/qa/verify-context", h.VerifyContext)
	r.GET("/qa/round-context", h.RoundContext)
	r.GET("/qa/radar", h.Radar)
	r.GET("/qa/inbox", h.Inbox)
	do := func(user, path string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-User", user)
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

	// Hub: replies per finding (page 2 of the discussions), system notes
	// left out; general = comments since the first post, minus PatchMan's own.
	code, thr := do("alice", "/qa/threads?linkId=l1&iid=1")
	if code != 200 {
		t.Fatalf("threads: %d %v", code, thr)
	}
	ths, _ := thr["threads"].(map[string]any)
	t1, _ := ths["r1/f1"].(map[string]any)
	t2, _ := ths["r1/f2"].(map[string]any)
	if t1 == nil || t2 == nil {
		t.Fatalf("threads missing: %s", toJSON(thr))
	}
	if reps, _ := t1["replies"].([]any); len(reps) != 1 || !strings.Contains(toJSON(reps), `"username":"bo"`) || strings.Contains(toJSON(reps), "version 2") {
		t.Fatalf("f1 replies: %s", toJSON(t1))
	}
	if t1["authorReplied"] != true || t1["resolved"] != false {
		t.Fatalf("f1 flags: %s", toJSON(t1))
	}
	if t2["authorReplied"] != nil {
		t.Fatalf("f2: the reviewer answered last, not the author: %s", toJSON(t2))
	}
	gen := toJSON(thr["general"])
	if !strings.Contains(gen, "the IBAN is ours") || strings.Contains(gen, "old remark") || strings.Contains(gen, "AI review summary") || strings.Contains(gen, "PatchMan fix check") {
		t.Fatalf("general: %s", gen)
	}

	// Radar: authorReplied on the MR (1 thread); alice, who posted the
	// review, gets an Inbox item; bob does not.
	_, rad := do("alice", "/qa/radar?workspaceId=ws-1")
	if js := toJSON(rad); !strings.Contains(js, `{"kind":"authorReplied","reason":"1"}`) || !strings.Contains(js, `"replied":1`) {
		t.Fatalf("radar: %s", js)
	}
	resetQACaches()
	_, inb := do("alice", "/qa/inbox?workspaceId=ws-1")
	if js := toJSON(inb); !strings.Contains(js, `"kind":"replied"`) {
		t.Fatalf("inbox alice: %s", js)
	}
	resetQACaches()
	_, inbB := do("bob", "/qa/inbox?workspaceId=ws-1")
	if js := toJSON(inbB); strings.Contains(js, `"kind":"replied"`) {
		t.Fatalf("inbox bob: %s", js)
	}

	// Agents: replies (secret-redacted) and the MR's other comments, with
	// the guidance that they are claims.
	code, vc := do("alice", "/qa/verify-context?linkId=l1&iid=1")
	js := toJSON(vc)
	if code != 200 || !strings.Contains(js, "Fixed; DB_PASSWORD") || strings.Contains(js, "Sup3rS3cret") || !strings.Contains(js, `"authorReplied":true`) ||
		!strings.Contains(js, "claims, not evidence") || !strings.Contains(js, "the IBAN is ours") || !strings.Contains(js, `"threadResolved":false`) {
		t.Fatalf("verify context: %d %s", code, js)
	}
	code, rc := do("alice", "/qa/round-context?linkId=l1&iid=1")
	js = toJSON(rc)
	if code != 200 || !strings.Contains(js, `"replies"`) || strings.Contains(js, "Sup3rS3cret") || !strings.Contains(js, "claims, not evidence") || !strings.Contains(js, "the IBAN is ours") {
		t.Fatalf("round context: %d %s", code, js)
	}
}

// The Code tab reads every page of an MR's discussions: the newest would
// otherwise be cut off on an MR with many pushes.
func TestMRDiscussionsPaginates(t *testing.T) {
	items := make([]string, 100)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":"s%d","notes":[{"id":%d,"body":"added 1 commit","system":true,"author":{"username":"bo"}}]}`, i, i+100)
	}
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v4")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case p == "/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case strings.HasSuffix(p, "/discussions") && r.URL.Query().Get("page") == "2":
			w.Header().Set("X-Page", "2")
			_, _ = w.Write([]byte(`[{"id":"late","notes":[{"id":9,"body":"answered","system":false,"author":{"username":"bo"}}]}]`))
		case strings.HasSuffix(p, "/discussions"):
			w.Header().Set("X-Page", "1")
			w.Header().Set("X-Next-Page", "2")
			_, _ = w.Write([]byte("[" + strings.Join(items, ",") + "]"))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gl.Close()
	h := mrRig(t, gl, "read")
	code, out := callMR(h.MRDiscussions, "owner", "GET", "project=7&iid=4", nil)
	if code != 200 || !strings.Contains(toJSON(out), `"answered"`) {
		t.Fatalf("discussions: %d %s", code, toJSON(out))
	}
}
