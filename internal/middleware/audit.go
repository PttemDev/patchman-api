package middleware

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"patchman-be/internal/models"
)

// routeResource maps URL path segments to human-readable resource names.
var routeResource = map[string]string{
	"collections":  "collection",
	"requests":     "request",
	"environments": "environment",
	"test-cases":   "test_case",
	"test-plans":   "test_plan",
	"test-runs":    "test_run",
	"test-folders": "test_folder",
	"requirements": "requirement",
	"defects":      "defect",
	"mock-servers": "mock_server",
	"mock-routes":  "mock_route",
	"shared-steps": "shared_step",
	"cookies":      "cookie",
	"load-tests":   "load_test",
	"workspaces":   "workspace",
	"comments":     "comment",
	"import":       "import",
	"runner":       "runner",
	"proxy":        "proxy",
	"history":      "history",
	// New surface from the Teams + Public Sharing RFC. Visibility
	// flips and grant CRUD are sub-resources of collection/environment
	// — keeping their own names so audit filters can distinguish e.g.
	// "made public" from "renamed".
	"teams":      "team",
	"visibility": "visibility",
	"grants":     "grant",
	// DB Query Tool (RFC v1.13). Sub-actions (execute / cancel / test /
	// reveal-password / refresh-schema) get their own action verbs via
	// routeActionOverride below so audit reads "executed db_query"
	// instead of the noisy "created unknown" fallback.
	"db-connections":   "db_connection",
	"db-query":         "db_query",
	"saved-db-queries": "saved_db_query",
	// Redis tool. Connection CRUD + key/command ops audited under their
	// own resource names so audit filters can distinguish them.
	"redis-connections": "redis_connection",
	"redis":             "redis",
	// Elasticsearch tool. Connection CRUD + cluster/index/request ops
	// audited under their own resource names.
	"es-connections": "es_connection",
	"es":             "es",
	// Kubernetes tool (read-only explorer). Connection CRUD + read-only
	// cluster ops audited under their own resource names.
	"k8s-connections": "k8s_connection",
	// Jira connection CRUD / test / grants (reads are GETs, audited in
	// jira_activity_history instead).
	"jira-connections": "jira_connection",
	"k8s":              "k8s",
	// Git tools (v1). Unlike the other tools, git nests its sub-resources
	// under /git (e.g. /git/connections/:id, /git/repos/:repoId), so the
	// nested "connections"/"repos" segments (git-only) map too — this lets
	// parseRoute read the real id after them instead of the sub-resource word.
	"git":         "git",
	"connections": "git_connection",
	"repos":       "git_repo",
}

// methodAction maps HTTP methods to action verbs.
var methodAction = map[string]string{
	"POST":   "created",
	"PUT":    "updated",
	"PATCH":  "updated",
	"DELETE": "deleted",
}

// routeActionOverride matches a path suffix to a more specific action
// verb. Iteration order is irrelevant — only one suffix can match per
// request because we test against the last segment.
var routeActionOverride = map[string]string{
	"execute":         "executed",
	"cancel":          "cancelled",
	"test":            "tested",
	"reveal-password": "revealed_password",
	"reveal-secret":   "revealed_secret",
	"refresh-schema":  "refreshed_schema",
	"schema":          "fetched_schema",
}

// historyKey is the gin context key a handler sets (via LinkHistory) when it
// wrote a per-tool history row for this request, so the audit row can point
// at it exactly instead of being matched by time later.
const historyKey = "auditHistoryRef"

type historyRef struct{ kind, id string }

// LinkHistory records that this request wrote history row id in the
// per-tool history table kind (e.g. "db_query", "es"). The audit middleware
// runs after the handler and stores the pair on the audit row.
func LinkHistory(c *gin.Context, kind, id string) {
	if c == nil || kind == "" || id == "" {
		return
	}
	c.Set(historyKey, historyRef{kind, id})
}

