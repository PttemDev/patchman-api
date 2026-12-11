package mcp

// Result shaping for data tools (DB rows, ES hits, Kafka messages, …).
//
// A data tool can return far more than an agent needs: whole documents,
// stack traces, the same error a hundred times. Shaping keeps the reply
// small by default and never loses data silently:
//
//   - detail=compact (default): long string values inside the result list
//     are cut to a few hundred characters, repeated log messages are grouped,
//     and the reply is kept under a small byte budget;
//   - detail=full: nothing is cut or grouped; only the client's hard reply
//     cap applies;
//   - detail=summary: counts and value distributions only, no rows;
//   - whenever anything was left out, the reply carries one "truncated" note
//     saying what was cut and the exact call that returns the rest (a native
//     page parameter of that tool, or detail=full).
//
// Shaping is opt-in per tool (shapeProfile) and happens only in the MCP
// layer: the REST endpoints the UI uses are untouched, and an explicit
// limit / size / n from the caller always wins over a compact default.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// shapeIn is embedded in a data tool's input struct; it adds the detail
// parameter to that tool's schema.
type shapeIn struct {
	Detail string `json:"detail,omitempty" jsonschema:"compact (default: long values cut, repeats grouped) | full (nothing cut; page for more) | summary (counts only)"`
}

func (s shapeIn) detail() string {
	switch strings.ToLower(strings.TrimSpace(s.Detail)) {
	case "full":
		return "full"
	case "summary":
		return "summary"
	}
	return "compact"
}

const (
	compactBudget = 24 * 1024 // bytes; a compact reply stays under this
	compactValue  = 300       // chars a compact string value keeps
)

// shapeProfile says how one tool's reply is shaped.
type shapeProfile struct {
	// listPath is the path (object keys) to the result list, e.g.
	// {"data","hits"}. When any path is missing the reply passes through.
	// Several paths may be tried in order (multi-statement DB replies).
	listPaths [][]string
	// dedup groups list items whose message text (the first non-empty of
	// msgKeys, on the item, its _source or its fields) is the same once ids,
	// hex and long numbers are stripped (log searches).
	dedup   bool
	msgKeys []string
	// moreExists reports that the backend itself stopped early (its own
	// limit), so more data exists beyond the reply; "" when not.
	moreExists func(root map[string]any) string
	// next names the native call that returns what was left out, given the
	// last item still shown (nil when every item was shown) and the reply.
	next func(last any, root map[string]any) string
}

// shapeReply shapes body for detail. Non-JSON bodies and replies without the
// profile's list pass through unchanged.
func shapeReply(body, detail string, p shapeProfile) string {
	trimmed := bytes.TrimSpace([]byte(body))
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return body
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return body
	}
	parent, key, list := findList(root, p.listPaths)
	if list == nil {
		return body
	}
	notes := []string{}
	var lastFetched any
	if len(list) > 0 {
		lastFetched = list[len(list)-1]
	}

	if detail == "summary" {
		parent[key] = nil
		delete(parent, key)
		root["summary"] = summarize(list, parent)
		msg := fmt.Sprintf("summary of the %d items fetched, not shown — call again with detail=compact (or full) to see them", len(list))
		if p.moreExists != nil && len(list) > 0 {
			if m := p.moreExists(root); m != "" {
				msg += "; " + m
			}
		}
		root["truncated"] = msg
		return marshalOr(root, body)
	}

	if detail == "compact" {
		if p.dedup {
			var grouped int
			list, grouped = dedupItems(list, p.msgKeys)
			if grouped > 0 {
				notes = append(notes, fmt.Sprintf("%d repeated messages grouped (see repeat)", grouped))
			}
		}
		cut := 0
		for i := range list {
			list[i] = cutStrings(list[i], compactValue, &cut)
		}
		if cut > 0 {
			notes = append(notes, fmt.Sprintf("%d long values cut at %d chars", cut, compactValue))
		}
	}
	parent[key] = list

	budget := compactBudget
	if detail == "full" {
		budget = maxReplyBytes
	}
	shown := len(list)
	if out, err := json.Marshal(root); err == nil && len(out) > budget {
		shown = fitItems(root, parent, key, list, budget)
		parent[key] = list[:shown]
	}
	if shown < len(list) {
		notes = append(notes, fmt.Sprintf("showing %d of %d items", shown, len(list)))
	}
	// An empty list is a count/aggregation-first query: "more exist" would
	// only nudge the agent to fetch documents it did not ask for.
	if p.moreExists != nil && len(list) > 0 {
		if m := p.moreExists(root); m != "" {
			notes = append(notes, m)
		}
	}
	// The native next call continues after the last item shown, or after
	// the last one fetched when the list was not cut.
	last := lastFetched
	if shown < len(list) && shown > 0 {
		last = list[shown-1]
	}
	if len(notes) > 0 || shown < len(list) {
		more := ""
		if p.next != nil {
			more = p.next(last, root)
		}
		if detail == "compact" && (len(notes) > 0) {
			if more != "" {
				more += "; "
			}
			more += "detail=full returns values uncut"
		}
		msg := strings.Join(notes, "; ")
		if more != "" {
			msg += " — for more: " + more
		}
		root["truncated"] = msg
	}
	return marshalOr(root, body)
}

