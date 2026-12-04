package handlers

// POST /api/requests/:id/run sends a saved request the way the app's Send
// button does: {{variables}} from an environment, {path} params, auth, and
// the body for POST/PUT/PATCH/DELETE. Built for the run_saved_request MCP
// tool, so an agent can run a request without seeing its secrets.
//
// Secrets: an AI agent (MCP) gets secret values used only where it could
// read them anyway — the collection's or the environment's "Show secret
// values to AI agents" setting. Otherwise the run is refused and says which
// setting to turn on. Viewers of an environment never get its secret
// variables. Secret values used are replaced by *** in what comes back, and
// the resolved URL and headers are never echoed.
//
// Not done here (the app does them in the browser): pre-request and test
// scripts, the cookie jar, and auth the app signs itself (digest, AWS, Hawk,
// NTLM) — such a request is refused rather than sent without auth.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"patchman-be/internal/models"
	"patchman-be/internal/services"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// runVarRE mirrors the FE varRefRegex: {{name}} with name of [\w-].
var runVarRE = regexp.MustCompile(`\{\{([\w-]+)\}\}`)

type runRequestInput struct {
	EnvironmentID string            `json:"environmentId"`
	Variables     map[string]string `json:"variables"`
	Timeout       int               `json:"timeout"`
}

type runKV struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Enabled *bool  `json:"enabled"`
}

func (kv runKV) on() bool { return kv.Enabled == nil || *kv.Enabled }

type runAuth struct {
	Type              string `json:"type"`
	Token             string `json:"token"`
	Username          string `json:"username"`
	Password          string `json:"password"`
	Key               string `json:"key"`
	Value             string `json:"value"`
	AddTo             string `json:"addTo"`
	OAuth2AccessToken string `json:"oauth2AccessToken"`
}

type runBody struct {
	Type         string `json:"type"`
	Content      string `json:"content"`
	FormEncoding string `json:"formEncoding"`
	SoapVersion  string `json:"soapVersion"`
	SoapAction   string `json:"soapAction"`
}

// runVars resolves {{name}} references and remembers what it saw.
type runVars struct {
	values  map[string]string
	blocked map[string]string // secret variable name -> why it can't be used
	secrets map[string]bool   // names whose values are secret
	missing map[string]bool
	denied  map[string]bool
	usedSec []string
}

func (v *runVars) sub(s string) string {
	return runVarRE.ReplaceAllStringFunc(s, func(m string) string {
		name := runVarRE.FindStringSubmatch(m)[1]
		if _, ok := v.blocked[name]; ok {
			v.denied[name] = true
			return m
		}
		val, ok := v.values[name]
		if !ok {
			v.missing[name] = true
			return m
		}
		if v.secrets[name] && val != "" {
			v.usedSec = append(v.usedSec, val)
		}
		return val
	})
}

func parseRunKVs(raw string) []runKV {
	var out []runKV
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if json.Unmarshal([]byte(raw), &out) == nil {
		return out
	}
	// Older rows may hold an object map.
	var m map[string]string
	if json.Unmarshal([]byte(raw), &m) == nil {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, runKV{Key: k, Value: m[k]})
		}
	}
	return out
}

func sortedNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, "{{"+k+"}}")
	}
	sort.Strings(out)
	return out
}

