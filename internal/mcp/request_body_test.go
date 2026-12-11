package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNormalizeRequestBody(t *testing.T) {
	ok := func(in any) string {
		t.Helper()
		out, err := normalizeRequestBody(in)
		if err != nil {
			t.Fatalf("normalize %v: %v", in, err)
		}
		return out
	}
	bad := func(in any, want string) {
		t.Helper()
		_, err := normalizeRequestBody(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("normalize %v: err=%v, want %q", in, err, want)
		}
	}

	// The legacy JSON-string form keeps working.
	if got := ok(`{"type":"json","content":"{\"a\":1}"}`); got != `{"type":"json","content":"{\"a\":1}"}` {
		t.Errorf("json string: %s", got)
	}
	// An object and a form field array are stored in the app's format.
	got := ok(map[string]any{"type": "form", "formEncoding": "multipart", "content": []any{
		map[string]any{"key": "a", "value": "1"},
		map[string]any{"key": "f", "type": "file", "filePath": "/Users/x/report.pdf"},
	}})
	var stored struct {
		Type, Content, FormEncoding string
	}
	_ = json.Unmarshal([]byte(got), &stored)
	if stored.Type != "form" || stored.FormEncoding != "multipart" {
		t.Errorf("form: %s", got)
	}
	var fields []savedFormField
	if err := json.Unmarshal([]byte(stored.Content), &fields); err != nil || len(fields) != 2 {
		t.Fatalf("form content not a field list: %s", stored.Content)
	}
	if fields[0].Type != "text" || !fields[0].Enabled || fields[1].FileName != "report.pdf" {
		t.Errorf("field defaults: %+v", fields)
	}
	// Masked values written back pass through untouched.
	ok(`{"type":"form","content":"[{\"key\":\"f\",\"type\":\"file\",\"value\":\"***\"}]"}`)
	if ok("") != "" || ok(nil) != "" {
		t.Error("empty body should stay empty")
	}

	bad(`{"type":"form","formData":[]}`, "formData")
	bad(map[string]any{"type": "form", "content": []any{map[string]any{"key": "a", "formFields": 1}}}, "formFields")
	bad(`{"type":"binary"}`, "binary")
	bad(`{"type":"yaml"}`, "isn't one of")
	bad(`{"type":"json","formEncoding":"multipart"}`, "only applies to a form")
	bad(`{"type":"form","soapAction":"x"}`, "only applies to a soap")
	bad(map[string]any{"type": "form", "formEncoding": "urlencoded", "content": []any{map[string]any{"key": "f", "type": "file", "value": "aGk="}}}, "multipart")
	bad(map[string]any{"type": "form", "content": []any{map[string]any{"key": "f", "type": "file", "value": "not base64!"}}}, "base64")
	bad(map[string]any{"type": "form", "content": []any{map[string]any{"key": "f", "type": "file", "filePath": "rel/x.txt"}}}, "absolute")
	bad(map[string]any{"type": "form", "content": []any{map[string]any{"key": "f", "type": "file", "value": "aGk=", "filePath": "/a"}}}, "not both")
	bad(map[string]any{"type": "form", "content": []any{map[string]any{"key": "a", "filePath": "/a"}}}, `type "file"`)
	bad(`{"type":"form","content":"a=1&b=2"}`, "list of fields")
	bad(`not json`, "JSON object")
}

func TestBodyView(t *testing.T) {
	v := bodyView(`{"type":"form","content":"[{\"key\":\"a\",\"value\":\"1\",\"type\":\"text\",\"enabled\":true}]","formFields":[1]}`)
	if fs, ok := v["content"].([]map[string]any); !ok || len(fs) != 1 {
		t.Errorf("content not decoded: %#v", v["content"])
	}
	if ig, _ := v["ignoredByApp"].([]string); len(ig) != 1 || ig[0] != "formFields" {
		t.Errorf("ignoredByApp: %#v", v["ignoredByApp"])
	}
	// Legacy url-encoded form content is reported, not rejected.
	if v := bodyView(`{"type":"form","content":"a=1"}`); v["uiNote"] == nil {
		t.Error("legacy form content should carry a uiNote")
	}
}

