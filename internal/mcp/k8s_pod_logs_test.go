package mcp

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"patchman-be/internal/middleware"

	"github.com/gin-gonic/gin"
)

// sseBody is what K8sOpsHandler.Logs writes for a finished (follow=false) read.
const sseBody = "event: connected\ndata: {\"pod\":\"api-1\",\"namespace\":\"prod\"}\n\n" +
	": keepalive\n\n" +
	"data: 2026-12-16T10:00:00Z GET /health 200\n\n" +
	"data: 2026-12-16T10:00:01Z first\ndata: second\n\n" +
	"data: \n\n" +
	"data: 2026-12-16T10:00:02Z ERROR db timeout\n\n" +
	"event: done\ndata: {\"message\":\"Stream ended\"}\n\n"

func TestParseLogSSE(t *testing.T) {
	lines, err := parseLogSSE(sseBody)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"2026-12-16T10:00:00Z GET /health 200",
		"2026-12-16T10:00:01Z first\nsecond",
		"",
		"2026-12-16T10:00:02Z ERROR db timeout",
	}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", lines, want)
	}

	_, err = parseLogSSE("event: connected\ndata: {}\n\ndata: x\n\nevent: error\ndata: {\"message\":\"pods \\\"api-1\\\" not found\"}\n\n")
	if err == nil || err.Error() != `pods "api-1" not found` {
		t.Fatalf("error frame: %v", err)
	}
}

func TestPodLogsTail(t *testing.T) {
	for in, want := range map[int]int{0: 200, -3: 200, 50: 50, 5000: 2000} {
		if got := podLogsTail(in); got != want {
			t.Errorf("podLogsTail(%d) = %d, want %d", in, got, want)
		}
	}
}

func podLogsData(t *testing.T, body string) (out struct {
	Lines     []string `json:"lines"`
	Returned  int      `json:"returned"`
	Truncated string   `json:"truncated"`
}) {
	t.Helper()
	var w struct{ Data json.RawMessage }
	if err := json.Unmarshal([]byte(body), &w); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(w.Data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPodLogsReply(t *testing.T) {
	lines := []string{"2026-12-16T10:00:00Z ok", "2026-12-16T10:00:01Z ERROR boom", "2026-12-16T10:00:02Z ok"}

	// grep filters, case-insensitive; under the tail nothing is truncated.
	got := podLogsData(t, podLogsReply(k8sPodLogsIn{Pod: "p", Grep: "error"}, append([]string{}, lines...), 200))
	if got.Returned != 1 || got.Lines[0] != lines[1] || got.Truncated != "" {
		t.Errorf("grep: %+v", got)
	}

	// No match is an empty list, not null.
	body := podLogsReply(k8sPodLogsIn{Pod: "p", Grep: "nope"}, append([]string{}, lines...), 200)
	if !strings.Contains(body, `"lines":[]`) {
		t.Errorf("empty result: %s", body)
	}

	// Hitting the tail says older lines exist and how to get them.
	got = podLogsData(t, podLogsReply(k8sPodLogsIn{Pod: "p"}, append([]string{}, lines...), 3))
	for _, s := range []string{"older lines may exist before 2026-12-16T10:00:00Z", "tailLines", "sinceTime"} {
		if !strings.Contains(got.Truncated, s) {
			t.Errorf("tail hint %q lacks %q", got.Truncated, s)
		}
	}

	// Long lines are cut; too many bytes drop the OLDEST lines.
	big := make([]string, 2000)
	for i := range big {
		big[i] = fmt.Sprintf("2026-12-16T10:00:00Z %04d %s", i, strings.Repeat("x", 3000))
	}
	got = podLogsData(t, podLogsReply(k8sPodLogsIn{Pod: "p"}, big, 2000))
	if got.Returned == 0 || got.Returned == 2000 || !strings.Contains(got.Lines[got.Returned-1], " 1999 ") {
		t.Fatalf("budget: returned %d, last %.30q", got.Returned, got.Lines[len(got.Lines)-1])
	}
	if !strings.Contains(got.Lines[0], "…(+") || !strings.Contains(got.Truncated, "oldest lines dropped") || !strings.Contains(got.Truncated, "chars were cut") {
		t.Errorf("budget notes: %q", got.Truncated)
	}
}

// logsEngine answers /logs with body and records the query the tool sent.
func logsEngine(body string, query *url.Values) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api")
	api.Use(middleware.JWTAuth(testSecret, 7*24*time.Hour))
	api.GET("/k8s/:id/logs", func(c *gin.Context) {
		*query = c.Request.URL.Query()
		c.Data(200, "text/event-stream", []byte(body))
	})
	return r
}

func TestK8sPodLogsTool(t *testing.T) {
	var q url.Values
	cs := connect(t, logsEngine(sseBody, &q))
	res := call(t, cs, "k8s_pod_logs", map[string]any{"id": "k1", "namespace": "prod", "pod": "api-1", "tailLines": 5000})
	if res.IsError {
		t.Fatalf("tool error: %s", text(t, res))
	}
	if q.Get("tailLines") != "2000" || q.Get("timestamps") != "true" || q.Has("follow") || q.Get("pod") != "api-1" || q.Get("namespace") != "prod" {
		t.Errorf("query = %v", q)
	}
	if got := podLogsData(t, text(t, res)); got.Returned != 4 {
		t.Errorf("reply: %+v", got)
	}

	call(t, cs, "k8s_pod_logs", map[string]any{"id": "k1", "namespace": "prod", "pod": "api-1"})
	if q.Get("tailLines") != "200" {
		t.Errorf("default tail = %q", q.Get("tailLines"))
	}

	// An error event is a tool error; its hint follows the cause: a wrong
	// argument says fix the arguments, an unreachable cluster says so.
	for msg, hint := range map[string]string{
		`pods \"api-9\" not found`:                            "Fix the arguments",
		"dial tcp 10.0.0.1:6443: connect: connection refused": "could not reach",
	} {
		cs = connect(t, logsEngine("event: connected\ndata: {}\n\nevent: error\ndata: {\"message\":\""+msg+"\"}\n\n", &q))
		res = call(t, cs, "k8s_pod_logs", map[string]any{"id": "k1", "namespace": "prod", "pod": "api-1"})
		if body := text(t, res); !res.IsError || !strings.Contains(body, msg) || !strings.Contains(body, hint) {
			t.Errorf("error event %q: isError=%v %s", msg, res.IsError, body)
		}
	}
}

// Escape-heavy lines (JSON logs, HTML) grow when marshalled; the reply must
// still fit maxReplyBytes and keep the newest lines.
func TestK8sPodLogsToolEscapedBudget(t *testing.T) {
	var b strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&b, "data: 2026-12-16T10:00:00Z %04d %s\n\n", i, strings.Repeat(`{"<a>":"&"}`, 150))
	}
	var q url.Values
	cs := connect(t, logsEngine(b.String(), &q))
	res := call(t, cs, "k8s_pod_logs", map[string]any{"id": "k1", "namespace": "prod", "pod": "api-1", "tailLines": 2000})
	body := text(t, res)
	if res.IsError || len(body) > maxReplyBytes {
		t.Fatalf("reply: error=%v %d bytes (cap %d)", res.IsError, len(body), maxReplyBytes)
	}
	got := podLogsData(t, body)
	if got.Returned != len(got.Lines) || !strings.Contains(got.Lines[len(got.Lines)-1], " 1999 ") || !strings.Contains(got.Truncated, "oldest lines dropped") {
		t.Errorf("returned %d of %d lines, truncated %q", got.Returned, len(got.Lines), got.Truncated)
	}
}
