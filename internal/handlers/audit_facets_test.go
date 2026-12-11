package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"patchman-be/internal/models"
)

func TestListAuditFacets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:facets_%d?mode=memory&cache=shared", time.Now().UnixNano())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, r := range []models.AuditLog{
		{UserID: "u1", Action: "executed", Resource: "db_query"},
		{UserID: "u1", Action: "created", Resource: "collection"},
		{UserID: "u1", Action: "executed", Resource: "db_query"},
		{UserID: "u2", Action: "deleted", Resource: "note"},
	} {
		r.ID = fmt.Sprintf("a%d", i)
		r.CreatedAt = now
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}
	h := NewAuditHandler(db)
	get := func(user string) (actions, resources []string, raw string) {
		r := gin.New()
		r.GET("/f", func(c *gin.Context) { c.Set("userID", user); h.ListAuditFacets(c) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/f", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var out struct {
			Data struct {
				Actions   []string `json:"actions"`
				Resources []string `json:"resources"`
			} `json:"data"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data.Actions, out.Data.Resources, w.Body.String()
	}

	a, r, _ := get("u1")
	if fmt.Sprint(a) != "[created executed]" || fmt.Sprint(r) != "[collection db_query]" {
		t.Errorf("u1 facets = %v %v (distinct, sorted, own rows only)", a, r)
	}
	_, _, raw := get("nobody")
	if raw != `{"data":{"actions":[],"resources":[]}}` {
		t.Errorf("empty facets must be [] not null: %s", raw)
	}
}
