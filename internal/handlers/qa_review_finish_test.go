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
	"patchman-be/internal/services"

	"github.com/gin-gonic/gin"
)

// reviewHarness is TestQAReviewFlow's setup (fake GitLab MR !1 at h1, alice
// reviewer) with the Finish route.
func reviewHarness(t *testing.T) (func(user, method, path, body string, hdr ...string) (int, map[string]any), func() []map[string]any) {
	gin.SetMode(gin.TestMode)
	resetQACaches()
	gl, posts := fakeReviewGitLab(t)
	t.Cleanup(gl.Close)
	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "rev.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alice", "bob", "carol"} {
		db.Create(&models.User{ID: id, Email: id + "@example.com", Name: id})
	}
	teamID := "team-1"
	db.Create(&models.Team{ID: teamID, Name: "QA", CreatedBy: "alice"})
	db.Create(&models.TeamMember{TeamID: teamID, UserID: "alice", Role: "admin"})
	db.Create(&models.TeamMember{TeamID: teamID, UserID: "bob", Role: "member"})
	db.Create(&models.TeamMember{TeamID: teamID, UserID: "carol", Role: "member"})
	db.Create(&models.Workspace{ID: "ws-1", Name: "Team", OwnerID: "alice", TeamID: &teamID, Type: "team"})
	cipher, _ := services.NewTokenCipher(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32)))
	enc, _ := cipher.Encrypt("tok")
	encBob, _ := cipher.Encrypt("tok-bob")
	db.Create(&models.GitConnection{ID: "gl1", UserID: "alice", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: enc})
	db.Create(&models.GitConnection{ID: "glb", UserID: "bob", Name: "gl", Provider: "gitlab", BaseURL: gl.URL, AuthKind: "pat", CredentialEnc: encBob})
	ws := "ws-1"
	db.Create(&models.QAProjectLink{ID: "l1", UserID: "alice", WorkspaceID: &ws, GitConnectionID: "gl1", GitProject: "7"})
	db.Create(&models.QALinkConnectionMap{ID: "m1", LinkID: "l1", UserID: "bob", GitConnectionID: "glb"})

	h := NewQARadarHandler(db, NewGitRemoteHandler(db, &config.Config{}, NewGitConnectionHandler(db, cipher), nil), NewJiraConnectionHandler(db, cipher))
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-User")); c.Next() })
	r.GET("/qa/review-queue", h.ReviewQueue)
	r.POST("/qa/reviews/claim", h.Claim)
	r.GET("/qa/mr-context", h.MRContext)
	r.POST("/qa/reviews/:id/submit", h.Submit)
	r.PATCH("/qa/reviews/:id/findings/:fid", h.Decide)
	r.POST("/qa/reviews/:id/post", h.Post)
	r.POST("/qa/reviews/:id/finish", h.Finish)
	r.GET("/qa/reviews", h.ListReviews)
	r.GET("/qa/reviews/:id", h.GetReview)
	do := func(user, method, path, body string, hdr ...string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-User", user)
		req.Header.Set("Content-Type", "application/json")
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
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

	return do, posts
}

// A review with nothing to fix can be finished: approved findings block it,
// undecided ones become rejected, the review counts as done (posted + clean)
// and nothing reaches GitLab unless note=true.
func TestQAReviewFinishClean(t *testing.T) {
	for _, withNote := range []bool{false, true} {
		do, posts := reviewHarness(t)
		_, ctx := do("alice", "GET", "/qa/mr-context?linkId=l1&iid=1&claim=1", "")
		id := ctx["review"].(map[string]any)["id"].(string)
		_, sub := do("alice", "POST", "/qa/reviews/"+id+"/submit", `{"summary":"looks fine","findings":[{"severity":"minor","title":"naming","body":"rename x"}]}`)
		fid := sub["findings"].([]any)[0].(map[string]any)["id"].(string)

		do("alice", "PATCH", "/qa/reviews/"+id+"/findings/"+fid, `{"status":"approved"}`)
		if code, _ := do("alice", "POST", "/qa/reviews/"+id+"/finish", `{}`); code != http.StatusConflict {
			t.Fatalf("finish with an approved finding: %d, want 409", code)
		}
		do("alice", "PATCH", "/qa/reviews/"+id+"/findings/"+fid, `{"status":"pending"}`)
		if code, _ := do("bob", "POST", "/qa/reviews/"+id+"/finish", `{}`); code != http.StatusForbidden {
			t.Fatalf("bob finishes: %d, want 403", code)
		}
		body := `{"note":false}`
		if withNote {
			body = `{"note":true}`
		}
		code, rv := do("alice", "POST", "/qa/reviews/"+id+"/finish", body)
		if code != 200 || rv["status"] != "posted" || rv["clean"] != true {
			t.Fatalf("finish note=%t: %d %v", withNote, code, rv)
		}
		if f := rv["findings"].([]any)[0].(map[string]any); f["status"] != "rejected" {
			t.Errorf("undecided finding should be rejected, got %v", f["status"])
		}
		ps := posts()
		switch {
		case !withNote && len(ps) != 0:
			t.Errorf("finish without note posted %d comments", len(ps))
		case withNote && (len(ps) != 1 || !strings.Contains(toJSON(ps[0]), "no issues found")):
			t.Errorf("finish with note posted %v", ps)
		}
		if code, _ := do("alice", "POST", "/qa/reviews/"+id+"/finish", `{}`); code != http.StatusConflict {
			t.Errorf("finishing twice: %d, want 409", code)
		}
	}
}
