package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"patchman-be/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func runTestSetup(t *testing.T) (*gorm.DB, *gin.Engine, *httptest.Server) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Collection{}, &models.SavedRequest{}, &models.Environment{}, &models.History{},
		&models.Workspace{}, &models.Team{}, &models.TeamMember{}, &models.CollectionPublicGrant{}, &models.EnvironmentPublicGrant{},
		&models.CollectionShare{}, &models.EnvironmentShare{}); err != nil {
		t.Fatal(err)
	}
	// The upstream echoes what it got: method, path, query, headers, body.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Echo-Auth", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"method": r.Method, "path": r.URL.Path, "query": r.URL.RawQuery,
			"auth": r.Header.Get("Authorization"), "ctype": r.Header.Get("Content-Type"), "body": string(b),
		})
	}))
	t.Cleanup(up.Close)
	h := NewRequestHandler(db)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-Test-User")); c.Next() })
	r.POST("/api/requests/:id/run", h.Run)
	return db, r, up
}

type runResp struct {
	Code  int
	Error string
	Data  struct {
		StatusCode int               `json:"statusCode"`
		Body       string            `json:"body"`
		Headers    map[string]string `json:"headers"`
		Notes      []string          `json:"notes"`
	}
}

func doRun(t *testing.T, r *gin.Engine, user, id string, agent bool, in map[string]any) runResp {
	t.Helper()
	b, _ := json.Marshal(in)
	req := httptest.NewRequest(http.MethodPost, "/api/requests/"+id+"/run", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user)
	if agent {
		req.Header.Set(mcpClientHeader, mcpClientHeaderValue)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out runResp
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	out.Code = w.Code
	return out
}

func TestRunSavedRequest(t *testing.T) {
	db, r, up := runTestSetup(t)
	db.Create(&models.Collection{ID: "col1", UserID: "u1", Name: "C"})
	db.Create(&models.SavedRequest{
		ID: "req1", CollectionID: "col1", Name: "Create", Method: "POST",
		URL:        up.URL + "/items/{id}?v={{ver}}",
		PathParams: `[{"key":"id","value":"{{itemId}}","enabled":true}]`,
		Params:     `[{"key":"q","value":"{{q-term}}","enabled":true},{"key":"off","value":"x","enabled":false}]`,
		Body:       `{"type":"form","content":"[{\"key\":\"name\",\"value\":\"{{q-term}}\",\"type\":\"text\",\"enabled\":true}]"}`,
		Auth:       `{"type":"bearer","token":"{{apiToken}}"}`,
		TestScript: "pm.test('x')",
	})
	db.Create(&models.Environment{ID: "env1", UserID: "u1", Name: "Test", Variables: `[
		{"key":"ver","value":"2","enabled":true},
		{"key":"itemId","value":"42","enabled":true},
		{"key":"q-term","value":"shoes","enabled":true},
		{"key":"apiToken","value":"tok-secret-123","enabled":true,"secret":true}]`})

	// A person running it gets everything resolved.
	res := doRun(t, r, "u1", "req1", false, map[string]any{"environmentId": "env1"})
	if res.Code != 200 {
		t.Fatalf("run: %d %s", res.Code, res.Error)
	}
	var echo map[string]string
	_ = json.Unmarshal([]byte(res.Data.Body), &echo)
	if echo["path"] != "/items/42" || !strings.Contains(echo["query"], "v=2") || !strings.Contains(echo["query"], "q=shoes") || strings.Contains(echo["query"], "off=") {
		t.Errorf("url: %+v", echo)
	}
	if echo["body"] != "name=shoes" || !strings.HasPrefix(echo["ctype"], "application/x-www-form-urlencoded") {
		t.Errorf("form body: %+v", echo)
	}
	// The secret reached the upstream but is masked in what comes back.
	if strings.Contains(res.Data.Body, "tok-secret-123") || res.Data.Headers["X-Echo-Auth"] != "Bearer ***" {
		t.Errorf("secret not scrubbed: %s %v", res.Data.Body, res.Data.Headers)
	}
	if len(res.Data.Notes) != 1 {
		t.Errorf("notes: %v", res.Data.Notes)
	}

	// An agent can't use a secret variable the environment doesn't share…
	res = doRun(t, r, "u1", "req1", true, map[string]any{"environmentId": "env1"})
	if res.Code != 403 || !strings.Contains(res.Error, "{{apiToken}}") || !strings.Contains(res.Error, "Show secret values to AI agents") {
		t.Errorf("agent without share: %d %s", res.Code, res.Error)
	}
	// …and can't stand in a value for it.
	res = doRun(t, r, "u1", "req1", true, map[string]any{"environmentId": "env1", "variables": map[string]string{"apiToken": "mine"}})
	if res.Code != 403 {
		t.Errorf("override of blocked secret: %d %s", res.Code, res.Error)
	}
	// With the environment sharing secrets, the agent's run works.
	db.Model(&models.Environment{}).Where("id = ?", "env1").Update("mcp_show_secrets", true)
	res = doRun(t, r, "u1", "req1", true, map[string]any{"environmentId": "env1"})
	if res.Code != 200 || strings.Contains(res.Data.Body, "tok-secret-123") {
		t.Errorf("agent with share: %d %s %s", res.Code, res.Error, res.Data.Body)
	}

	// Unresolved variables are refused, not sent.
	res = doRun(t, r, "u1", "req1", false, nil)
	if res.Code != 400 || !strings.Contains(res.Error, "{{ver}}") {
		t.Errorf("missing vars: %d %s", res.Code, res.Error)
	}
	// Someone without access to the collection sees nothing.
	if res = doRun(t, r, "u2", "req1", false, map[string]any{"environmentId": "env1"}); res.Code != 404 {
		t.Errorf("no access: %d", res.Code)
	}
}

func TestRunSavedRequestStoredSecretsAndAuth(t *testing.T) {
	db, r, up := runTestSetup(t)
	db.Create(&models.Collection{ID: "col1", UserID: "u1", Name: "C"})
	db.Create(&models.SavedRequest{ID: "req1", CollectionID: "col1", Name: "Get", Method: "GET", URL: up.URL + "/me",
		Auth: `{"type":"basic","username":"alice","password":"hunter2-pw"}`})
	db.Create(&models.SavedRequest{ID: "req2", CollectionID: "col1", Name: "Sig", Method: "GET", URL: up.URL + "/x",
		Auth: `{"type":"aws","awsAccessKey":"{{k}}"}`})

	// An agent can't use a password stored in the request while the
	// collection keeps secrets from agents.
	res := doRun(t, r, "u1", "req1", true, nil)
	if res.Code != 403 || !strings.Contains(res.Error, "auth") {
		t.Errorf("stored secret: %d %s", res.Code, res.Error)
	}
	db.Model(&models.Collection{}).Where("id = ?", "col1").Update("mcp_show_secrets", true)
	res = doRun(t, r, "u1", "req1", true, nil)
	if res.Code != 200 || strings.Contains(res.Data.Body+res.Data.Headers["X-Echo-Auth"], "hunter2-pw") {
		t.Errorf("stored secret shared: %d %s", res.Code, res.Error)
	}

	// Auth the app signs itself is refused rather than sent unsigned.
	res = doRun(t, r, "u1", "req2", false, nil)
	if res.Code != 400 || !strings.Contains(res.Error, "aws") {
		t.Errorf("aws auth: %d %s", res.Code, res.Error)
	}
}

// A viewer of an environment never gets its secret variables.
func TestRunSavedRequestViewerEnvSecrets(t *testing.T) {
	db, r, up := runTestSetup(t)
	u2 := "u2"
	db.Create(&models.Collection{ID: "col1", UserID: "u2", Name: "C"})
	db.Create(&models.SavedRequest{ID: "req1", CollectionID: "col1", Name: "Get", Method: "GET", URL: up.URL + "/x",
		Headers: `[{"key":"X-Key","value":"{{k}}","enabled":true}]`})
	db.Create(&models.Environment{ID: "env1", UserID: "u1", Name: "Shared", MCPShowSecrets: true,
		Variables: `[{"key":"k","value":"owner-only-secret","enabled":true,"secret":true}]`})
	db.Create(&models.EnvironmentShare{ID: "s1", EnvironmentID: "env1", ShareToken: "t", UserID: &u2, Role: models.EnvRoleViewer})

	res := doRun(t, r, "u2", "req1", false, map[string]any{"environmentId": "env1"})
	if res.Code != 403 || !strings.Contains(res.Error, "view") {
		t.Errorf("viewer: %d %s", res.Code, res.Error)
	}
}

// "Authorization: Bearer {{token}}" keeps the secret in the variable, so it
// isn't a secret stored in the request.
func TestRunSavedRequestBearerVarHeader(t *testing.T) {
	db, r, up := runTestSetup(t)
	db.Create(&models.Collection{ID: "col1", UserID: "u1", Name: "C"})
	db.Create(&models.SavedRequest{ID: "req1", CollectionID: "col1", Name: "Me", Method: "GET", URL: up.URL + "/me",
		Headers: `[{"key":"Authorization","value":"Bearer {{token}}","enabled":true}]`})
	db.Create(&models.Environment{ID: "env1", UserID: "u1", Name: "E", MCPShowSecrets: true,
		Variables: `[{"key":"token","value":"tok-abcdef","enabled":true,"secret":true}]`})
	res := doRun(t, r, "u1", "req1", true, map[string]any{"environmentId": "env1"})
	if res.Code != 200 || res.Data.Headers["X-Echo-Auth"] != "Bearer ***" {
		t.Errorf("bearer var header: %d %s %v", res.Code, res.Error, res.Data.Headers)
	}
}