// AuditLog is a gin middleware that records mutating API calls
// (POST/PUT/PATCH/DELETE) into the audit_logs table. (activity_feeds was a
// poorer copy of the same row and is no longer written.)
// It runs AFTER the handler, so it can read the HTTP status code and only
// log successful operations (2xx).
func AuditLog(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Only log mutating methods
		method := c.Request.Method
		if method == "GET" || method == "HEAD" || method == "OPTIONS" {
			c.Next()
			return
		}

		// Let the handler run first
		c.Next()

		// Only log successful responses
		status := c.Writer.Status()
		if status < 200 || status >= 300 {
			return
		}

		userID := c.GetString("userID")
		if userID == "" {
			return
		}

		action, ok := methodAction[method]
		if !ok {
			action = strings.ToLower(method)
		}

		resource, resourceID := parseRoute(c.Request.URL.Path)
		if resource == "unknown" {
			resource, resourceID = resourceFromTemplate(c.FullPath(), c.Params, resourceID)
		}

		// Sub-verb endpoints (POST /db-query/execute, POST /…/test, …)
		// deserve a more specific action than the generic "created" the
		// HTTP method would imply. The override table maps the last
		// non-id segment to its real verb.
		segments := strings.Split(strings.TrimPrefix(c.Request.URL.Path, "/api/"), "/")
		if len(segments) > 0 {
			last := segments[len(segments)-1]
			if override, has := routeActionOverride[last]; has {
				action = override
			}
		}

		now := time.Now()
		id := uuid.New().String()

		auditLog := models.AuditLog{
			ID:         id,
			UserID:     userID,
			Action:     action,
			Resource:   resource,
			ResourceID: resourceID,
			Details:    method + " " + c.Request.URL.Path,
			IPAddress:  c.ClientIP(),
			UserAgent:  c.Request.UserAgent(),
			CreatedAt:  now,
		}
		if v, ok := c.Get(historyKey); ok {
			if ref, ok := v.(historyRef); ok {
				auditLog.HistoryKind, auditLog.HistoryID = ref.kind, ref.id
			}
		}

		// Fire-and-forget: don't block the response
		go func() { db.Create(&auditLog) }()
	}
}

// resourceFromTemplate names the resource of a route the routeResource table
// does not know, from gin's route template (/api/kafka-connections/:id/test →
// "kafka_connection"), so no audit row says "unknown". The id is the first
// path parameter when parseRoute found none.
func resourceFromTemplate(tpl string, params gin.Params, id string) (string, string) {
	tpl = strings.TrimPrefix(tpl, "/api/")
	for _, seg := range strings.Split(tpl, "/") {
		if seg == "" || seg[0] == ':' || seg[0] == '*' {
			continue
		}
		// resource_id is varchar(36): a longer first param (a project path,
		// object key, pod name) would make the insert fail and the row vanish.
		if id == "" && len(params) > 0 && len(params[0].Value) <= 36 {
			id = params[0].Value
		}
		return singular(strings.ReplaceAll(seg, "-", "_")), id
	}
	return "api", id
}

// singular trims a plain English plural ("notes" → "note",
// "kafka_connections" → "kafka_connection", "branches" → "branch").
// Short names (fs, ws, es, s3) and words ending in ss/us stay as they are.
func singular(s string) string {
	switch {
	case len(s) <= 3:
		return s
	case strings.HasSuffix(s, "ies"):
		return s[:len(s)-3] + "y"
	case strings.HasSuffix(s, "ches"), strings.HasSuffix(s, "shes"), strings.HasSuffix(s, "sses"), strings.HasSuffix(s, "xes"):
		return s[:len(s)-2]
	case strings.HasSuffix(s, "s") && !strings.HasSuffix(s, "ss") && !strings.HasSuffix(s, "us"):
		return s[:len(s)-1]
	}
	return s
}

// parseRoute extracts a resource name and optional resource ID from an API path.
// Example: /api/collections/abc-123 → ("collection", "abc-123")
func parseRoute(path string) (string, string) {
	// Strip /api/ prefix
	path = strings.TrimPrefix(path, "/api/")
	segments := strings.Split(path, "/")

	resource := "unknown"
	resourceID := ""

	for i, seg := range segments {
		if mapped, ok := routeResource[seg]; ok {
			resource = mapped
			// Next segment is likely the ID
			if i+1 < len(segments) {
				candidate := segments[i+1]
				// Skip if next segment is another known route keyword
				if _, isRoute := routeResource[candidate]; !isRoute {
					resourceID = candidate
				}
			}
		}
	}

	return resource, resourceID
}
