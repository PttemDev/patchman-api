package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"patchman-be/internal/models"
)

func TestResourceFromTemplate(t *testing.T) {
	cases := []struct {
		tpl     string
		params  gin.Params
		wantRes string
		wantID  string
	}{
		{"/api/kafka-connections/:id/test", gin.Params{{Key: "id", Value: "k1"}}, "kafka_connection", "k1"},
		{"/api/notes/:id/move", gin.Params{{Key: "id", Value: "n1"}}, "note", "n1"},
		{"/api/llm/chat", nil, "llm", ""},
		{"/api/policies", nil, "policy", ""},
		{"/api/settings/status", nil, "setting", ""},
		{"/api/devtools/web-audit", nil, "devtool", ""},
		{"", nil, "api", ""},
		{"/api/fs/write", nil, "fs", ""},
		{"/api/branches/:name", gin.Params{{Key: "name", Value: "main"}}, "branch", "main"},
		// A first param longer than resource_id's varchar(36) is not stored.
		{"/api/gcp/:project/x", gin.Params{{Key: "project", Value: "a-very-long-project-path/with/many/segments/x"}}, "gcp", ""},
	}
	for _, c := range cases {
		res, id := resourceFromTemplate(c.tpl, c.params, "")
		if res != c.wantRes || id != c.wantID {
			t.Errorf("%q → (%q, %q), want (%q, %q)", c.tpl, res, id, c.wantRes, c.wantID)
		}
	}
}

// One request through the real middleware: a route the routeResource table
// does not know gets a named resource (never "unknown"), the handler's
// LinkHistory pair lands on the row, and activity_feeds stays empty.
func TestAuditLogNamesResourceAndLinksHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:audit_%d?mode=memory&cache=shared", time.Now().UnixNano())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.AuditLog{}, &models.ActivityFeed{}); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "u1"); c.Next() })
	r.Use(AuditLog(db))
	r.POST("/api/kafka-connections/:id/test", func(c *gin.Context) {
		LinkHistory(c, "kafka", "h1")
		c.Status(http.StatusOK)
	})
	r.POST("/api/collections/:id", func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, p := range []string{"/api/kafka-connections/k1/test", "/api/collections/c1"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, p, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", p, w.Code)
		}
	}

	var rows []models.AuditLog
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		db.Order("resource").Find(&rows)
		if len(rows) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 audit rows, got %d", len(rows))
	}
	byRes := map[string]models.AuditLog{}
	for _, r := range rows {
		byRes[r.Resource] = r
	}
	k, ok := byRes["kafka_connection"]
	if !ok {
		t.Fatalf("no kafka_connection row: %+v", rows)
	}
	if k.Action != "tested" || k.ResourceID != "k1" || k.HistoryKind != "kafka" || k.HistoryID != "h1" {
		t.Errorf("kafka row = %+v", k)
	}
	col, ok := byRes["collection"]
	if !ok || col.ResourceID != "c1" || col.HistoryKind != "" {
		t.Errorf("collection row = %+v", col)
	}
	var feeds int64
	db.Model(&models.ActivityFeed{}).Count(&feeds)
	if feeds != 0 {
		t.Errorf("activity_feeds should no longer be written, got %d", feeds)
	}
}

// Every write route's first path segment in the server must name a resource:
// either through routeResource or through the template fallback, never
// "unknown", and never a mangled name (the fallback only trims plurals).
func TestEveryWriteRouteHasAResource(t *testing.T) {
	src, err := os.ReadFile("../../cmd/server/main.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`\.(POST|PUT|PATCH|DELETE)\("([^"]+)"`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		seg := strings.Split(strings.TrimPrefix(strings.TrimPrefix(m[2], "/api"), "/"), "/")[0]
		if seg == "" || seg[0] == ':' || seen[seg] {
			continue
		}
		seen[seg] = true
		res, _ := parseRoute("/api/" + seg)
		if res == "unknown" {
			res, _ = resourceFromTemplate("/api/"+seg, nil, "")
		}
		if res == "" || res == "unknown" || res == "api" {
			t.Errorf("write route segment %q has no resource name (got %q)", seg, res)
		}
		want := strings.ReplaceAll(seg, "-", "_")
		if !strings.HasPrefix(want, strings.TrimSuffix(res, "y")) {
			t.Logf("segment %q → %q (renamed by routeResource)", seg, res)
		}
	}
	if len(seen) < 20 {
		t.Fatalf("only %d route segments found — did main.go's routing move?", len(seen))
	}
}
