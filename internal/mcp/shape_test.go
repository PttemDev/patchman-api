package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"patchman-be/internal/middleware"
)

// dbFixture is a DB reply of n rows whose last column is a 2 KB text.
func dbFixture(n int, truncated bool) string {
	rows := make([]any, n)
	for i := range rows {
		rows[i] = []any{i, fmt.Sprintf("user-%d", i), strings.Repeat("x", 2000)}
	}
	b, _ := json.Marshal(map[string]any{"data": map[string]any{
		"columns":       []any{map[string]any{"name": "id"}, map[string]any{"name": "name"}, map[string]any{"name": "payload"}},
		"rows":          rows,
		"rowsTruncated": truncated,
	}})
	return string(b)
}

// esFixture is an ES _search reply: n hits, every 10th a distinct error, the
// rest the same NullPointerException with a different request id and a long
// stack trace.
func esFixture(n int) string {
	hits := make([]any, n)
	for i := range hits {
		msg := fmt.Sprintf("NullPointerException at Foo.bar request=%06d id=%08x-1111-2222-3333-444455556666", i, i)
		if i%10 == 0 {
			msg = fmt.Sprintf("timeout calling service-%c", 'a'+rune(i/10))
		}
		hits[i] = map[string]any{
			"_index": "logs", "_id": fmt.Sprint(i), "sort": []any{1700000000000 - i, i},
			"_source": map[string]any{"message": msg, "level": "error", "service": "api", "stack": strings.Repeat("at x.y.z(Foo.java:1)\n", 100)},
		}
	}
	// es_request's real reply: {"data": {"status", "tookMs", "body": <ES reply>}}.
	b, _ := json.Marshal(map[string]any{"data": map[string]any{
		"status": 200, "tookMs": 12,
		"body": map[string]any{"hits": map[string]any{"total": map[string]any{"value": 5000}, "hits": hits}},
	}})
	return string(b)
}

func decodeShaped(t *testing.T, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("reply is not JSON: %v\n%.300s", err, s)
	}
	return v
}

func TestShapeDBCompactCutsAndSays(t *testing.T) {
	in := dbFixture(50, true)
	out := shapeReply(in, "compact", dbShape)
	if len(out) > compactBudget {
		t.Fatalf("compact reply %d bytes > budget %d", len(out), compactBudget)
	}
	v := decodeShaped(t, out)
	note, _ := v["truncated"].(string)
	for _, want := range []string{"cut at 300", "row limit reached", "higher limit", "detail=full"} {
		if !strings.Contains(note, want) {
			t.Errorf("truncated note %q lacks %q", note, want)
		}
	}
	rows := v["data"].(map[string]any)["rows"].([]any)
	cell := rows[0].([]any)[2].(string)
	if !strings.HasSuffix(cell, "…(+1700 chars)") {
		t.Errorf("cell not cut with its length: %.40s…%s", cell, cell[len(cell)-20:])
	}
}

func TestShapeFullKeepsValuesAndPagesWithNote(t *testing.T) {
	// 30 rows × 2 KB fit the 80 KB cap: everything uncut, no note.
	v := decodeShaped(t, shapeReply(dbFixture(30, false), "full", dbShape))
	if _, has := v["truncated"]; has {
		t.Errorf("full reply that fits must carry no note: %v", v["truncated"])
	}
	rows := v["data"].(map[string]any)["rows"].([]any)
	if len(rows) != 30 || len(rows[29].([]any)[2].(string)) != 2000 {
		t.Errorf("full reply lost rows or cut values")
	}
	// 500 rows × 2 KB do not fit: the reply says how many are shown and how
	// to get the rest — never a silent cut.
	out := shapeReply(dbFixture(500, false), "full", dbShape)
	if len(out) > maxReplyBytes {
		t.Fatalf("full reply %d bytes > hard cap", len(out))
	}
	v = decodeShaped(t, out)
	note, _ := v["truncated"].(string)
	if !strings.Contains(note, "of 500 items") || !strings.Contains(note, "offset") {
		t.Errorf("full overflow note = %q", note)
	}
}

func TestShapeESGroupsRepeatsAndGivesSearchAfter(t *testing.T) {
	in := esFixture(200)
	out := shapeReply(in, "compact", esSearchShape)
	if len(out) > compactBudget {
		t.Fatalf("compact ES reply %d bytes > %d", len(out), compactBudget)
	}
	t.Logf("ES fixture: %d → %d bytes", len(in), len(out))
	v := decodeShaped(t, out)
	hits := v["data"].(map[string]any)["body"].(map[string]any)["hits"].(map[string]any)["hits"].([]any)
	// 20 distinct timeouts + 1 grouped NPE.
	if len(hits) != 21 {
		t.Errorf("want 21 hits after grouping, got %d", len(hits))
	}
	var npe map[string]any
	for _, h := range hits {
		if r, ok := h.(map[string]any)["repeat"]; ok {
			npe = h.(map[string]any)
			if fmt.Sprint(r) != "180" {
				t.Errorf("repeat = %v, want 180", r)
			}
		}
	}
	if npe == nil {
		t.Fatal("no grouped hit")
	}
	note, _ := v["truncated"].(string)
	for _, want := range []string{"179 repeated messages grouped", "5000 hits match", "detail=full"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
	}
	// Count/aggregation-first (size 0, total > 0): aggregations are never
	// cut and no "more hits" note nudges the agent to fetch documents.
	agg := `{"data":{"status":200,"body":{"hits":{"total":{"value":900},"hits":[]},"aggregations":{"x":{"buckets":[{"key":"` + strings.Repeat("k", 400) + `"}]}}}}}`
	got := shapeReply(agg, "compact", esSearchShape)
	if strings.Contains(got, "…(+") || strings.Contains(got, "truncated") {
		t.Errorf("aggregation reply was shaped: %.300s", got)
	}
}