func TestRequestToolsValidateAndConvert(t *testing.T) {
	cs := connect(t, echoEngine())

	// create_request stores an object body in the app's string format.
	e := decode(t, call(t, cs, "create_request", map[string]any{
		"collectionId": "c1", "name": "Upload", "method": "POST", "url": "https://x/up",
		"body": map[string]any{"type": "form", "content": []any{map[string]any{"key": "a", "value": "1"}}},
	}))
	var sent map[string]any
	_ = json.Unmarshal([]byte(e.Body), &sent)
	if s, _ := sent["body"].(string); !strings.Contains(s, `"type":"form"`) || !strings.Contains(s, `\"key\":\"a\"`) {
		t.Errorf("create_request body: %v", sent["body"])
	}

	// An unknown key is refused before anything is saved.
	res := call(t, cs, "update_request", map[string]any{"id": "r1", "body": `{"type":"form","formData":{}}`})
	if !res.IsError || !strings.Contains(text(t, res), "formData") {
		t.Errorf("update_request should refuse formData: %s", text(t, res))
	}

	// send_http_request turns form content into the proxy's formFields.
	e = decode(t, call(t, cs, "send_http_request", map[string]any{
		"method": "POST", "url": "https://x/up",
		"body": map[string]any{"type": "form", "formFields": []any{
			map[string]any{"key": "f", "type": "file", "value": "aGk=", "fileName": "a.txt"},
		}},
	}))
	if e.Path != "/api/proxy/send" || !strings.Contains(e.Body, `"formFields"`) || !strings.Contains(e.Body, `"formEncoding":"multipart"`) {
		t.Errorf("send_http_request payload: %s %s", e.Path, e.Body)
	}

	e = decode(t, call(t, cs, "run_saved_request", map[string]any{"id": "r 1", "environmentId": "e1"}))
	if e.Method != "POST" || e.Path != "/api/requests/r 1/run" || !strings.Contains(e.Body, `"environmentId":"e1"`) {
		t.Errorf("run_saved_request: %s %s %s", e.Method, e.Path, e.Body)
	}
}

// A masked body sent back as shown passes through byte for byte, so the
// server can restore its hidden values.
func TestNormalizeKeepsMaskedBodyAsShown(t *testing.T) {
	shown := `{"type":"form","content":"[{\"key\":\"password\",\"value\":\"***\"}]"}`
	got, err := normalizeRequestBody(shown)
	if err != nil || got != shown {
		t.Fatalf("got %q %v", got, err)
	}
}

// A cURL import leaves the file name in value until the file is attached;
// echoing such a request back must not be refused.
func TestNormalizeAllowsImportedFilePlaceholder(t *testing.T) {
	if _, err := normalizeRequestBody(`{"type":"form","formEncoding":"multipart","content":"[{\"key\":\"f\",\"value\":\"report.pdf\",\"type\":\"file\",\"enabled\":true,\"fileName\":\"report.pdf\"}]"}`); err != nil {
		t.Fatal(err)
	}
}

// update_environment sends set/remove as they are, so the server edits one
// variable by key instead of replacing the list.
func TestUpdateEnvironmentSetRemove(t *testing.T) {
	cs := connect(t, echoEngine())
	e := decode(t, call(t, cs, "update_environment", map[string]any{
		"id":     "e1",
		"set":    []any{map[string]any{"key": "host", "value": "api.test"}, map[string]any{"key": "pwd", "enabled": false}},
		"remove": []string{"old"},
	}))
	if e.Method != "PUT" || e.Path != "/api/environments/e1" {
		t.Fatalf("route: %s %s", e.Method, e.Path)
	}
	for _, want := range []string{`"set":[{"key":"host","value":"api.test"},{"key":"pwd","enabled":false}]`, `"remove":["old"]`} {
		if !strings.Contains(e.Body, want) {
			t.Errorf("body %s lacks %s", e.Body, want)
		}
	}
	if strings.Contains(e.Body, `"variables"`) {
		t.Errorf("an edit by key must not send variables: %s", e.Body)
	}
}
