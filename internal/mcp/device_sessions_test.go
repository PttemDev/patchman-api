package mcp

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"patchman-be/internal/middleware"
	"patchman-be/internal/models"
	"patchman-be/internal/sessions"
)

// MCP tools reach the handlers in-process with a short-lived token that has
// no `sid`. On a backend that tracks device sessions, those calls must not
// open a device session each: they are not a signed-in device (the "Signed-in
// devices" list once filled with nameless 192.0.2.1 rows, one per tool call).
func TestInProcessCallsOpenNoDeviceSession(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:mcpsess_%d?mode=memory&cache=shared", time.Now().UnixNano())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.UserSession{}, &models.SessionCutoff{}); err != nil {
		t.Fatal(err)
	}
	prev := sessions.Default
	sessions.Default = sessions.New(db, 0)
	defer func() { sessions.Default = prev }()

	gin.SetMode(gin.TestMode)
	eng := gin.New()
	var refreshed []string
	eng.GET("/api/x", middleware.JWTAuth("s", time.Hour), func(c *gin.Context) {
		c.Next()
		refreshed = append(refreshed, c.Writer.Header().Get(middleware.RefreshedTokenHeader))
		c.JSON(http.StatusOK, gin.H{"data": c.GetString("userID")})
	})
	c := &caller{engine: eng, jwtSecret: "s", userID: "u1"}

	for i := 0; i < 5; i++ {
		if code, body := c.call(http.MethodGet, "/api/x", nil); code != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, code, body)
		}
	}

	var n int64
	db.Model(&models.UserSession{}).Count(&n)
	if n != 0 {
		t.Fatalf("in-process MCP calls opened %d device sessions, want 0", n)
	}
	for i, h := range refreshed {
		if h != "" {
			t.Fatalf("call %d got a refreshed token; in-process calls must not mint one", i)
		}
	}
}
