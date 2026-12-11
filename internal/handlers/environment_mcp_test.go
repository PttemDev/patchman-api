package handlers

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"patchman-be/internal/models"
)

// An AI agent edits an environment without ever reading a secret: "***"
// keeps the stored value, a secret stays secret whatever the agent sends,
// the reply masks secrets, and set/remove change one variable at a time
// (Emre's report, 2026-12-09).
func TestEnvironmentMCPEdits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.Environment{}, &models.EnvironmentShare{}, &models.EnvironmentPublicGrant{}); err != nil {
		t.Fatal(err)
	}
	const stored = `[{"key":"pwd","value":"real-secret","enabled":true,"secret":true},{"key":"host","value":"api.local","enabled":true,"secret":false}]`
	reset := func() {
		db.Exec("DELETE FROM environments")
		if err := db.Create(&models.Environment{ID: "e1", UserID: "owner", Name: "dev", Variables: stored, Visibility: "private"}).Error; err != nil {
			t.Fatal(err)
		}
	}

	h := NewEnvironmentHandler(db)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "owner"); c.Next() })
	r.GET("/environments", h.List)
	r.PUT("/environments/:id", h.Update)

	do := func(method, path string, body any, mcp bool) (int, string) {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if mcp {
			req.Header.Set(mcpClientHeader, mcpClientHeaderValue)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	vars := func() map[string]envVariable {
		var env models.Environment
		db.First(&env, "id = ?", "e1")
		out := map[string]envVariable{}
		for _, v := range decodeVars(env.Variables) {
			out[v.Key] = v
		}
		return out
	}

	t.Run("echoed *** without the secret flag stays secret", func(t *testing.T) {
		reset()
		code, body := do("PUT", "/environments/e1", map[string]any{
			"variables": `[{"key":"pwd","value":"***","enabled":true},{"key":"host","value":"api.local","enabled":true}]`,
		}, true)
		if code != 200 {
			t.Fatalf("update: %d %s", code, body)
		}
		if v := vars()["pwd"]; v.Value != "real-secret" || !v.Secret {
			t.Fatalf("pwd after update = %+v, want the stored value, still secret", v)
		}
		if strings.Contains(body, "real-secret") {
			t.Fatalf("update reply shows the secret to the agent: %s", body)
		}
		_, list := do("GET", "/environments", nil, true)
		if strings.Contains(list, "real-secret") {
			t.Fatalf("next list shows the secret to the agent: %s", list)
		}
	})

	t.Run("an agent cannot turn a secret into a plain variable", func(t *testing.T) {
		reset()
		code, body := do("PUT", "/environments/e1", map[string]any{
			"variables": `[{"key":"pwd","value":"***","enabled":true,"secret":false}]`,
		}, true)
		if code != 200 {
			t.Fatalf("update: %d %s", code, body)
		}
		if v := vars()["pwd"]; v.Value != "real-secret" || !v.Secret {
			t.Fatalf("pwd = %+v, want stored value and secret", v)
		}
	})

	t.Run("a plain *** is literal", func(t *testing.T) {
		reset()
		do("PUT", "/environments/e1", map[string]any{
			"variables": `[{"key":"pwd","value":"***","enabled":true,"secret":true},{"key":"host","value":"***","enabled":true}]`,
		}, true)
		if v := vars()["host"]; v.Value != "***" {
			t.Fatalf("host = %+v, want the literal *** (it was never masked)", v)
		}
	})

	t.Run("a person in the app can still un-secret a variable", func(t *testing.T) {
		reset()
		code, _ := do("PUT", "/environments/e1", map[string]any{
			"variables": `[{"key":"pwd","value":"new","enabled":true,"secret":false}]`,
		}, false)
		if v := vars()["pwd"]; code != 200 || v.Value != "new" || v.Secret {
			t.Fatalf("app update: %d pwd = %+v", code, v)
		}
	})

	t.Run("set and remove change one variable at a time", func(t *testing.T) {
		reset()
		code, body := do("PUT", "/environments/e1", map[string]any{
			"set": []map[string]any{
				{"key": "host", "value": "api.test"},
				{"key": "token", "value": "abc", "secret": true},
				{"key": "pwd", "enabled": false},
			},
		}, true)
		if code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		v := vars()
		if v["host"].Value != "api.test" || v["host"].Secret || !v["host"].Enabled {
			t.Fatalf("host = %+v", v["host"])
		}
		if v["token"].Value != "abc" || !v["token"].Secret || !v["token"].Enabled {
			t.Fatalf("token = %+v, want a new enabled secret", v["token"])
		}
		if v["pwd"].Value != "real-secret" || !v["pwd"].Secret || v["pwd"].Enabled {
			t.Fatalf("pwd = %+v, want value kept, still secret, disabled", v["pwd"])
		}
		if strings.Contains(body, "real-secret") || strings.Contains(body, `"abc"`) {
			t.Fatalf("set reply shows a secret: %s", body)
		}

		code, body = do("PUT", "/environments/e1", map[string]any{
			"set":    []map[string]any{{"key": "pwd", "value": "***"}},
			"remove": []string{"host", "missing"},
		}, true)
		if code != 200 {
			t.Fatalf("remove: %d %s", code, body)
		}
		v = vars()
		if _, ok := v["host"]; ok {
			t.Fatalf("host was not removed: %+v", v)
		}
		if v["pwd"].Value != "real-secret" || len(v) != 2 {
			t.Fatalf("after remove: %+v", v)
		}
	})

	t.Run("bad edits are refused", func(t *testing.T) {
		reset()
		for name, body := range map[string]map[string]any{
			"both":      {"variables": "[]", "set": []map[string]any{{"key": "a", "value": "b"}}},
			"empty key": {"set": []map[string]any{{"key": "  ", "value": "b"}}},
			"empty rm":  {"remove": []string{""}},
			"not json":  {"variables": `[{"key":"pwd"`},
			"not list":  {"variables": `{"pwd":"x"}`},
		} {
			if code, resp := do("PUT", "/environments/e1", body, true); code != 400 {
				t.Errorf("%s: %d %s, want 400", name, code, resp)
			}
		}
		if v := vars(); len(v) != 2 || v["pwd"].Value != "real-secret" {
			t.Fatalf("a refused edit changed the environment: %+v", v)
		}
	})

	t.Run("the owner's show-secrets setting unmasks the reply", func(t *testing.T) {
		reset()
		db.Model(&models.Environment{}).Where("id = ?", "e1").Update("mcp_show_secrets", true)
		_, body := do("PUT", "/environments/e1", map[string]any{"set": []map[string]any{{"key": "host", "value": "x"}}}, true)
		if !strings.Contains(body, "real-secret") {
			t.Fatalf("with show-secrets on, the agent should see the value: %s", body)
		}
	})

	t.Run("the app's save path is unchanged", func(t *testing.T) {
		reset()
		// A number a script set, and a list the app sends whatever its shape.
		code, body := do("PUT", "/environments/e1", map[string]any{
			"variables": `[{"key":"pwd","value":"real-secret","enabled":true,"secret":true},{"key":"port","value":8080,"enabled":true}]`,
		}, false)
		if code != 200 {
			t.Fatalf("app save: %d %s", code, body)
		}
		if v := vars(); v["port"].Value != "8080" {
			t.Fatalf("numeric value: %+v", v["port"])
		}
		// An agent's list still masks the secret next to a numeric value.
		_, list := do("GET", "/environments", nil, true)
		if strings.Contains(list, "real-secret") {
			t.Fatalf("a numeric value made masking fail open: %s", list)
		}
	})
}

// A list masking can't read is not shown at all.
func TestMaskSecretValuesFailsClosed(t *testing.T) {
	for _, in := range []string{`[{"key":"pwd","value":"x","secret":"yes"}]`, `not json`, `{"pwd":"x"}`} {
		if got := maskSecretValues(in); got != "[]" {
			t.Errorf("mask(%s) = %s, want []", in, got)
		}
	}
	if got := maskSecretValues(""); got != "" {
		t.Errorf("empty list: %q", got)
	}
}