func marshalOr(v any, fallback string) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return string(b)
}

// findList walks the first path that exists to a list.
func findList(root map[string]any, paths [][]string) (map[string]any, string, []any) {
	for _, path := range paths {
		cur := root
		ok := true
		for i, k := range path {
			if i == len(path)-1 {
				if l, isList := cur[k].([]any); isList {
					return cur, k, l
				}
				ok = false
				break
			}
			next, isMap := cur[k].(map[string]any)
			if !isMap {
				ok = false
				break
			}
			cur = next
		}
		_ = ok
	}
	return nil, "", nil
}

// fitItems returns how many leading items keep the whole reply under budget
// (at least 1).
func fitItems(root, parent map[string]any, key string, list []any, budget int) int {
	parent[key] = []any{}
	base, _ := json.Marshal(root)
	used := len(base) + 600 // room for the truncated note
	n := 0
	for _, it := range list {
		b, _ := json.Marshal(it)
		if used+len(b)+1 > budget {
			break
		}
		used += len(b) + 1
		n++
	}
	if n == 0 && len(list) > 0 {
		n = 1
	}
	return n
}

// cutStrings shortens every string longer than max inside v, counting cuts.
func cutStrings(v any, max int, cut *int) any {
	switch t := v.(type) {
	case string:
		r := []rune(t)
		if len(r) > max {
			*cut++
			return string(r[:max]) + fmt.Sprintf("…(+%d chars)", len(r)-max)
		}
		return t
	case map[string]any:
		for k, val := range t {
			t[k] = cutStrings(val, max, cut)
		}
		return t
	case []any:
		for i, val := range t {
			t[i] = cutStrings(val, max, cut)
		}
		return t
	}
	return v
}

var (
	fpUUID = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	fpHex  = regexp.MustCompile(`\b(0x)?[0-9a-fA-F]{12,}\b`)
	fpNum  = regexp.MustCompile(`\d{4,}`) // ids, timestamps, ports; keeps status codes like 404 vs 500
)

// fingerprint is a message with its variable parts (ids, numbers) removed.
func fingerprint(s string) string {
	s = fpUUID.ReplaceAllString(s, "<id>")
	s = fpHex.ReplaceAllString(s, "<hex>")
	s = fpNum.ReplaceAllString(s, "<n>")
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}

// esMessageKeys are the usual message fields of log documents.
var esMessageKeys = []string{"message", "msg", "log", "error.message", "exception"}

// messageOf finds an item's log message: the first of keys on the item, in
// its _source (ES hits) or in its fields.
func messageOf(item any, keys []string) string {
	m, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	for _, scope := range []map[string]any{m, asMap(m["_source"]), asMap(m["fields"])} {
		if scope == nil {
			continue
		}
		for _, k := range keys {
			switch v := scope[k].(type) {
			case string:
				if v != "" {
					return v
				}
			case []any: // ES fields: values are arrays
				if len(v) > 0 {
					if s, ok := v[0].(string); ok && s != "" {
						return s
					}
				}
			}
		}
	}
	return ""
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// dedupItems keeps the first item of each message fingerprint and records
// on it how many items it stands for ("repeat"). Items without a message are
// kept as they are. It returns the new list and how many items were grouped.
func dedupItems(list []any, keys []string) ([]any, int) {
	firstAt := map[string]int{}
	out := make([]any, 0, len(list))
	counts := []int{}
	grouped := 0
	for _, it := range list {
		msg := messageOf(it, keys)
		if msg == "" {
			out = append(out, it)
			counts = append(counts, 1)
			continue
		}
		fp := fingerprint(msg)
		if i, seen := firstAt[fp]; seen {
			counts[i]++
			grouped++
			continue
		}
		firstAt[fp] = len(out)
		out = append(out, it)
		counts = append(counts, 1)
	}
	for i, n := range counts {
		if n > 1 {
			if m, ok := out[i].(map[string]any); ok {
				m["repeat"] = n
			}
		}
	}
	return out, grouped
}

// summarize counts items and, for each field with few distinct values among
// them, how often each value occurs. Array rows are read through a sibling
// "columns" list ([{name}]) when there is one (DB results).
func summarize(list []any, parent map[string]any) map[string]any {
	var cols []string
	if cs, ok := parent["columns"].([]any); ok {
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok {
				name, _ := m["name"].(string)
				cols = append(cols, name)
			}
		}
	}
	values := map[string]map[string]int{}
	for _, it := range list {
		fields := map[string]any{}
		switch t := it.(type) {
		case map[string]any:
			for k, v := range t {
				fields[k] = v
			}
			if src := asMap(t["_source"]); src != nil {
				for k, v := range src {
					fields[k] = v
				}
			}
		case []any:
			for i, v := range t {
				if i < len(cols) {
					fields[cols[i]] = v
				}
			}
		}
		for k, v := range fields {
			var s string
			switch x := v.(type) {
			case string:
				s = x
			case json.Number:
				s = x.String()
			case bool:
				s = fmt.Sprint(x)
			default:
				continue
			}
			if len(s) > 80 {
				continue
			}
			if values[k] == nil {
				values[k] = map[string]int{}
			}
			values[k][s]++
		}
	}
	dist := map[string]any{}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if n := len(values[k]); n >= 1 && n <= 10 && n < len(list) {
			dist[k] = values[k]
		}
	}
	out := map[string]any{"items": len(list)}
	if len(cols) > 0 {
		out["columns"] = cols
	}
	if len(dist) > 0 {
		out["values"] = dist
	}
	return out
}

