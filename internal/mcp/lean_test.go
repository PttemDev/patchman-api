package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"patchman-be/internal/mcpscope"
)

func connectLean(t *testing.T, engine *gin.Engine, scopes mcpscope.ToolScopes) (*mcpsdk.ClientSession, *mcpsdk.InitializeResult) {
	t.Helper()
	ctx := context.Background()
	srv := BuildServerWith(engine, testSecret, testUser, scopes, "", "", false, true)
	clientT, serverT := mcpsdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs, cs.InitializeResult()
}

func TestLeanListShowsOnlyCore(t *testing.T) {
	cs, _ := connectLean(t, echoEngine(), mcpscope.Parse(nil))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tl := range res.Tools {
		got[tl.Name] = true
		if !leanCore[tl.Name] {
			t.Errorf("lean list shows non-core tool %s", tl.Name)
		}
		if tl.Annotations == nil {
			t.Errorf("%s has no annotations", tl.Name)
		}
	}
	for name := range leanCore {
		if !got[name] {
			t.Errorf("core tool %s missing from lean list", name)
		}
	}
}

func TestFullModeHasNoMetaTools(t *testing.T) {
	cs := connect(t, echoEngine())
	res, _ := cs.ListTools(context.Background(), nil)
	for _, tl := range res.Tools {
		if tl.Name == findToolsName || tl.Name == callToolName {
			t.Errorf("full mode must not register %s", tl.Name)
		}
	}
}

type findOut struct {
	Tools []struct {
		Name        string         `json:"name"`
		InputSchema map[string]any `json:"inputSchema"`
	} `json:"tools"`
	More  []struct{ Name string } `json:"more"`
	Rules []string                `json:"rules"`
}

