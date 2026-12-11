package mcp

// Lean tool mode: an opt-in, per-client way to keep the tool list small.
//
// The full tool list costs an agent's context ~30K tokens on every session
// (TestMeasureToolSurface). In lean mode the server registers every tool as
// usual, but tools/list answers only a small core set plus two meta tools:
//
//   - find_tools(q)          searches every tool this token may use and returns
//     the best matches with their input schema;
//   - call_tool(name, args)  runs any of them.
//
// The server is stateless (rebuilt per HTTP request), so there is no session
// to "enable" a group on and no stream to push tools/list_changed — hence a
// proxy instead of dynamic registration. call_tool re-dispatches the call to
// the real tool inside the same session, so the token's scopes, the real
// tool's confirmation (elicitation) and progress all apply unchanged. A
// hidden tool may also be called directly by its real name.
//
// Clients opt in with ?tools=lean on the MCP URL or the X-PatchMan-Tools: lean
// header (the stdio bridge's --lean flag sends it).

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"patchman-be/internal/mcpinstr"
	"patchman-be/internal/mcpscope"
)

// ToolsModeHeader selects the tool mode per request ("lean" or empty).
const ToolsModeHeader = "X-PatchMan-Tools"

// IsLeanMode reports whether a query/header value asks for lean mode.
func IsLeanMode(v string) bool { return strings.EqualFold(strings.TrimSpace(v), "lean") }

const (
	findToolsName = "find_tools"
	callToolName  = "call_tool"
)

// leanCore is the set tools/list still shows in lean mode (when the token's
// scopes register them): memory and the everyday request tools.
var leanCore = map[string]bool{
	"recall": true, "remember": true,
	"list_collections": true, "get_request": true,
	"send_http_request": true, "run_saved_request": true,
	findToolsName: true, callToolName: true,
}

// groupHints is the one-line catalog lean instructions show per tool group,
// so the agent knows what to search for.
var groupHints = []struct{ group, hint string }{
	{mcpscope.GroupCollections, "collections: list/create/update/reorder collections"},
	{mcpscope.GroupRequests, "requests: saved requests (get/create/update/delete)"},
	{mcpscope.GroupEnvironments, "environments: environment variables"},
	{mcpscope.GroupTestCases, "testcases: QA test cases, folders, run_test_folder; qa_* review/radar/rounds (with git)"},
	{mcpscope.GroupMocks, "mocks: mock servers and routes"},
	{mcpscope.GroupConnections, "connections: list_*_connections for every tool below"},
	{mcpscope.GroupHTTP, "http: send_http_request, run_saved_request, dns_lookup"},
	{mcpscope.GroupDB, "db: run_db_query (Postgres, MySQL, SQL Server, Mongo, BigQuery…)"},
	{mcpscope.GroupES, "es: Elasticsearch indices, mappings, requests, Kibana data views"},
	{mcpscope.GroupRedis, "redis: scan keys, get, key meta, commands"},
	{mcpscope.GroupKafka, "kafka: brokers, topics, groups, lag, consume"},
	{mcpscope.GroupS3, "s3: buckets, objects"},
	{mcpscope.GroupK8s, "k8s: contexts, overview, list/get resources"},
	{mcpscope.GroupGit, "git: repos, files, merge requests, pipelines, jobs, CI (GitLab + GitHub)"},
	{mcpscope.GroupDevTools, "devtools: developer utilities"},
	{mcpscope.GroupWhiteboards, "whiteboards: create/draw/update whiteboards"},
	{mcpscope.GroupNotes, "notes: notes and memory (search_notes, link_notes, memory_folders, forget)"},
	{mcpscope.GroupGrafana, "grafana: dashboards, datasources, panel data, queries"},
	{mcpscope.GroupRabbitMQ, "rabbitmq: overview, queues, exchanges, peek, publish"},
	{mcpscope.GroupObservability, "observability: service map, service detail, New Relic"},
	{mcpscope.GroupGraylog, "graylog: streams, search, dashboards"},
	{mcpscope.GroupGCP, "gcp: projects, GCS, Pub/Sub, logs, GKE"},
	{mcpscope.GroupJira, "jira: projects, search, issues"},
}

// leanInstructions replaces the connection and Git rules (find_tools hands
// them out with the matching tools) with how lean mode works.
func leanInstructions(scopes mcpscope.ToolScopes) string {
	var b strings.Builder
	if scopes.Allows(mcpscope.GroupNotes) {
		b.WriteString(mcpinstr.MemoryInstructions)
		b.WriteString("\n\n")
	}
	if !embedded.Load() {
		b.WriteString(hostedRules)
		b.WriteString("\n\n")
	}
	b.WriteString("Lean tool mode: tools/list shows only a few tools. Every other PatchMan tool is reachable:\n")
	b.WriteString("- find_tools(q) — keywords (\"kafka lag\", \"merge request\", \"redis\"); returns matching tools with their input schema.\n")
	b.WriteString("- call_tool(name, arguments) — runs one of them; arguments follow that tool's schema.\n")
	b.WriteString("Tool groups:")
	for _, g := range groupHints {
		if scopes.Allows(g.group) {
			b.WriteString("\n- ")
			b.WriteString(g.hint)
		}
	}
	if PluginTools != nil {
		b.WriteString("\n- installed plugins: search their names")
	}
	return b.String()
}

