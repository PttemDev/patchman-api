package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"patchman-be/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func cookieTestRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.CookieJar{}); err != nil {
		t.Fatal(err)
	}
	h := NewCookieHandler(db)
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "u1"); c.Next() })
	r.GET("/cookies", h.List)
	r.POST("/cookies", h.Set)
	return r, db
}

func postCookie(t *testing.T, r *gin.Engine, body map[string]any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/cookies", bytes.NewReader(b)))
	return w.Code
}

// The expiry used to be dropped on save, so cookies never expired and kept
// going out with every request.
func TestCookieExpiryStoredAndEnforced(t *testing.T) {
	r, db := cookieTestRouter(t)
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if code := postCookie(t, r, map[string]any{"domain": "a.test", "name": "sid", "value": "1", "expiresAt": future}); code != http.StatusCreated {
		t.Fatalf("create: %d", code)
	}
	var got models.CookieJar
	db.First(&got, "name = ?", "sid")
	if got.ExpiresAt == nil {
		t.Fatal("expiresAt not stored")
	}

	// Updating as a session cookie clears the expiry.
	if code := postCookie(t, r, map[string]any{"domain": "a.test", "name": "sid", "value": "2"}); code != http.StatusOK {
		t.Fatalf("update: %d", code)
	}
	var upd models.CookieJar
	db.First(&upd, "name = ?", "sid")
	if upd.ExpiresAt != nil || upd.Value != "2" {
		t.Fatalf("update: expiresAt=%v value=%q", upd.ExpiresAt, upd.Value)
	}

	// A past expiry (Max-Age=0) deletes the stored cookie.
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if code := postCookie(t, r, map[string]any{"domain": "a.test", "name": "sid", "value": "", "expiresAt": past}); code != http.StatusOK {
		t.Fatalf("delete via past expiry: %d", code)
	}
	var n int64
	db.Model(&models.CookieJar{}).Where("name = ?", "sid").Count(&n)
	if n != 0 {
		t.Fatalf("expired cookie kept: %d rows", n)
	}

	// Rows that expired while stored are pruned on list.
	old := time.Now().Add(-time.Hour).UTC()
	db.Create(&models.CookieJar{ID: "x1", UserID: "u1", Domain: "a.test", Name: "old", Path: "/", ExpiresAt: &old})
	db.Create(&models.CookieJar{ID: "x2", UserID: "u1", Domain: "a.test", Name: "keep", Path: "/"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/cookies", nil))
	var resp struct{ Data []models.CookieJar }
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if len(resp.Data) != 1 || resp.Data[0].Name != "keep" {
		t.Fatalf("list: %+v", resp.Data)
	}

	if code := postCookie(t, r, map[string]any{"domain": "a.test", "name": "bad", "expiresAt": "tomorrow"}); code != http.StatusBadRequest {
		t.Fatalf("bad expiry: %d", code)
	}
}
