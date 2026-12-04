package mcp

// Saved request bodies: what the app's request editor reads, checked on the
// way in so a request an agent saves shows up in the app as written.
//
// The stored body is a JSON object {type, content, …} kept as a string. For a
// form body, content is itself a JSON string holding the field list. Agents
// may pass the body as an object and a form's fields as an array; both are
// stored in the app's format. Unknown keys are refused instead of saved
// silently, because the app would ignore them.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

const bodyDoc = `body: {type, content, …} as an object or a JSON string. ` +
	`type is none, json, xml, raw, graphql, soap or form. ` +
	`For json/xml/raw/graphql/soap, content is the body text. ` +
	`For form, content is a list of fields [{key, value, type: "text"|"file", enabled, fileName, fileType, filePath}] (an array, or that array as a JSON string); ` +
	`formEncoding is "urlencoded" (default for text-only forms) or "multipart" (forced when a file field is present). ` +
	`A file field carries the file either as value = base64 of its bytes (with fileName and fileType), or as filePath = an absolute path read when the request is sent (PatchMan desktop app only; no hidden folders or key files, max 25 MB). ` +
	`soap also takes soapVersion ("1.1"|"1.2"), soapAction, soapOperation, wsdlUrl. ` +
	`{{variables}} work in text values. Unknown keys are refused.`

var bodyTypes = map[string]bool{"none": true, "json": true, "xml": true, "raw": true, "graphql": true, "soap": true, "form": true}

type savedBody struct {
	Type          string `json:"type"`
	Content       string `json:"content"`
	FormEncoding  string `json:"formEncoding,omitempty"`
	SoapVersion   string `json:"soapVersion,omitempty"`
	SoapAction    string `json:"soapAction,omitempty"`
	SoapOperation string `json:"soapOperation,omitempty"`
	WsdlURL       string `json:"wsdlUrl,omitempty"`
}

type savedFormField struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Type     string `json:"type"`
	Enabled  bool   `json:"enabled"`
	FileName string `json:"fileName,omitempty"`
	FileType string `json:"fileType,omitempty"`
	FilePath string `json:"filePath,omitempty"`
}

var bodyKeys = []string{"type", "content", "formEncoding", "soapVersion", "soapAction", "soapOperation", "wsdlUrl"}
var fieldKeys = []string{"key", "value", "type", "enabled", "fileName", "fileType", "filePath"}

func unknownKeys(m map[string]json.RawMessage, allowed []string) []string {
	ok := map[string]bool{}
	for _, k := range allowed {
		ok[k] = true
	}
	var bad []string
	for k := range m {
		if !ok[k] {
			bad = append(bad, k)
		}
	}
	sort.Strings(bad)
	return bad
}

func rawString(m map[string]json.RawMessage, key string) (string, error) {
	r, ok := m[key]
	if !ok || string(r) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(r, &s); err != nil {
		return "", fmt.Errorf("body.%s must be a string", key)
	}
	return s, nil
}