func (h *RequestHandler) Run(c *gin.Context) {
	userID := c.GetString("userID")
	var in runRequestInput
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}

	var req models.SavedRequest
	if err := h.db.First(&req, "id = ?", c.Param("id")).Error; err != nil || !canAccessCollection(h.db, req.CollectionID, userID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "Request not found"})
		return
	}
	agent := noteSource(c) == noteSourceMCP

	// Secret values stored in the request itself.
	secretFields, storedSecrets := requestSecretValues(req)
	if agent && len(secretFields) > 0 && !requestShowsSecrets(h.db, req.CollectionID) {
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf(
			"This request stores secret values (%s), and its collection doesn't share secret values with AI agents. Turn on \"Show secret values to AI agents\" on the collection, or move the secret into a secret environment variable of an environment that shares them.",
			strings.Join(secretFields, ", "))})
		return
	}

	vars := &runVars{
		values: map[string]string{}, blocked: map[string]string{}, secrets: map[string]bool{},
		missing: map[string]bool{}, denied: map[string]bool{},
	}
	envName := ""
	if in.EnvironmentID != "" {
		var env models.Environment
		if err := h.db.First(&env, "id = ?", in.EnvironmentID).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Environment not found"})
			return
		}
		role := ResolveEnvironmentRole(h.db, userID, env.ID)
		if role != OwnerRole && role != EditorRole && role != ViewerRole {
			c.JSON(http.StatusNotFound, gin.H{"error": "Environment not found"})
			return
		}
		envName = env.Name
		var list []envVariable
		_ = json.Unmarshal([]byte(env.Variables), &list)
		for _, v := range list {
			if !v.Enabled || v.Key == "" {
				continue
			}
			if v.Secret {
				switch {
				case role == ViewerRole:
					vars.blocked[v.Key] = "you can only view this environment, so its secret variables can't be used"
					continue
				case agent && !env.MCPShowSecrets:
					vars.blocked[v.Key] = "the environment doesn't share secret values with AI agents (turn on \"Show secret values to AI agents\" on it)"
					continue
				}
				vars.secrets[v.Key] = true
			}
			vars.values[v.Key] = v.Value
		}
	}
	for k, v := range in.Variables {
		if _, ok := vars.blocked[k]; ok {
			continue // a caller-supplied value never stands in for a blocked secret
		}
		vars.values[k] = v
		delete(vars.secrets, k)
	}

	pr, refuse := buildRunRequest(req, vars)
	if refuse != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": refuse})
		return
	}
	if len(vars.denied) > 0 {
		names := sortedNames(vars.denied)
		why := ""
		for k := range vars.denied {
			why = vars.blocked[k]
			break
		}
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf("Secret variables %s can't be used: %s.", strings.Join(names, ", "), why)})
		return
	}
	if len(vars.missing) > 0 {
		where := "no environment was given (pass environmentId)"
		if envName != "" {
			where = fmt.Sprintf("they aren't defined in the environment %q", envName)
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Unresolved variables %s: %s. Pass them in variables or pick an environment that defines them.", strings.Join(sortedNames(vars.missing), ", "), where)})
		return
	}
	pr.Timeout = in.Timeout
	if pr.Timeout <= 0 {
		pr.Timeout = 30
	}

	resp, err := services.ExecuteRequestCtx(c.Request.Context(), pr)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": scrubSecrets(err.Error(), append(vars.usedSec, storedSecrets...))})
		return
	}

	h.saveRunHistory(userID, pr, resp)

	secrets := append(vars.usedSec, storedSecrets...)
	headers := make(map[string]string, len(resp.Headers))
	for k, v := range resp.Headers {
		headers[k] = scrubSecrets(v, secrets)
	}
	out := gin.H{
		"statusCode": resp.StatusCode,
		"statusText": resp.StatusText,
		"headers":    headers,
		"duration":   resp.Duration,
		"size":       resp.Size,
		"request":    gin.H{"name": req.Name, "method": pr.Method},
	}
	if resp.BodyBase64 {
		out["bodyBase64"] = true
		out["body"] = resp.Body
	} else {
		out["body"] = scrubSecrets(resp.Body, secrets)
	}
	if envName != "" {
		out["environment"] = envName
	}
	var notes []string
	if strings.TrimSpace(req.PreRequestScript) != "" || strings.TrimSpace(req.TestScript) != "" {
		notes = append(notes, "pre-request and test scripts were not run")
	}
	if len(notes) > 0 {
		out["notes"] = notes
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// buildRunRequest mirrors the app's send (requestStore.sendRequest).
func buildRunRequest(req models.SavedRequest, v *runVars) (*services.ProxyRequest, string) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = "GET"
	}
	pr := &services.ProxyRequest{Method: method, Headers: map[string]string{}, Params: map[string]string{}}

	for _, hd := range parseRunKVs(req.Headers) {
		if hd.on() && hd.Key != "" {
			pr.Headers[v.sub(hd.Key)] = v.sub(hd.Value)
		}
	}
	for _, p := range parseRunKVs(req.Params) {
		if p.on() && p.Key != "" {
			pr.Params[v.sub(p.Key)] = v.sub(p.Value)
		}
	}

	var auth runAuth
	_ = json.Unmarshal([]byte(req.Auth), &auth)
	auth.Token, auth.Username, auth.Password = v.sub(auth.Token), v.sub(auth.Username), v.sub(auth.Password)
	auth.Key, auth.Value = v.sub(auth.Key), v.sub(auth.Value)
	switch auth.Type {
	case "", "none":
	case "bearer":
		if auth.Token != "" {
			pr.Headers["Authorization"] = "Bearer " + auth.Token
		}
	case "basic":
		if auth.Username != "" {
			enc := base64.StdEncoding.EncodeToString([]byte(auth.Username + ":" + auth.Password))
			pr.Headers["Authorization"] = "Basic " + enc
			if auth.Password != "" {
				v.usedSec = append(v.usedSec, enc) // echoed back as sent
			}
		}
	case "apikey":
		if auth.Key != "" {
			if auth.AddTo == "query" {
				pr.Params[auth.Key] = auth.Value
			} else if auth.AddTo == "header" {
				pr.Headers[auth.Key] = auth.Value
			}
		}
	case "oauth2":
		if auth.OAuth2AccessToken != "" {
			pr.Headers["Authorization"] = "Bearer " + auth.OAuth2AccessToken
		}
	default:
		return nil, fmt.Sprintf("This request uses %s auth, which the app signs itself; run it from the app instead.", auth.Type)
	}

	var body runBody
	if strings.TrimSpace(req.Body) != "" && json.Unmarshal([]byte(req.Body), &body) != nil {
		body = runBody{Type: "raw", Content: req.Body}
	}
	hasHeader := func(name string) bool {
		for k := range pr.Headers {
			if strings.EqualFold(k, name) {
				return true
			}
		}
		return false
	}
	if body.Type != "" && body.Type != "none" && (method == "POST" || method == "PUT" || method == "PATCH" || method == "DELETE") {
		rb := &services.RequestBody{Type: body.Type}
		switch body.Type {
		case "form":
			var fields []services.FormField
			if json.Unmarshal([]byte(body.Content), &fields) == nil {
				hasFile := false
				for i := range fields {
					fields[i].Key = v.sub(fields[i].Key)
					if fields[i].Type == "file" {
						if fields[i].Enabled {
							hasFile = true
						}
					} else {
						fields[i].Value = v.sub(fields[i].Value)
					}
				}
				rb.FormFields = fields
				if hasFile || body.FormEncoding == "multipart" {
					rb.FormEncoding = "multipart"
				} else {
					rb.FormEncoding = "urlencoded"
				}
			} else {
				rb.Content = v.sub(body.Content) // legacy url-encoded text
			}
		case "soap":
			rb.Content = v.sub(body.Content)
			action := strings.TrimSpace(body.SoapAction)
			if !hasHeader("content-type") {
				if body.SoapVersion == "1.2" {
					ct := "application/soap+xml; charset=utf-8"
					if action != "" {
						ct += fmt.Sprintf(`; action="%s"`, action)
					}
					pr.Headers["Content-Type"] = ct
				} else {
					pr.Headers["Content-Type"] = "text/xml; charset=utf-8"
				}
			}
			if body.SoapVersion != "1.2" && !hasHeader("soapaction") {
				pr.Headers["SOAPAction"] = fmt.Sprintf(`"%s"`, action)
			}
		default:
			rb.Content = v.sub(body.Content)
		}
		pr.Body = rb
	}

	u := v.sub(req.URL)
	for _, pp := range parseRunKVs(req.PathParams) {
		if pp.on() && pp.Key != "" && pp.Value != "" {
			u = strings.ReplaceAll(u, "{"+pp.Key+"}", v.sub(pp.Value))
		}
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	pr.URL = u
	return pr, ""
}

