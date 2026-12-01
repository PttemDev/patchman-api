package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"patchman-be/internal/config"
	"patchman-be/internal/database"
	"patchman-be/internal/models"
	"patchman-be/internal/qaskill"
	"patchman-be/internal/services"

	"github.com/gin-gonic/gin"
)

// QA_AGENT_RULES_PLAN Q1.d-1: the default method, team + personal rules and
// a run note reach the agent's context and are recorded on the claimed check.
func TestQAAgentRules(t *testing.T) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	gl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		mr := `{"iid":1,"title":"MER-1 login","state":"opened","source_branch":"f","target_branch":"main","web_url":"u","sha":"h1",` +
			`"author":{"username":"ada"},"reviewers":[],"diff_refs":{"base_sha":"b1","start_sha":"s","head_sha":"h1"}}`
		switch {
		case p == "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"ada"}`))
		case p == "/api/v4/projects/7/merge_requests/1":
			_, _ = w.Write([]byte(mr))
		case p == "/api/v4/projects/7/merge_requests/1/diffs":
			_, _ = w.Write([]byte(`[{"old_path":"a.go","new_path":"a.go","diff":"@@ -1 +1 @@\n-x\n+y\n"}]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer gl.Close()

	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "rules.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	db.Create(&models.User{ID: "alice", Email: "alice@example.com", Name: "alice"})
	cipher, _ := services.NewTokenCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{6}, 32)))
	enc, _ := cipher.Encrypt("tok")
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", GitConnectionID: "gl1", GitProject: "7"})
	db.Create(&models.QASettings{ID: "s1", UserID: "alice", ReviewGuide: "Money is decimal."})
	db.Create(&models.QAUserRules{UserID: "bob", Body: "BOB-ONLY rule"})

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	sh := NewQASettingsHandler(db)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "alice"); c.Next() })
	r.GET("/qa/my-rules", sh.MyRules)
	r.PUT("/qa/my-rules", sh.PutMyRules)
	r.GET("/qa/round-context", h.RoundContext)
	r.GET("/qa/mr-context", h.MRContext)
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

	// Own rules: saved, secrets kept out of the agent's context later.
	if code, d := do("PUT", "/qa/my-rules", `{"body":"Look at SQL indexes. key AKIAABCDEFGHIJKLMNOP"}`); code != 200 || !strings.Contains(d["body"].(string), "SQL indexes") {
		t.Fatalf("put rules: %d %v", code, d)
	}
	for _, bad := range []string{`["Bash"]`, `["mcp__patchman-local__delete_note"]`, `["Write"]`, `["a","b","c","d","e","f","g"]`} {
		if code, _ := do("PUT", "/qa/my-rules", `{"extraTools":`+bad+`}`); code != 400 {
			t.Fatalf("extra tools %s accepted: %d", bad, code)
		}
	}
	if code, d := do("PUT", "/qa/my-rules", `{"extraTools":["mcp__patchman-local__recall","mcp__context7__get-docs","Skill"]}`); code != 200 || len(d["extraTools"].([]any)) != 3 {
		t.Fatalf("good extra tools: %d %v", code, d)
	}
	if _, d := do("GET", "/qa/my-rules", ""); d["skill"].(map[string]any)["text"] != qaskill.Default() || !strings.Contains(d["body"].(string), "SQL") {
		t.Fatalf("get rules: %v", d)
	}

	// The round context carries every layer; the claim records them.
	_, d := do("GET", "/qa/round-context?linkId=l1&iid=1&claim=1&note=Check+the+login+rate+limit", "")
	if sk := d["skill"].(map[string]any); sk["text"] == "" || int(sk["version"].(float64)) != qaskill.Version {
		t.Fatalf("skill: %v", sk)
	}
	pr := d["personalRules"].(string)
	if d["teamGuide"] != "Money is decimal." || !strings.Contains(pr, "SQL indexes") || strings.Contains(pr, "AKIA") || strings.Contains(pr, "BOB-ONLY") {
		t.Fatalf("layers: team=%v personal=%q", d["teamGuide"], pr)
	}
	if d["runNote"] != "Check the login rate limit" || d["safety"] == "" {
		t.Fatalf("note/safety: %v / %v", d["runNote"], d["safety"])
	}
	cl := d["claim"].(map[string]any)
	if cl["claimed"] != true {
		t.Fatalf("claim: %v", cl)
	}
	var row models.MRReview
	db.First(&row, "id = ?", cl["roundId"])
	rec := rulesOf(row.RulesJSON)
	if rec == nil || !rec.ByAuthor || len(rec.Layers) != 4 {
		t.Fatalf("recorded: %s", row.RulesJSON)
	}
	if rec.Layers[3].Source != "note" || rec.Layers[3].Text != "Check the login rate limit" || rec.Layers[2].Source != "personal" || strings.Contains(rec.Layers[2].Text, "AKIA") {
		t.Fatalf("recorded layers: %+v", rec.Layers)
	}

	// The same claimant reads again without a note (re-claim): the note it
	// already got stays on the record; a later note-only read adds to it.
	do("GET", "/qa/round-context?linkId=l1&iid=1&claim=1", "")
	db.First(&row, "id = ?", cl["roundId"])
	if rec := rulesOf(row.RulesJSON); rec == nil || !rec.ByAuthor || len(rec.Layers) != 4 {
		t.Fatalf("re-claim erased the record: %s", row.RulesJSON)
	}
	do("GET", "/qa/mr-context?linkId=l1&iid=1&note=Also+check+logout", "")
	db.First(&row, "id = ?", cl["roundId"])
	if rec := rulesOf(row.RulesJSON); rec == nil || !strings.Contains(row.RulesJSON, "Also check logout") || strings.Contains(row.RulesJSON, "login rate limit") {
		t.Fatalf("non-claim read by the claimant not recorded (newest note wins): %s", row.RulesJSON)
	}
	if strings.Contains(row.RulesJSON, `"by":""`) || !strings.Contains(row.RulesJSON, `"by":"alice"`) {
		t.Fatalf("claimant not stored: %s", row.RulesJSON)
	}

	// The MR page shows them on the round.
	resetQACaches()
	_, tl := do("GET", "/qa/mr-timeline?linkId=l1&iid=1", "")
	found := false
	for _, x := range tl["rounds"].([]any) {
		if ck, _ := x.(map[string]any)["check"].(map[string]any); ck != nil {
			if rl, _ := ck["rules"].(map[string]any); rl != nil && rl["byAuthor"] == true {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("timeline rules missing: %v", tl["rounds"])
	}
}

func TestValidExtraTool(t *testing.T) {
	for name, want := range map[string]bool{
		"Skill": true, "Read": true, "WebFetch": false, "WebSearch": false, "Bash": false, "Edit": false, "Bash(git:*)": false,
		"mcp__patchman-local__recall": true, "mcp__patchman__git_merge_requests": true,
		"mcp__patchman-local__git_create_merge_request_note": false, "mcp__patchman__no_such_tool": false,
		"mcp__context7__get-library-docs": true, "mcp__x__": false, "mcp__a b__c": false,
	} {
		if got := validExtraTool(name); got != want {
			t.Errorf("%s: %v want %v", name, got, want)
		}
	}
}
