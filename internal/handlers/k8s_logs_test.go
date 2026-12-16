package handlers

import (
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"patchman-be/internal/database"
	"patchman-be/internal/k8sclient"
	"patchman-be/internal/models"
	"patchman-be/internal/services"

	"github.com/gin-gonic/gin"
)

func TestK8sLogQuery_Defaults(t *testing.T) {
	o, err := logOptionsFromQuery(url.Values{"pod": {"api-1"}, "namespace": {"prod"}, "follow": {"1"}, "timestamps": {"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if o.Pod != "api-1" || o.Namespace != "prod" || !o.Follow || !o.Timestamps || o.Previous {
		t.Fatalf("unexpected %+v", o)
	}
	if o.TailLines != 500 || o.LimitBytes != 0 || o.SinceTime != nil {
		t.Fatalf("defaults: tail=%d limit=%d since=%v", o.TailLines, o.LimitBytes, o.SinceTime)
	}
}

func TestK8sLogQuery_TailAllIsCapped(t *testing.T) {
	o, err := logOptionsFromQuery(url.Values{"pod": {"p"}, "tailLines": {"all"}})
	if err != nil {
		t.Fatal(err)
	}
	if o.TailLines != 0 || o.LimitBytes != fullLogLimitBytes {
		t.Fatalf("tail=all → tail=%d limit=%d", o.TailLines, o.LimitBytes)
	}
}

// sinceTime (the FE's resume cursor after a dropped follow stream) keeps its
// nanoseconds here; StreamLogs truncates it to the API's whole seconds.
func TestK8sLogQuery_SinceTime(t *testing.T) {
	o, err := logOptionsFromQuery(url.Values{"pod": {"p"}, "tailLines": {"5000"}, "sinceTime": {"2026-11-11T10:00:01.123456789Z"}})
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 11, 11, 10, 0, 1, 123456789, time.UTC)
	if o.SinceTime == nil || !o.SinceTime.Equal(want) || o.TailLines != 5000 {
		t.Fatalf("since=%v tail=%d", o.SinceTime, o.TailLines)
	}
	if _, err := logOptionsFromQuery(url.Values{"pod": {"p"}, "sinceTime": {"yesterday"}}); err == nil {
		t.Fatal("bad sinceTime accepted")
	}
}

func TestK8sLogQuery_PodRequired(t *testing.T) {
	if _, err := logOptionsFromQuery(url.Values{"pod": {"  "}}); err == nil {
		t.Fatal("empty pod accepted")
	}
}

// The logs endpoint is gated like its neighbours: another user's connection is
// a 404, and an allowedNamespaces violation ends the stream with an error event
// before any cluster call.
func TestK8sLogs_AccessAndNamespace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := database.Init("sqlite", filepath.Join(t.TempDir(), "k8s.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	cipher, _ := services.NewTokenCipher("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	reg := k8sclient.NewRegistry(cipher, false)
	h := NewK8sOpsHandler(db, reg, NewK8sConnectionHandler(db, cipher, reg), false, nil)
	if err := db.Create(&models.K8sConnection{
		ID: "k1", UserID: "alice", Name: "c", AuthMode: "kubeconfig",
		OptionsJSON: `{"allowedNamespaces":["prod"]}`,
	}).Error; err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", c.GetHeader("X-User")); c.Next() })
	r.GET("/k8s/:id/logs", h.Logs)
	call := func(user, path string) (int, string) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if code, _ := call("bob", "/k8s/k1/logs?namespace=prod&pod=api-1"); code != 404 {
		t.Errorf("other user: %d, want 404", code)
	}
	if code, body := call("alice", "/k8s/k1/logs?namespace=kube-system&pod=api-1"); code != 200 ||
		!strings.Contains(body, "event: connected") || !strings.Contains(body, "event: error") || !strings.Contains(body, "not permitted") {
		t.Errorf("forbidden namespace: %d %s, want an error event", code, body)
	}
}