// leanMiddleware filters tools/list to the core set and serves find_tools /
// call_tool.
func leanMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		switch method {
		case "tools/list":
			res, err := next(ctx, method, req)
			if lr, ok := res.(*mcpsdk.ListToolsResult); ok && err == nil {
				kept := []*mcpsdk.Tool{}
				for _, t := range lr.Tools {
					if leanCore[t.Name] {
						kept = append(kept, t)
					}
				}
				out := *lr
				out.Tools = kept
				return &out, nil
			}
			return res, err
		case "tools/call":
			cr, ok := req.(*mcpsdk.CallToolRequest)
			if !ok || cr.Params == nil {
				break
			}
			switch cr.Params.Name {
			case findToolsName:
				return findTools(ctx, next, cr)
			case callToolName:
				return callTool(ctx, next, cr)
			}
		}
		return next(ctx, method, req)
	}
}

// allTools lists every registered tool, past the lean filter.
func allTools(ctx context.Context, next mcpsdk.MethodHandler, s *mcpsdk.ServerSession) ([]*mcpsdk.Tool, error) {
	var tools []*mcpsdk.Tool
	cursor := ""
	for range 20 {
		res, err := next(ctx, "tools/list", &mcpsdk.ListToolsRequest{Session: s, Params: &mcpsdk.ListToolsParams{Cursor: cursor}})
		if err != nil {
			return nil, err
		}
		lr, _ := res.(*mcpsdk.ListToolsResult)
		if lr == nil {
			break
		}
		for _, t := range lr.Tools {
			if t.Name != findToolsName && t.Name != callToolName {
				tools = append(tools, t)
			}
		}
		if lr.NextCursor == "" {
			break
		}
		cursor = lr.NextCursor
	}
	return tools, nil
}

type findToolsIn struct {
	Q     string `json:"q"`
	Limit int    `json:"limit"`
}

const (
	findDefault = 5
	findMax     = 10
	findMore    = 15 // extra names (no schema) after the detailed hits
)

func findTools(ctx context.Context, next mcpsdk.MethodHandler, cr *mcpsdk.CallToolRequest) (mcpsdk.Result, error) {
	var in findToolsIn
	if len(cr.Params.Arguments) > 0 {
		if err := json.Unmarshal(cr.Params.Arguments, &in); err != nil {
			return toolErr("find_tools: arguments must be {\"q\": \"…\", \"limit\": n}", ""), nil
		}
	}
	terms := searchTerms(in.Q)
	if len(terms) == 0 {
		return toolErr("find_tools needs q: keywords such as \"kafka lag\" or \"merge request\"", "See the tool groups in the server instructions."), nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = findDefault
	}
	if limit > findMax {
		limit = findMax
	}
	tools, err := allTools(ctx, next, cr.Session)
	if err != nil {
		return nil, err
	}
	type hit struct {
		t     *mcpsdk.Tool
		score int
	}
	var hits []hit
	for _, t := range tools {
		if sc := toolScore(t, terms); sc > 0 {
			hits = append(hits, hit{t, sc})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].t.Name < hits[j].t.Name
	})
	type detail struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		ReadOnly    bool   `json:"readOnly,omitempty"`
		InputSchema any    `json:"inputSchema"`
	}
	type brief struct {
		Name    string `json:"name"`
		Summary string `json:"summary"`
	}
	out := struct {
		Tools []detail `json:"tools"`
		More  []brief  `json:"more,omitempty"`
		Rules []string `json:"rules,omitempty"`
		Next  string   `json:"nextStep"`
	}{Tools: []detail{}}
	needConn, needGit := false, false
	for i, h := range hits {
		if strings.HasPrefix(h.t.Name, "git_") {
			needGit = true
		}
		if isConnectionTool(h.t.Name) {
			needConn = true
		}
		switch {
		case i < limit:
			out.Tools = append(out.Tools, detail{
				Name: h.t.Name, Description: h.t.Description,
				ReadOnly:    h.t.Annotations != nil && h.t.Annotations.ReadOnlyHint,
				InputSchema: h.t.InputSchema,
			})
		case i < limit+findMore:
			out.More = append(out.More, brief{h.t.Name, firstSentence(h.t.Description)})
		}
	}
	if needConn {
		out.Rules = append(out.Rules, connectionRules)
	}
	if needGit {
		out.Rules = append(out.Rules, gitRules)
	}
	if len(out.Tools) == 0 {
		out.Next = "No tool matched. Try other keywords or a group name from the server instructions."
	} else {
		out.Next = "Run one with call_tool(name, arguments). Ask find_tools again with a tool name from \"more\" to see its schema."
	}
	b, _ := json.Marshal(out)
	return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(b)}}}, nil
}