func find(t *testing.T, cs *mcpsdk.ClientSession, q string) findOut {
	t.Helper()
	res := call(t, cs, findToolsName, map[string]any{"q": q})
	if res.IsError {
		t.Fatalf("find_tools(%q) error: %s", q, text(t, res))
	}
	var out findOut
	if err := json.Unmarshal([]byte(text(t, res)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFindToolsRanksAndCarriesSchema(t *testing.T) {
	cs, _ := connectLean(t, echoEngine(), mcpscope.Parse(nil))
	cases := map[string]string{
		"kafka lag":             "kafka_lag",
		"merge request notes":   "git_merge_request_notes",
		"redis scan keys":       "redis_scan_keys",
		"run_db_query":          "run_db_query",
		"create test case":      "create_test_case",
		"elasticsearch mapping": "es_mapping",
		"pod logs":              "k8s_pod_logs",
		"kubectl logs":          "k8s_pod_logs",
	}
	for q, want := range cases {
		out := find(t, cs, q)
		if len(out.Tools) == 0 || out.Tools[0].Name != want {
			names := []string{}
			for _, x := range out.Tools {
				names = append(names, x.Name)
			}
			t.Errorf("find_tools(%q) top = %v, want %s first", q, names, want)
			continue
		}
		if out.Tools[0].InputSchema["type"] != "object" {
			t.Errorf("find_tools(%q): hit has no input schema", q)
		}
	}
	if out := find(t, cs, "kafka"); len(out.Tools) > findDefault || len(out.Rules) == 0 {
		t.Errorf("kafka: %d detailed hits (max %d), %d rules (want connection rules)", len(out.Tools), findDefault, len(out.Rules))
	}
	if out := find(t, cs, "pipeline"); !strings.Contains(strings.Join(out.Rules, " "), "GitHub") {
		t.Error("git hits must carry the Git rules")
	}
}

func TestCallToolRunsHiddenTool(t *testing.T) {
	cs, _ := connectLean(t, echoEngine(), mcpscope.Parse(nil))
	res := call(t, cs, callToolName, map[string]any{"name": "kafka_lag", "arguments": map[string]any{"id": "k1", "topic": "orders"}})
	if res.IsError {
		t.Fatalf("call_tool error: %s", text(t, res))
	}
	body := text(t, res)
	if !strings.Contains(body, "/api/kafka/k1/lag") || !strings.Contains(body, "topic=orders") {
		t.Errorf("call_tool did not reach kafka_lag: %s", body)
	}
	// A JSON-encoded string of arguments is accepted too.
	res = call(t, cs, callToolName, map[string]any{"name": "kafka_lag", "arguments": `{"id":"k2"}`})
	if res.IsError || !strings.Contains(text(t, res), "/api/kafka/k2/lag") {
		t.Errorf("stringified arguments: %v %s", res.IsError, text(t, res))
	}
	// A hidden tool still answers a direct call by its real name.
	res = call(t, cs, "kafka_lag", map[string]any{"id": "k3"})
	if res.IsError || !strings.Contains(text(t, res), "/api/kafka/k3/lag") {
		t.Errorf("direct call of hidden tool: %s", text(t, res))
	}
}

func TestCallToolErrors(t *testing.T) {
	cs, _ := connectLean(t, echoEngine(), mcpscope.Parse(nil))
	for _, args := range []map[string]any{
		{"name": "no_such_tool"},
		{"name": callToolName, "arguments": map[string]any{}},
		{"arguments": map[string]any{"id": "x"}},
	} {
		res := call(t, cs, callToolName, args)
		if !res.IsError || !strings.Contains(text(t, res), "nextStep") {
			t.Errorf("call_tool(%v) should be a tool error with nextStep, got %s", args, text(t, res))
		}
	}
	// Bad arguments for the real tool surface as that tool's validation error.
	res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: callToolName, Arguments: map[string]any{"name": "kafka_lag", "arguments": map[string]any{"id": 5}}})
	if err == nil && !res.IsError {
		t.Error("invalid inner arguments must fail")
	}
}

// call_tool must not widen a scoped token: out-of-scope tools aren't registered.
func TestCallToolHonorsScopes(t *testing.T) {
	scopes := "notes,http"
	cs, _ := connectLean(t, echoEngine(), mcpscope.Parse(&scopes))
	res := call(t, cs, callToolName, map[string]any{"name": "kafka_lag", "arguments": map[string]any{"id": "k1"}})
	if !res.IsError {
		t.Fatalf("out-of-scope call_tool succeeded: %s", text(t, res))
	}
	if out := find(t, cs, "kafka"); len(out.Tools) != 0 {
		t.Errorf("find_tools shows out-of-scope tools: %+v", out.Tools)
	}
	list, _ := cs.ListTools(context.Background(), nil)
	for _, tl := range list.Tools {
		if tl.Name == "list_collections" {
			t.Error("core tools outside the token's scopes must stay hidden")
		}
	}
}

func TestLeanInstructions(t *testing.T) {
	_, init := connectLean(t, echoEngine(), mcpscope.Parse(nil))
	in := init.Instructions
	for _, want := range []string{"find_tools", "call_tool", "kafka:", "recall("} {
		if !strings.Contains(in, want) {
			t.Errorf("lean instructions miss %q", want)
		}
	}
	if strings.Contains(in, "On GitHub the same tools work") {
		t.Error("lean instructions should leave the Git rules to find_tools")
	}
	scopes := "http"
	_, init = connectLean(t, echoEngine(), mcpscope.Parse(&scopes))
	if strings.Contains(init.Instructions, "kafka:") || strings.Contains(init.Instructions, "recall(") {
		t.Error("lean instructions list groups the token can't use")
	}
}

func TestIsLeanMode(t *testing.T) {
	for v, want := range map[string]bool{"lean": true, " LEAN ": true, "": false, "full": false} {
		if IsLeanMode(v) != want {
			t.Errorf("IsLeanMode(%q) != %v", v, want)
		}
	}
}

// call_tool keeps the real tool's confirmation: the user is asked with the
// real tool name, and a decline stops the call.
func TestCallToolKeepsElicitation(t *testing.T) {
	var hits atomic.Int32
	answer, msg := "decline", ""
	ctx := context.Background()
	srv := BuildServerWith(slowEngine(0, &hits), testSecret, testUser, mcpscope.Parse(nil), "", "", false, true)
	clientT, serverT := mcpsdk.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "0"}, &mcpsdk.ClientOptions{
		ElicitationHandler: func(_ context.Context, r *mcpsdk.ElicitRequest) (*mcpsdk.ElicitResult, error) {
			msg = r.Params.Message
			if answer == "accept" {
				return &mcpsdk.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
			}
			return &mcpsdk.ElicitResult{Action: answer}, nil
		},
	}).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	args := map[string]any{"name": "git_cancel_pipeline", "arguments": map[string]any{"connectionId": "g", "project": "p", "pipeline": 1}}
	res := call(t, cs, callToolName, args)
	if !res.IsError || hits.Load() != 0 || !strings.Contains(msg, "git_cancel_pipeline") {
		t.Fatalf("declined call ran or asked wrongly: hits=%d msg=%q %s", hits.Load(), msg, text(t, res))
	}
	answer = "accept"
	if res = call(t, cs, callToolName, args); res.IsError || hits.Load() != 1 {
		t.Errorf("accepted call: hits=%d %s", hits.Load(), text(t, res))
	}
}

// Over the stateless SSE endpoint, progress for a call_tool call still flows.
func TestCallToolProgressOverStatelessSSE(t *testing.T) {
	old := progressInterval
	progressInterval = 10 * time.Millisecond
	defer func() { progressInterval = old }()
	var hits atomic.Int32
	eng := slowEngine(80*time.Millisecond, &hits)
	h := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return BuildServerWith(eng, testSecret, testUser, mcpscope.Parse(nil), "", "", false, true)
	}, &mcpsdk.StreamableHTTPOptions{Stateless: true})
	srv := httptest.NewServer(h)
	defer srv.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_tool","arguments":{"name":"run_db_query","arguments":{"connectionId":"d","query":"select 1"}},"_meta":{"progressToken":"p1"}}}`
	req, _ := http.NewRequest("POST", srv.URL, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	s := string(raw)
	pi, ri := strings.Index(s, "notifications/progress"), strings.Index(s, `"result"`)
	if pi < 0 || ri < 0 || pi > ri || hits.Load() != 1 {
		t.Fatalf("progress before result over SSE (hits=%d): %s", hits.Load(), s)
	}
}

// The hosted server's "where tools run" rules stay in lean mode; the desktop
// (embedded) server never had them.
func TestLeanInstructionsHostedRules(t *testing.T) {
	old := embedded.Load()
	defer embedded.Store(old)
	for _, emb := range []bool{false, true} {
		embedded.Store(emb)
		in := leanInstructions(mcpscope.Parse(nil))
		if strings.Contains(in, "hosted PatchMan server") == emb {
			t.Errorf("embedded=%v: hosted rules present=%v", emb, !emb)
		}
	}
}