func TestShapeSummaryCountsOnly(t *testing.T) {
	v := decodeShaped(t, shapeReply(esFixture(50), "summary", esSearchShape))
	if _, has := v["data"].(map[string]any)["body"].(map[string]any)["hits"].(map[string]any)["hits"]; has {
		t.Error("summary must not carry the hits")
	}
	s := v["summary"].(map[string]any)
	if fmt.Sprint(s["items"]) != "50" {
		t.Errorf("summary items = %v", s["items"])
	}
	if n := fmt.Sprint(v["truncated"]); !strings.Contains(n, "detail=compact") || !strings.Contains(n, "5000 hits match") {
		t.Errorf("summary note = %v", v["truncated"])
	}
	// DB rows (arrays) are read through columns.
	v = decodeShaped(t, shapeReply(dbFixture(5, false), "summary", dbShape))
	if cols := fmt.Sprint(v["summary"].(map[string]any)["columns"]); cols != "[id name payload]" {
		t.Errorf("summary columns = %s", cols)
	}
}

func TestShapePassesThroughOtherReplies(t *testing.T) {
	for _, body := range []string{`not json`, `[1,2]`, `{"data":{"ok":true}}`} {
		if got := shapeReply(body, "compact", dbShape); got != body {
			t.Errorf("%q changed to %q", body, got)
		}
	}
}

func TestFingerprintKeepsStatusCodes(t *testing.T) {
	if fingerprint("upstream returned 500") == fingerprint("upstream returned 404") {
		t.Error("status codes must not be merged")
	}
	if fingerprint("order 123456 failed") != fingerprint("order 987654 failed") {
		t.Error("long ids must be merged")
	}
	// Cloud Logging: "log" is the log name, not the text — entries without
	// a message are not grouped together.
	entries := `{"data":{"entries":[{"log":"stdout","payload":{"a":1}},{"log":"stdout","payload":{"a":2}},{"log":"stdout","message":"boom 123456"},{"log":"stdout","message":"boom 654321"}]}}`
	v := decodeShaped(t, shapeReply(entries, "compact", gcpLogsShape))
	if n := len(v["data"].(map[string]any)["entries"].([]any)); n != 3 {
		t.Errorf("want 3 entries (2 without message + 1 grouped), got %d", n)
	}
}

// The tools send compact defaults to the backend, and an explicit value or
// detail=full wins.
func TestShapedToolDefaults(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api")
	api.Use(middleware.JWTAuth(testSecret, 7*24*time.Hour))
	var lastBody string
	api.Any("/*path", func(c *gin.Context) {
		b, _ := io.ReadAll(c.Request.Body)
		lastBody = string(b)
		c.JSON(200, gin.H{"data": gin.H{}})
	})
	cs := connect(t, r)
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		if _, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: args}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(lastBody), &m)
		return m
	}
	if b := call("run_db_query", map[string]any{"connectionId": "c", "query": "select 1"}); fmt.Sprint(b["limit"]) != "50" {
		t.Errorf("db default limit = %v, want 50", b["limit"])
	}
	if b := call("run_db_query", map[string]any{"connectionId": "c", "query": "select 1", "limit": 300}); fmt.Sprint(b["limit"]) != "300" {
		t.Errorf("explicit limit lost: %v", b["limit"])
	}
	if b := call("run_db_query", map[string]any{"connectionId": "c", "query": "select 1", "detail": "full"}); b["limit"] != nil {
		t.Errorf("detail=full must keep the backend default, sent limit=%v", b["limit"])
	}
	if b := call("kafka_consume", map[string]any{"id": "k", "topic": "t"}); fmt.Sprint(b["n"]) != "20" {
		t.Errorf("kafka default n = %v", b["n"])
	}
	if b := call("es_data_view_search", map[string]any{"id": "e", "dataViewId": "d"}); fmt.Sprint(b["size"]) != "20" {
		t.Errorf("data view default size = %v", b["size"])
	}
	if b := call("es_request", map[string]any{"id": "e", "path": "/logs/_search"}); b["body"] != nil {
		t.Errorf("es_request must send the body as given (ES default size), got %v", b["body"])
	}
}