// ---- per-tool profiles -------------------------------------------------------

var dbShape = shapeProfile{
	listPaths: [][]string{{"data", "rows"}},
	moreExists: func(root map[string]any) string {
		if t, _ := asMap(root["data"])["rowsTruncated"].(bool); t {
			return "row limit reached, more rows exist"
		}
		return ""
	},
	next: func(last any, root map[string]any) string {
		return "pass a higher limit (0 = uncapped, owner only), or page with offset / OFFSET in the query"
	},
}

var esSearchShape = shapeProfile{
	// es_request replies {"data": {"status", "tookMs", "body": <ES reply>}}.
	listPaths: [][]string{{"data", "body", "hits", "hits"}},
	dedup:     true,
	msgKeys:   esMessageKeys,
	moreExists: func(root map[string]any) string {
		h := asMap(asMap(asMap(root["data"])["body"])["hits"])
		list, _ := h["hits"].([]any)
		var total any
		switch t := h["total"].(type) {
		case map[string]any:
			total = t["value"]
		default:
			total = t
		}
		if n, ok := total.(json.Number); ok {
			if v, err := n.Int64(); err == nil && v > int64(len(list)) {
				return fmt.Sprintf("%d hits match in total", v)
			}
		}
		return ""
	},
	next: func(last any, root map[string]any) string {
		if s := sortOf(last); s != "" {
			return "add \"search_after\": " + s + " to the body (keep the same sort), or use from/size"
		}
		return "narrow the query or page with from/size or search_after"
	},
}

var esDataViewShape = shapeProfile{
	listPaths: [][]string{{"data", "hits"}},
	dedup:     true,
	msgKeys:   esMessageKeys,
	moreExists: func(root map[string]any) string {
		d := asMap(root["data"])
		if more, _ := d["hasMore"].(bool); more {
			return fmt.Sprintf("more hits exist (total %v)", d["total"])
		}
		return ""
	},
	next: func(last any, root map[string]any) string {
		d := asMap(root["data"])
		pit, _ := d["pitId"].(string)
		if s := sortOf(last); s != "" && pit != "" {
			return fmt.Sprintf("call again with pitId=%q and searchAfter=%s", pit, s)
		}
		if s := sortOf(last); s != "" {
			return "call again with searchAfter=" + s
		}
		return "narrow from/to or the query"
	},
}

var kafkaShape = shapeProfile{
	listPaths: [][]string{{"data", "messages"}},
	moreExists: func(root map[string]any) string {
		if t, _ := asMap(root["data"])["truncated"].(bool); t {
			return "message limit reached, more messages exist"
		}
		return ""
	},
	next: func(last any, root map[string]any) string {
		if m := asMap(last); m != nil {
			return fmt.Sprintf("call again with mode=offset, partition=%v, offset=%v+1 for the messages after the last one shown", m["partition"], m["offset"])
		}
		return "use mode=offset or timestamp to read a narrower range"
	},
}

var gcpLogsShape = shapeProfile{
	listPaths: [][]string{{"data", "entries"}},
	dedup:     true,
	msgKeys:   []string{"message"}, // "log" is the log name here, not text
	moreExists: func(root map[string]any) string {
		if tok, _ := asMap(root["data"])["nextPageToken"].(string); tok != "" {
			return "more entries exist"
		}
		return ""
	},
	next: func(last any, root map[string]any) string {
		if tok, _ := asMap(root["data"])["nextPageToken"].(string); tok != "" {
			return fmt.Sprintf("the next page: call again with pageToken=%q (or narrow from/to or the filter)", tok)
		}
		return "narrow from/to or the filter (severity, resource), or raise pageSize"
	},
}

var pubsubShape = shapeProfile{
	listPaths: [][]string{{"data", "messages"}},
	next: func(last any, root map[string]any) string {
		return "peek again with a smaller max"
	},
}

// NRQL rows are query results (FACET counts…), like DB rows: never grouped.
var nrqlShape = shapeProfile{
	listPaths: [][]string{{"data", "rows"}},
	next: func(last any, root map[string]any) string {
		return "add LIMIT / a shorter SINCE, SELECT fewer attributes, or FACET instead of raw rows"
	},
}

func sortOf(hit any) string {
	m := asMap(hit)
	if m == nil || m["sort"] == nil {
		return ""
	}
	b, err := json.Marshal(m["sort"])
	if err != nil {
		return ""
	}
	return string(b)
}