// scrubSecrets replaces every secret value in s with ***.
func scrubSecrets(s string, secrets []string) string {
	for _, sec := range secrets {
		if len(sec) >= 4 { // a 1–3 character value would mangle ordinary text
			s = strings.ReplaceAll(s, sec, secretMask)
		}
	}
	return s
}

func (h *RequestHandler) saveRunHistory(userID string, pr *services.ProxyRequest, resp *services.ProxyResponse) {
	if userID == "" {
		return
	}
	// History keeps what the app's own send keeps, minus header values that
	// may hold secrets.
	hdrs := map[string]string{}
	for k, v := range pr.Headers {
		if isSecretKey(k) {
			v = secretMask
		}
		hdrs[k] = v
	}
	reqHeaders, _ := json.Marshal(hdrs)
	respHeaders, _ := json.Marshal(resp.Headers)
	reqBody := ""
	if pr.Body != nil {
		reqBody = pr.Body.Content
	}
	h.db.Create(&models.History{
		ID:              uuid.New().String(),
		UserID:          userID,
		Method:          pr.Method,
		URL:             pr.URL,
		StatusCode:      resp.StatusCode,
		Duration:        resp.Duration,
		RequestHeaders:  string(reqHeaders),
		RequestBody:     reqBody,
		ResponseHeaders: string(respHeaders),
		ResponseBody:    resp.Body,
		ResponseSize:    resp.Size,
	})
}