// normalizeRequestBody checks a body an agent sends and returns it in the
// app's stored format. in is a JSON string or an already decoded value.
func normalizeRequestBody(in any) (string, error) {
	var raw []byte
	switch v := in.(type) {
	case nil:
		return "", nil
	case string:
		if strings.TrimSpace(v) == "" {
			return "", nil
		}
		raw = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "", fmt.Errorf("body: %v", err)
		}
		raw = b
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", fmt.Errorf("body must be a JSON object {type, content, …}. %s", bodyDoc)
	}
	if bad := unknownKeys(m, bodyKeys); len(bad) > 0 {
		return "", fmt.Errorf("body has keys the app doesn't read: %s. Allowed: %s. %s", strings.Join(bad, ", "), strings.Join(bodyKeys, ", "), bodyDoc)
	}
	var out savedBody
	var err error
	if out.Type, err = rawString(m, "type"); err != nil {
		return "", err
	}
	if out.Type == "" {
		out.Type = "none"
	}
	if out.Type == "binary" {
		return "", fmt.Errorf("binary bodies aren't supported by the app's editor; use a form body with a file field")
	}
	if !bodyTypes[out.Type] {
		return "", fmt.Errorf("body.type %q isn't one of none, json, xml, raw, graphql, soap, form", out.Type)
	}
	for _, k := range []string{"formEncoding", "soapVersion", "soapAction", "soapOperation", "wsdlUrl"} {
		s, err := rawString(m, k)
		if err != nil {
			return "", err
		}
		if s == "" {
			continue
		}
		isSoap := k != "formEncoding"
		if isSoap && out.Type != "soap" {
			return "", fmt.Errorf("body.%s only applies to a soap body", k)
		}
		if !isSoap && out.Type != "form" {
			return "", fmt.Errorf("body.formEncoding only applies to a form body")
		}
		switch k {
		case "formEncoding":
			if s != "multipart" && s != "urlencoded" {
				return "", fmt.Errorf(`body.formEncoding must be "multipart" or "urlencoded"`)
			}
			out.FormEncoding = s
		case "soapVersion":
			if s != "1.1" && s != "1.2" {
				return "", fmt.Errorf(`body.soapVersion must be "1.1" or "1.2"`)
			}
			out.SoapVersion = s
		case "soapAction":
			out.SoapAction = s
		case "soapOperation":
			out.SoapOperation = s
		case "wsdlUrl":
			out.WsdlURL = s
		}
	}

	content := m["content"]
	if out.Type == "form" {
		fields, err := normalizeFormFields(content)
		if err != nil {
			return "", err
		}
		hasFile := false
		for _, f := range fields {
			if f.Type == "file" && f.Enabled {
				hasFile = true
			}
		}
		if hasFile && out.FormEncoding == "urlencoded" {
			return "", fmt.Errorf(`a form with a file field is always sent as multipart; drop formEncoding "urlencoded"`)
		}
		b, _ := marshalNoEscape(fields)
		out.Content = string(b)
	} else if len(content) > 0 && string(content) != "null" {
		var s string
		if err := json.Unmarshal(content, &s); err != nil {
			if out.Type == "json" || out.Type == "graphql" {
				// A JSON value given inline is stored as its text.
				out.Content = string(content)
			} else {
				return "", fmt.Errorf("body.content must be a string for a %s body", out.Type)
			}
		} else {
			out.Content = s
		}
	}
	// A body echoed back with *** placeholders must reach the server exactly
	// as it was shown, or the hidden values can't be put back.
	if _, isStr := in.(string); isStr && strings.Contains(string(raw), "***") {
		var c string
		if out.Type != "form" || json.Unmarshal(content, &c) == nil {
			return string(raw), nil
		}
	}
	b, err := marshalNoEscape(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func normalizeFormFields(content json.RawMessage) ([]savedFormField, error) {
	if len(content) == 0 || string(content) == "null" {
		return []savedFormField{}, nil
	}
	list := content
	var s string
	if json.Unmarshal(content, &s) == nil {
		if strings.TrimSpace(s) == "" {
			return []savedFormField{}, nil
		}
		list = json.RawMessage(s)
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(list, &items); err != nil {
		return nil, fmt.Errorf("a form body's content must be a list of fields [{key, value, type, enabled}] (an array or that array as a JSON string)")
	}
	out := make([]savedFormField, 0, len(items))
	for i, it := range items {
		if bad := unknownKeys(it, fieldKeys); len(bad) > 0 {
			return nil, fmt.Errorf("form field %d has keys the app doesn't read: %s. Allowed: %s", i, strings.Join(bad, ", "), strings.Join(fieldKeys, ", "))
		}
		f := savedFormField{Enabled: true}
		var err error
		if f.Key, err = rawString(it, "key"); err != nil {
			return nil, fmt.Errorf("form field %d: %v", i, err)
		}
		if f.Value, err = rawString(it, "value"); err != nil {
			return nil, fmt.Errorf("form field %d: %v", i, err)
		}
		if f.Type, err = rawString(it, "type"); err != nil {
			return nil, fmt.Errorf("form field %d: %v", i, err)
		}
		if f.FileName, err = rawString(it, "fileName"); err != nil {
			return nil, fmt.Errorf("form field %d: %v", i, err)
		}
		if f.FileType, err = rawString(it, "fileType"); err != nil {
			return nil, fmt.Errorf("form field %d: %v", i, err)
		}
		if f.FilePath, err = rawString(it, "filePath"); err != nil {
			return nil, fmt.Errorf("form field %d: %v", i, err)
		}
		if r, ok := it["enabled"]; ok && string(r) != "null" {
			if err := json.Unmarshal(r, &f.Enabled); err != nil {
				return nil, fmt.Errorf("form field %d: enabled must be true or false", i)
			}
		}
		if f.Type == "" {
			f.Type = "text"
		}
		switch f.Type {
		case "text":
			if f.FilePath != "" || f.FileName != "" || f.FileType != "" {
				return nil, fmt.Errorf(`form field %d (%s): fileName, fileType and filePath need type "file"`, i, f.Key)
			}
		case "file":
			switch {
			case f.Value != "" && f.FilePath != "":
				return nil, fmt.Errorf("form field %d (%s): give the file as value (base64) or filePath, not both", i, f.Key)
			case f.FilePath != "":
				if !filepath.IsAbs(f.FilePath) {
					return nil, fmt.Errorf("form field %d (%s): filePath must be an absolute path", i, f.Key)
				}
				if f.FileName == "" {
					f.FileName = filepath.Base(f.FilePath)
				}
			case f.Value != "" && f.Value != "***" && f.Value != f.FileName:
				// value == fileName is what a cURL import leaves until the file
				// is attached again.
				if _, err := base64.StdEncoding.DecodeString(f.Value); err != nil {
					return nil, fmt.Errorf("form field %d (%s): a file's value must be base64 of its bytes (or use filePath)", i, f.Key)
				}
			}
		default:
			return nil, fmt.Errorf(`form field %d (%s): type must be "text" or "file"`, i, f.Key)
		}
		out = append(out, f)
	}
	return out, nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// bodyView decodes a stored body as the app's editor reads it: the form
// field list as an array, plus what the editor would not show.
func bodyView(stored string) map[string]any {
	if strings.TrimSpace(stored) == "" {
		return map[string]any{"type": "none"}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(stored), &m); err != nil {
		return map[string]any{"type": "raw", "content": stored, "uiNote": "body isn't a JSON object; the app shows it as raw text"}
	}
	var ignored []string
	allowed := map[string]bool{}
	for _, k := range bodyKeys {
		allowed[k] = true
	}
	for k := range m {
		if !allowed[k] {
			ignored = append(ignored, k)
			delete(m, k)
		}
	}
	sort.Strings(ignored)
	if m["type"] == "form" {
		if s, ok := m["content"].(string); ok && strings.TrimSpace(s) != "" {
			var fields []map[string]any
			if json.Unmarshal([]byte(s), &fields) == nil {
				for _, f := range fields {
					if f["type"] == "file" {
						if v, ok := f["value"].(string); ok && len(v) > 64 {
							f["value"] = fmt.Sprintf("<base64, %d bytes>", base64.StdEncoding.DecodedLen(len(v)))
						}
					}
				}
				m["content"] = fields
			} else {
				m["uiNote"] = "form content isn't a field list; the app treats it as url-encoded text"
			}
		}
	}
	if len(ignored) > 0 {
		m["ignoredByApp"] = ignored
	}
	return m
}

// withBodyView adds bodyView to a {data: request} reply.
func withBodyView(code int, body string) (int, string) {
	if code >= 300 {
		return code, body
	}
	var env struct {
		Data map[string]any `json:"data"`
	}
	if json.Unmarshal([]byte(body), &env) != nil || env.Data == nil {
		return code, body
	}
	stored, _ := env.Data["body"].(string)
	env.Data["bodyView"] = bodyView(stored)
	b, err := marshalNoEscape(map[string]any{"data": env.Data})
	if err != nil {
		return code, body
	}
	return code, string(b)
}