type callToolIn struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func callTool(ctx context.Context, next mcpsdk.MethodHandler, cr *mcpsdk.CallToolRequest) (mcpsdk.Result, error) {
	var in callToolIn
	if err := json.Unmarshal(cr.Params.Arguments, &in); err != nil || strings.TrimSpace(in.Name) == "" {
		return toolErr("call_tool needs {\"name\": \"<tool>\", \"arguments\": {…}}", "Find the tool and its schema with find_tools first."), nil
	}
	name := strings.TrimSpace(in.Name)
	if name == findToolsName || name == callToolName {
		return toolErr(name+" can't be run through call_tool", "Call it directly."), nil
	}
	args := in.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	// A JSON-encoded object string ("{\"id\":…}") is a common slip; accept it.
	if args[0] == '"' {
		var s string
		if json.Unmarshal(args, &s) == nil && strings.HasPrefix(strings.TrimSpace(s), "{") {
			args = json.RawMessage(s)
		}
	}
	inner := &mcpsdk.CallToolRequest{
		Session: cr.Session,
		Extra:   cr.Extra,
		Params:  &mcpsdk.CallToolParamsRaw{Meta: cr.Params.Meta, Name: name, Arguments: args},
	}
	res, err := next(ctx, "tools/call", inner)
	if err != nil && strings.Contains(err.Error(), "unknown tool") {
		return toolErr(fmt.Sprintf("no tool named %q (or this token may not use it)", name), "Search with find_tools for the right name."), nil
	}
	return res, err
}

func toolErr(msg, nextStep string) *mcpsdk.CallToolResult {
	m := map[string]string{"error": msg}
	if nextStep != "" {
		m["nextStep"] = nextStep
	}
	b, _ := json.Marshal(m)
	return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(b)}}, IsError: true}
}

// searchTerms lowercases q and splits it on anything but letters/digits.
func searchTerms(q string) []string {
	f := strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 127)
	})
	var out []string
	for _, t := range f {
		if len(t) >= 2 {
			out = append(out, t)
		}
	}
	return out
}

// toolScore ranks a tool for the terms: an exact name wins, then name parts,
// then description words. Every term that matches nothing costs points, so
// "kafka lag" puts kafka_lag above every other kafka tool.
func toolScore(t *mcpsdk.Tool, terms []string) int {
	name := strings.ToLower(t.Name)
	desc := strings.ToLower(t.Description)
	full := strings.Join(terms, "_")
	if name == full {
		return 1000
	}
	score, matched := 0, 0
	parts := strings.Split(name, "_")
	for _, term := range terms {
		hit := false
		for _, p := range parts {
			if p == term {
				score += 30
				hit = true
			} else if strings.HasPrefix(p, term) || (len(p) >= 3 && strings.HasPrefix(term, p)) {
				score += 15
				hit = true
			}
		}
		if strings.Contains(desc, term) {
			score += 5
			hit = true
		}
		if hit {
			matched++
		}
	}
	if matched == 0 {
		return 0
	}
	return score + matched*20 - (len(terms)-matched)*10
}

func isConnectionTool(name string) bool {
	for _, p := range []string{"list_", "run_db", "es_", "redis_", "kafka_", "s3_", "k8s_", "grafana_", "rabbitmq_", "graylog_", "gcs_", "gcp_", "gke_", "pubsub_", "jira_", "newrelic_", "service_"} {
		if strings.HasPrefix(name, p) && !strings.HasPrefix(name, "list_collection") && name != "list_environments" && !strings.HasPrefix(name, "list_test") && !strings.HasPrefix(name, "list_mock") && name != "list_notes" && name != "list_whiteboards" {
			return true
		}
	}
	return false
}

func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i > 0 && i < 160 {
		return s[:i+1]
	}
	if len(s) > 160 {
		return s[:157] + "…"
	}
	return s
}

// registerLeanTools adds find_tools and call_tool (their calls are served by
// leanMiddleware; the handlers only run if the middleware is bypassed).
func registerLeanTools(s *mcpsdk.Server) {
	s.AddTool(&mcpsdk.Tool{
		Name:        findToolsName,
		Description: "Search every PatchMan tool this token may use (lean mode hides most of them). Returns the best matches with their input schema, then more names. Then run one with call_tool.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"q":     map[string]any{"type": "string", "description": "keywords, e.g. \"kafka lag\", \"merge request notes\", \"redis\""},
				"limit": map[string]any{"type": "integer", "description": "matches with schema (default 5, max 10)"},
			},
			"required": []string{"q"},
		},
		Annotations: hintsFor(readLocal),
	}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return toolErr("find_tools is served only in lean mode", ""), nil
	})
	s.AddTool(&mcpsdk.Tool{
		Name:        callToolName,
		Description: "Run any PatchMan tool by name (find it and its schema with find_tools). The real tool's permissions and confirmation apply.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":      map[string]any{"type": "string", "description": "tool name from find_tools"},
				"arguments": map[string]any{"type": "object", "description": "the tool's arguments, per its inputSchema"},
			},
			"required": []string{"name"},
		},
		Annotations: hintsFor(writeRemote), // worst case: it can run any tool
	}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return toolErr("call_tool is served only in lean mode", ""), nil
	})
}
