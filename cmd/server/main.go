package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"patchman-be/internal/apicontract"
	"patchman-be/internal/apm"
	"patchman-be/internal/cleanup"
	"patchman-be/internal/config"
	"patchman-be/internal/database"
	"patchman-be/internal/dbquery"
	"patchman-be/internal/errorreport"
	"patchman-be/internal/esquery"
	"patchman-be/internal/forwarder"
	"patchman-be/internal/gcp"
	"patchman-be/internal/grafanaquery"
	"patchman-be/internal/graylogquery"
	"patchman-be/internal/handlers"
	"patchman-be/internal/k8sclient"
	"patchman-be/internal/kafkaquery"
	patchmcp "patchman-be/internal/mcp"
	"patchman-be/internal/mcpdisco"
	"patchman-be/internal/mcpscope"
	"patchman-be/internal/middleware"
	"patchman-be/internal/models"
	pluginapi "patchman-be/internal/plugins/api"
	"patchman-be/internal/plugins/pkgsig"
	"patchman-be/internal/rabbitquery"
	"patchman-be/internal/realtime"
	"patchman-be/internal/redisquery"
	"patchman-be/internal/s3client"
	"patchman-be/internal/services"
	"patchman-be/internal/sessions"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
)

// buildVersion is stamped via -ldflags "-X main.buildVersion=<v>" at build
// time (fe/scripts/build-sidecar.mjs reads it from tauri.conf.json). It is
// written into the discovery file for diagnostics only.
var buildVersion = "dev"

// mcpUserCtxKey carries the authenticated MCP user id from the transport
// auth shim into the MCP server factory.
type mcpUserCtxKey struct{}

// mcpScopesCtxKey carries the token's persisted scope list (nil = all tool
// groups) alongside the user id, so the factory can restrict the tool surface.
type mcpScopesCtxKey struct{}

// mcpAgentCtxKey carries the connected agent's name (see mcpInitializeClient).
type mcpAgentCtxKey struct{}

// mcpProjectCtxKey carries the project the agent works in (bridge header).
type mcpProjectCtxKey struct{}

// mcpInitCtxKey marks the initialize request (instructions go out only then).
type mcpInitCtxKey struct{}

// mcpInitializeClient reads the client's name from an MCP initialize request
// ({"method":"initialize","params":{"clientInfo":{…}}}) without consuming the
// body the MCP handler still has to read.
func mcpInitializeClient(c *gin.Context) (string, bool) {
	if c.Request.Method != http.MethodPost || c.Request.Body == nil {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil || !bytes.Contains(raw, []byte(`"initialize"`)) {
		return "", false
	}
	var msg struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name  string `json:"name"`
				Title string `json:"title"`
			} `json:"clientInfo"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Method != "initialize" {
		return "", false
	}
	name := patchmcp.AgentName(msg.Params.ClientInfo.Name, msg.Params.ClientInfo.Title)
	return name, name != ""
}

// parseBearer pulls the token out of an "Authorization: Bearer <token>"
// header, returning "" when absent or malformed.
func parseBearer(h string) string {
	parts := strings.SplitN(h, " ", 2)
	if len(parts) == 2 && strings.EqualFold(parts[0], "bearer") {
		return strings.TrimSpace(parts[1])
	}
	return ""
}

func main() {
	cfg := config.Load()

	db, err := database.Init(cfg.DBDriver, cfg.DSN(), cfg.DefaultAdminEmail)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}

	// Local MCP discovery (embedded desktop only). localToken is the stable
	// pmcp_ plaintext written into the discovery file so the stdio bridge can
	// authenticate; bridgePath is the staged ~/.patchman/bin/patchman-mcp the
	// FE surfaces in the Claude Desktop config snippet. Both stay empty on the
	// hosted server, and both provisioning steps are non-fatal so a failure
	// never blocks boot.
	var localToken string
	var bridgePath string
	if cfg.IsEmbedded() {
		// Form file fields may point at a file on this computer (desktop only).
		services.LocalFilesEnabled = true
		if err := ensureLocalUser(db); err != nil {
			log.Fatalf("Failed to bootstrap local user: %v", err)
		}
		if t, err := ensureLocalMCPToken(db, cfg.DBPath); err != nil {
			log.Printf("mcp: could not provision local token: %v", err)
		} else {
			localToken = t
		}
		if p, err := mcpdisco.EnsureStableBridge(); err != nil {
			log.Printf("mcp: could not stage local bridge binary: %v", err)
		} else {
			bridgePath = p
		}
	}

	// Upstream forwarder: only active in embedded mode when both
	// --forward-target and --forward-token are provided. On the remote BE
	// (non-embedded) this stays a no-op so the handlers below can be wired
	// unconditionally without a mode check.
	fwd := forwarder.New(cfg.ForwardTarget, cfg.ForwardToken)
	if cfg.ForwardEnabled() {
		log.Printf("Upstream forwarding enabled → %s", cfg.ForwardTarget)
	}

	// Background cleanup: purge high-growth table rows older than 30 days.
	// In embedded mode this is still useful — keeps the SQLite file trim.
	cleanup.Start(db, 30*24*time.Hour)

	// Realtime (WebSocket live sync). Init the hub first so the handler
	// can register clients; start the Postgres LISTEN goroutine only in
	// hosted (multi-pod) mode. In embedded SQLite there's exactly one
	// process, so Notify broadcasts locally without a NOTIFY round-trip.
	realtime.Init()
	if cfg.DBDriver == database.DriverPostgres {
		realtime.StartListener(cfg.DSN())
	}

	// Crash-report → Slack reporter. Constructed once at boot; an empty
	// webhook URL turns it into a silent noop so the FE still gets a
	// clean 204 from /api/errors/report.
	errReporter := errorreport.New(cfg.SlackErrorWebhookURL)
	if cfg.SlackErrorWebhookURL == "" {
		log.Printf("Crash reporting disabled: set SLACK_ERROR_WEBHOOK_URL to enable")
	}

	// Desktop sidecar: no gin debug output. Its route listing alone is ~65 KB
	// written to stdout before the port is bound, and the desktop shell reads
	// that pipe — 1.58.0 crossed the 64 KiB pipe buffer and hung boot. The
	// shell now drains the pipe too; this keeps the pre-listen output small.
	if cfg.IsEmbedded() {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.Default()

	// CORS. A hosted BE serves browsers on any origin (JWT-protected). The
	// embedded desktop BE only answers its own webview (plus an explicit dev
	// origin) — except /mock/*, which external apps under development call.
	corsCfg := cors.Config{
		AllowAllOrigins: true,
		AllowMethods:    []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"},
		// X-Act-As-User is required for the admin "Manage as user" mode —
		// without it on this allowlist the browser's CORS preflight
		// rejects the actual request and the FE sees a status=0 network
		// error on every impersonated call. Local dev didn't catch this
		// because Vite proxies /api as same-origin and skips CORS.
		// X-Local-Token carries the desktop launch token (embedded gate).
		AllowHeaders: []string{"Origin", "Content-Type", "Accept", "Authorization", "X-Requested-With", "X-Act-As-User", "X-Client-Id", "X-Client-Version", middleware.LocalTokenHeader},
		// X-Refreshed-Token lets the FE read the slid-forward session token
		// off any response (sliding-session refresh); without exposing it,
		// browser JS can't see the header cross-origin.
		ExposeHeaders:    []string{"Content-Length", "Content-Type", middleware.RefreshedTokenHeader},
		AllowCredentials: false,
		MaxAge:           86400,
	}
	if cfg.IsEmbedded() {
		// Launch token + extra origins come from the desktop shell's env and
		// are dropped from the environment right away so shells / plugins
		// this process spawns don't inherit them.
		launchToken := os.Getenv("PATCHMAN_LAUNCH_TOKEN")
		extraOrigins := strings.Split(os.Getenv("PATCHMAN_ALLOWED_ORIGINS"), ",")
		embeddedOrigins = extraOrigins
		_ = os.Unsetenv("PATCHMAN_LAUNCH_TOKEN")
		_ = os.Unsetenv("PATCHMAN_ALLOWED_ORIGINS")
		if launchToken == "" {
			log.Printf("embedded: PATCHMAN_LAUNCH_TOKEN not set — only health, MCP and mock routes are served")
		}
		openCORS := cors.New(corsCfg)
		strict := corsCfg
		strict.AllowAllOrigins = false
		strict.AllowOriginFunc = middleware.EmbeddedOriginAllowed(extraOrigins)
		strictCORS := cors.New(strict)
		r.Use(func(c *gin.Context) {
			if strings.HasPrefix(c.Request.URL.Path, "/mock/") {
				openCORS(c)
				return
			}
			strictCORS(c)
		})
		controlToken := os.Getenv("PATCHMAN_CONTROL_TOKEN")
		startLocked := os.Getenv("PATCHMAN_START_LOCKED") == "1"
		_ = os.Unsetenv("PATCHMAN_CONTROL_TOKEN")
		_ = os.Unsetenv("PATCHMAN_START_LOCKED")
		// No shell (dev recipe): no lock state to enforce.
		var localSec *middleware.LocalSecurity
		if controlToken != "" {
			localSec = middleware.NewLocalSecurity(controlToken, startLocked)
			r.POST(middleware.LocalSecurityPath, localSec.Handler)
		}
		r.Use(middleware.LocalGate(launchToken, localSec))
	} else {
		r.Use(cors.New(corsCfg))
	}

	// Health probes (no auth)
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})
	r.GET("/readyz", func(c *gin.Context) {
		sqlDB, err := db.DB()
		if err != nil {
			c.JSON(503, gin.H{"status": "error", "reason": "db connection lost"})
			return
		}
		if err := sqlDB.Ping(); err != nil {
			c.JSON(503, gin.H{"status": "error", "reason": "db ping failed"})
			return
		}
		c.JSON(200, gin.H{"status": "ok"})
	})

	// Pick auth middleware. In embedded mode we bypass JWT entirely and pin
	// all writes to the synthetic local user.
	authMW := middleware.JWTAuth(cfg.JWTSecret, cfg.SessionTTL)
	if cfg.IsEmbedded() {
		authMW = middleware.LocalUserAuth()
	} else {
		// Revocable device sessions (DESKTOP_SECURITY_RFC L8).
		sessions.Default = sessions.New(db, cfg.SessionIdleTTL)
		// Nameless 192.0.2.1 rows MCP tool calls used to open (one per call).
		if n, err := sessions.PurgeInProcess(db); err != nil {
			log.Printf("[sessions] purge in-process device sessions failed: %v", err)
		} else if n > 0 {
			log.Printf("[sessions] purged %d in-process device sessions", n)
		}
	}
	sessionH := handlers.NewSessionHandler(db)

	// Auth handlers (no middleware)
	authHandler := handlers.NewAuthHandler(db, cfg, cfg.JWTSecret)
	authGroup := r.Group("/api/auth")
	{
		authGroup.POST("/register", authHandler.Register)
		authGroup.POST("/login", authHandler.Login)
		authGroup.GET("/me", authMW, authHandler.Me)
		authGroup.GET("/sessions", authMW, sessionH.List)
		authGroup.DELETE("/sessions/:id", authMW, sessionH.Revoke)
		authGroup.POST("/sessions/revoke-others", authMW, sessionH.RevokeOthers)
		authGroup.POST("/logout", authMW, sessionH.Logout)
		// SSO sign-in (OAuth-via-third-party). Public — these endpoints
		// run BEFORE the user has a JWT.
		ssoH := handlers.NewSSOHandler(db, cfg, cfg.JWTSecret)
		authGroup.POST("/sso/start", ssoH.Start)
		authGroup.POST("/sso/callback", ssoH.Callback)
		authGroup.GET("/methods", ssoH.Methods)
	}

	// Public proxy routes (no auth) — used by anonymous/offline clients to bypass CORS
	publicProxyHandler := handlers.NewProxyHandler(db).WithForwarder(fwd)
	publicCORSProxyHandler := handlers.NewCORSProxyHandler()
	r.POST("/api/public/proxy/send", publicProxyHandler.Send)
	r.POST("/api/public/cors-proxy", publicCORSProxyHandler.Proxy)
	// CR + QA Hub GitLab webhook (per-link secret, no session).
	qaWebhookH := handlers.NewQAWebhookHandler(db)
	r.POST("/api/public/qa/webhooks/gitlab/:linkId", qaWebhookH.GitLab)

	// No-account whiteboard links (no auth) — anyone with the token can view,
	// and edit if the link's role is 'editor'. Gated entirely by the token.
	wbShareH := handlers.NewWhiteboardSharingHandler(db)
	r.GET("/api/public/whiteboards/:token", wbShareH.PublicGet)
	r.PATCH("/api/public/whiteboards/:token", wbShareH.PublicUpdate)
	// A folder link opens the boards inside it (any depth) by id.
	r.GET("/api/public/whiteboards/:token/boards/:boardId", wbShareH.PublicGetBoard)
	r.PATCH("/api/public/whiteboards/:token/boards/:boardId", wbShareH.PublicUpdateBoard)

	// Real-time collaboration WS (mounted WITHOUT authMW: it authenticates per
	// connection via ?token=<jwt> or ?link=<share token>, so anonymous editor
	// links can collaborate). Resource-scoped rooms, not the user-keyed hub.
	wbCollabH := handlers.NewWhiteboardCollabHandler(db, cfg.JWTSecret, cfg.IsEmbedded(), cfg.RealtimeAllowedOrigins)
	r.GET("/api/whiteboards/:id/collab", wbCollabH.Connect)

	// Admin endpoints — registered first so the impersonation middleware
	// added below to /api can't accidentally swap the userID before
	// RequireAdmin gets to look at it.
	errReportH := handlers.NewErrorReportHandler(db, errReporter)
	if !cfg.IsEmbedded() {
		adminGroup := r.Group("/api/admin")
		adminGroup.Use(authMW)
		adminGroup.Use(middleware.RequireAdmin(db))
		adminH := handlers.NewAdminHandler(db, cfg)
		adminGroup.GET("/users", adminH.ListUsers)
		// Per-user usage (per-tool counts + last use), fetched when the
		// admin expands a user's row. Metadata only, no content.
		adminGroup.GET("/users/:id/usage", adminH.UserUsage)
		adminGroup.PUT("/users/:id/role", adminH.SetRole)
		adminGroup.PUT("/users/:id/password", adminH.ResetPassword)
		adminGroup.GET("/users/:id/sessions", sessionH.AdminList)
		adminGroup.POST("/users/:id/sessions/revoke", sessionH.AdminRevokeAll)
		adminGroup.GET("/stats", adminH.Stats)
		// Collection ownership transfer (RFC Q8 — used when a user leaves
		// and someone else needs to take over their public/shared rows).
		adminGroup.PUT("/collections/:id/owner", adminH.ReassignCollection)
		// Crash-report admin surface: read/write toggles + send a test
		// payload to the configured Slack webhook.
		adminGroup.GET("/error-reporting/config", errReportH.GetConfig)
		adminGroup.PATCH("/error-reporting/config", errReportH.PatchConfig)
		adminGroup.POST("/error-reporting/test", errReportH.Test)
	}

	// Protected routes
	api := r.Group("/api")
	api.Use(authMW)
	// AuditLog writes are noisy and pointless for a single local user. Skip
	// them in embedded mode to keep the SQLite file small.
	if !cfg.IsEmbedded() {
		api.Use(middleware.AuditLog(db))
	}
	// "Manage as user" mode — admins can swap their effective userID via
	// the X-Act-As-User header so the regular CRUD endpoints operate on
	// a target user's data without dual handlers. Skip in embedded mode
	// where there's only one user.
	if !cfg.IsEmbedded() {
		api.Use(middleware.ActAsUser(db))
	}

	// User search
	api.GET("/users/search", authHandler.SearchUsers)
	api.GET("/users/lookup", authHandler.LookupUsers)

	// Excalidraw whiteboards — per-user scene CRUD (no secrets, no cipher).
	wbH := handlers.NewWhiteboardHandler(db)
	api.GET("/whiteboards", wbH.List)
	api.GET("/whiteboards/shared", wbH.ListShared)
	api.POST("/whiteboards", wbH.Create)
	api.GET("/whiteboards/:id", wbH.Get)
	api.PATCH("/whiteboards/:id", wbH.Update)
	api.DELETE("/whiteboards/:id", wbH.Delete)
	// Queued AI/MCP diagrams: draw_on_whiteboard enqueues, the open FE drains.
	api.POST("/whiteboards/:id/diagrams", wbH.EnqueueDiagram)
	api.POST("/whiteboards/:id/diagrams/drain", wbH.DrainDiagrams)
	// Sharing: visibility + user/team/everyone grants + no-account links.
	api.PATCH("/whiteboards/:id/visibility", wbShareH.SetVisibility)
	api.GET("/whiteboards/:id/grants", wbShareH.ListGrants)
	api.POST("/whiteboards/:id/grants", wbShareH.AddGrant)
	api.DELETE("/whiteboards/:id/grants/:grantId", wbShareH.DeleteGrant)
	api.GET("/whiteboards/:id/links", wbShareH.ListLinks)
	api.POST("/whiteboards/:id/links", wbShareH.CreateLink)
	api.DELETE("/whiteboards/:id/links/:linkId", wbShareH.RevokeLink)

	// Notes knowledge base — markdown pages in a shareable tree, history,
	// images, full-text search. See notes plan (NOTES).
	noteH := handlers.NewNoteHandler(db)
	noteH.StartCardWorkers()
	noteShareH := handlers.NewNoteSharingHandler(db)
	api.GET("/notes", noteH.List)
	api.GET("/notes/shared", noteH.ListShared)
	api.GET("/notes/search", noteH.Search)
	api.POST("/notes", noteH.Create)
	api.GET("/notes/attachments/:attId", noteH.GetAttachment)
	api.GET("/notes/:id", noteH.Get)
	api.PATCH("/notes/:id", noteH.Update)
	api.DELETE("/notes/:id", noteH.Delete)
	api.POST("/notes/:id/append", noteH.Append)
	api.GET("/notes/:id/revisions", noteH.Revisions)
	api.GET("/notes/:id/revisions/:revId", noteH.Revision)
	api.POST("/notes/:id/revisions/:revId/restore", noteH.Restore)
	api.GET("/notes/:id/backlinks", noteH.Backlinks)
	// Claude Memory: knowledge cards, typed links, recall / remember.
	api.GET("/notes/recall", noteH.Recall)
	api.POST("/notes/remember", noteH.Remember)
	api.POST("/notes/forget", noteH.Forget)
	api.GET("/notes/inbox/:id", noteH.InboxStatus)
	api.GET("/notes/links/by-uri", noteH.LinksByURI)
	api.GET("/notes/memory", noteH.MemoryOverview)
	api.GET("/notes/memory/graph", noteH.MemoryGraph)
	api.PUT("/notes/memory/settings", noteH.UpdateMemorySettings)
	api.GET("/notes/suggestions", noteH.Suggestions)
	api.POST("/notes/suggestions/:id/accept", noteH.AcceptSuggestion)
	api.POST("/notes/suggestions/:id/reject", noteH.RejectSuggestion)
	api.GET("/notes/:id/links", noteH.Links)
	api.POST("/notes/:id/links", noteH.AddLink)
	api.DELETE("/notes/:id/links", noteH.DeleteLink)
	api.POST("/notes/:id/attachments", noteH.UploadAttachment)
	api.PATCH("/notes/:id/visibility", noteShareH.SetVisibility)
	api.GET("/notes/:id/grants", noteShareH.ListGrants)
	api.POST("/notes/:id/grants", noteShareH.AddGrant)
	api.DELETE("/notes/:id/grants/:grantId", noteShareH.DeleteGrant)

	// Crash report ingest. Always returns 204 — the FE doesn't need to
	// distinguish "Slack accepted" from "toggle off" from "deduped".
	api.POST("/errors/report", errReportH.Report)

	// Access debug — surfaces the resolver's intermediate hits for the
	// signed-in user against a given collection/environment. Lets us
	// trace unexpected 403s without poking the DB by hand.
	accessDebugH := handlers.NewAccessDebugHandler(db)
	api.GET("/debug/role/collection/:id", accessDebugH.Collection)
	api.GET("/debug/role/environment/:id", accessDebugH.Environment)

	// Collections
	collectionHandler := handlers.NewCollectionHandler(db)
	api.GET("/collections", collectionHandler.List)
	api.POST("/collections", collectionHandler.Create)
	api.PUT("/collections/:id", collectionHandler.Update)
	api.DELETE("/collections/:id", collectionHandler.Delete)
	api.GET("/collections/:id/requests", collectionHandler.ListRequests)
	api.GET("/collections/:id/export", collectionHandler.Export)
	api.POST("/collections/import", collectionHandler.Import)
	api.POST("/collections/:id/sync", collectionHandler.Sync)

	// Import (Swagger/OpenAPI)
	importHandler := handlers.NewImportHandler(db)
	api.POST("/import/swagger", importHandler.ImportSwagger)
	// Import (WSDL / SOAP) — creates one SavedRequest per WSDL operation
	// with a shallow SOAP envelope skeleton. Mirrors the swagger importer.
	api.POST("/import/wsdl", importHandler.ImportWSDL)
	// Resolve a docs URL (Scalar / Swagger UI / Redoc / direct JSON) to
	// the underlying spec. Server-side because the browser would hit CORS
	// reading most third-party docs pages.
	specResolver := handlers.NewSpecResolverHandler()
	api.POST("/import/resolve-spec", specResolver.Resolve)

	// Requests
	requestHandler := handlers.NewRequestHandler(db)
	api.POST("/requests", requestHandler.Create)
	api.GET("/requests/:id", requestHandler.Get)
	api.POST("/requests/:id/run", requestHandler.Run)
	api.PUT("/requests/:id", requestHandler.Update)
	api.DELETE("/requests/:id", requestHandler.Delete)

	// Proxy
	proxyHandler := handlers.NewProxyHandler(db).WithForwarder(fwd)
	api.POST("/proxy/send", proxyHandler.Send)

	// Environments
	envHandler := handlers.NewEnvironmentHandler(db)
	api.GET("/environments", envHandler.List)
	api.POST("/environments", envHandler.Create)
	api.PUT("/environments/:id", envHandler.Update)
	api.DELETE("/environments/:id", envHandler.Delete)
	api.PUT("/environments/:id/activate", envHandler.Activate)
	api.POST("/environments/import", envHandler.Import)
	api.GET("/environments/:id/export", envHandler.Export)
	// Bulk multi-format export — supersedes the single-id GET above
	// for new clients. Accepts ids or workspaceId scope, format, and
	// secrets policy in the body.
	api.POST("/environments/export", envHandler.BulkExport)
	// Sharing — mirrors the collection-share workflow.
	// Legacy env share-code endpoints (CreateShare / JoinByToken /
	// ListCollaborators / RemoveCollaborator / LeaveShare / RevokeShare)
	// removed in 1.16 — env sharing is now public visibility + grants
	// only. Existing collaborator rows were migrated to public grants
	// at boot (see database.migrateEnvironmentSharesToPublicGrants);
	// the handler code lives on for now in case we need to restore the
	// surface, but no routes are registered. New share flow lives on
	// /api/environments/:id/visibility + /api/environments/:id/grants.
	// Per-variable secret reveal — Viewer-side opt-in for masked
	// values. Editors/Owners get raw values through List anyway.
	api.GET("/environments/:id/variables/:key/reveal", envHandler.RevealSecret)

	// History
	historyHandler := handlers.NewHistoryHandler(db)
	api.GET("/history", historyHandler.List)
	api.DELETE("/history/:id", historyHandler.Delete)
	api.DELETE("/history", historyHandler.ClearAll)

	// Saved responses — request/response pairs kept under a collection.
	savedRespH := handlers.NewSavedResponseHandler(db)
	api.GET("/saved-responses", savedRespH.List)
	api.POST("/saved-responses", savedRespH.Create)
	api.GET("/saved-responses/:id", savedRespH.Get)
	api.PATCH("/saved-responses/:id", savedRespH.Rename)
	api.DELETE("/saved-responses/:id", savedRespH.Delete)

	// Code Generation
	codegenHandler := handlers.NewCodegenHandler()
	api.POST("/codegen", codegenHandler.Generate)

	// DNS Toolkit (Dev Tools) — stateless stdlib resolver front-end. No DB,
	// no cipher; registered with the plain utility handlers so it works on
	// every BE (embedded + remote) regardless of cipher configuration.
	dnsHandler := handlers.NewDNSHandler()
	api.POST("/devtools/dns", dnsHandler.Lookup)

	// Web Audit (Dev Tools) — browser-less SEO / web-quality checker. Fetches a
	// URL, parses the HTML, best-effort probes robots.txt + sitemap.xml, and
	// returns a categorized issue checklist. Stateless like the DNS handler.
	webAuditHandler := handlers.NewWebAuditHandler()
	api.POST("/devtools/web-audit", webAuditHandler.Audit)

	// Mock Servers
	mockHandler := handlers.NewMockHandler(db)
	api.GET("/mock-servers", mockHandler.ListServers)
	api.POST("/mock-servers", mockHandler.CreateServer)
	api.PUT("/mock-servers/:id", mockHandler.UpdateServer)
	api.DELETE("/mock-servers/:id", mockHandler.DeleteServer)
	api.GET("/mock-servers/:id/routes", mockHandler.ListRoutes)
	api.POST("/mock-servers/:id/routes", mockHandler.CreateRoute)
	api.PUT("/mock-routes/:id", mockHandler.UpdateRoute)
	api.DELETE("/mock-routes/:id", mockHandler.DeleteRoute)

	// Test Cases
	testCaseHandler := handlers.NewTestCaseHandler(db)
	api.GET("/test-cases", testCaseHandler.List)
	api.POST("/test-cases", testCaseHandler.Create)
	api.GET("/test-cases/:id", testCaseHandler.Get)
	api.PUT("/test-cases/:id", testCaseHandler.Update)
	api.DELETE("/test-cases/:id", testCaseHandler.Delete)

	// Test-case folders (owner-only, like test cases) + move + "Run all".
	testFolderHandler := handlers.NewTestCaseFolderHandler(db)
	api.POST("/qa/move", handlers.NewQAWorkspaceHandler(db).Move)
	qaLinkH := handlers.NewQALinkHandler(db)
	api.GET("/qa/links", qaLinkH.List)
	api.POST("/qa/links", qaLinkH.Create)
	api.PUT("/qa/links/:id", qaLinkH.Update)
	api.DELETE("/qa/links/:id", qaLinkH.Delete)
	api.POST("/qa/links/:id/webhook", qaLinkH.CreateWebhookSecret)
	qaAutoH := handlers.NewQAAutomationHandler(db)
	api.GET("/qa/schedules", qaAutoH.ListSchedules)
	api.POST("/qa/schedules", qaAutoH.CreateSchedule)
	api.PUT("/qa/schedules/:id", qaAutoH.UpdateSchedule)
	api.DELETE("/qa/schedules/:id", qaAutoH.DeleteSchedule)
	api.POST("/qa/schedules/:id/run", qaAutoH.RunScheduleNow)
	api.GET("/qa/reports", qaAutoH.Reports)
	qaSetH := handlers.NewQASettingsHandler(db)
	api.GET("/qa/settings", qaSetH.Get)
	api.PUT("/qa/settings", qaSetH.Put)
	api.GET("/qa/my-rules", qaSetH.MyRules)
	api.PUT("/qa/my-rules", qaSetH.PutMyRules)
	api.GET("/qa/rules", qaSetH.ListRules)
	api.POST("/qa/rules", qaSetH.CreateRule)
	api.GET("/qa/rules/:id", qaSetH.GetRule)
	api.PUT("/qa/rules/:id", qaSetH.UpdateRule)
	api.DELETE("/qa/rules/:id", qaSetH.DeleteRule)
	api.POST("/qa/inbox/snooze", qaSetH.Snooze)
	api.DELETE("/qa/inbox/snooze", qaSetH.Unsnooze)
	api.GET("/test-folders", testFolderHandler.List)
	api.POST("/test-folders", testFolderHandler.Create)
	api.PUT("/test-folders/:id", testFolderHandler.Rename)
	api.DELETE("/test-folders/:id", testFolderHandler.Delete)
	api.POST("/test-folders/:id/execute", testFolderHandler.Execute)
	api.PUT("/test-cases/:id/move", testFolderHandler.MoveTestCase)

	// Test Executor (execute test cases and plans)
	testExecutor := handlers.NewTestExecutorHandler(db).WithForwarder(fwd)
	api.POST("/test-cases/:id/execute", testExecutor.ExecuteTestCase)
	api.POST("/test-plans/:id/execute", testExecutor.ExecuteTestPlan)

	// Test Plans
	testPlanHandler := handlers.NewTestPlanHandler(db)
	api.GET("/test-plans", testPlanHandler.List)
	api.POST("/test-plans", testPlanHandler.Create)
	api.GET("/test-plans/:id", testPlanHandler.Get)
	api.PUT("/test-plans/:id", testPlanHandler.Update)
	api.DELETE("/test-plans/:id", testPlanHandler.Delete)

	// Test Runs
	testRunHandler := handlers.NewTestRunHandler(db).WithForwarder(fwd)
	api.POST("/test-plans/:id/runs", testRunHandler.Create)
	api.GET("/test-plans/:id/runs", testRunHandler.ListByPlan)
	api.GET("/test-runs", testRunHandler.ListAll)
	api.GET("/test-runs/:id", testRunHandler.Get)
	api.PUT("/test-runs/:id", testRunHandler.Update)
	api.DELETE("/test-runs/:id", testRunHandler.Delete)

	// Workspaces — now owner-only (no team-member roster). Sharing has
	// moved to the dedicated Teams entity + public-grant tables on
	// individual collections / environments. See
	// TEAMS_AND_PUBLIC_SHARING_RFC.md in the repo root.
	workspaceHandler := handlers.NewWorkspaceHandler(db)
	api.GET("/workspaces", workspaceHandler.ListWorkspaces)
	api.POST("/workspaces", workspaceHandler.CreateWorkspace)
	api.GET("/workspaces/:id", workspaceHandler.GetWorkspace)
	api.PUT("/workspaces/:id", workspaceHandler.UpdateWorkspace)
	api.DELETE("/workspaces/:id", workspaceHandler.DeleteWorkspace)
	// Bind / unbind workspace to a team — owner-only, makes the
	// workspace visible in every team member's selector.
	api.PATCH("/workspaces/:id/team", workspaceHandler.SetTeam)

	// Teams — asset-free user groups referenced from public-grant rows.
	// Every authenticated user may create, list, and inspect any team;
	// admin-only operations (rename, add member, change role, delete)
	// are guarded inside the handler against the caller's TeamMember row.
	teamHandler := handlers.NewTeamHandler(db)
	api.GET("/teams", teamHandler.ListTeams)
	api.POST("/teams", teamHandler.CreateTeam)
	api.GET("/teams/:id", teamHandler.GetTeam)
	api.PATCH("/teams/:id", teamHandler.UpdateTeam)
	api.DELETE("/teams/:id", teamHandler.DeleteTeam)
	api.GET("/teams/:id/members", teamHandler.ListMembers)
	api.POST("/teams/:id/members", teamHandler.AddMember)
	api.PATCH("/teams/:id/members/:userId", teamHandler.UpdateMemberRole)
	api.DELETE("/teams/:id/members/:userId", teamHandler.RemoveMember)

	// Public visibility + Editors/Viewers grants for collections.
	// Owner-only mutations (start owner-only per RFC Q4; design allows
	// future editor extension without a schema change).
	collectionSharing := handlers.NewCollectionSharingHandler(db)
	api.PATCH("/collections/:id/visibility", collectionSharing.SetVisibility)
	api.GET("/collections/:id/grants", collectionSharing.ListGrants)
	api.POST("/collections/:id/grants", collectionSharing.AddGrant)
	api.DELETE("/collections/:id/grants/:grantId", collectionSharing.DeleteGrant)

	// Environment parity — same shape, env-side tables/models.
	envSharing := handlers.NewEnvironmentSharingHandler(db)
	api.PATCH("/environments/:id/visibility", envSharing.SetVisibility)
	api.GET("/environments/:id/grants", envSharing.ListGrants)
	api.POST("/environments/:id/grants", envSharing.AddGrant)
	api.DELETE("/environments/:id/grants/:grantId", envSharing.DeleteGrant)

	// Defects (Bug Tracking)
	defectHandler := handlers.NewDefectHandler(db)
	api.GET("/defects", defectHandler.List)
	api.POST("/defects", defectHandler.Create)
	api.GET("/defects/:id", defectHandler.Get)
	api.PUT("/defects/:id", defectHandler.Update)
	api.DELETE("/defects/:id", defectHandler.Delete)

	// Comments
	commentHandler := handlers.NewCommentHandler(db)
	api.GET("/comments", commentHandler.List)
	api.POST("/comments", commentHandler.Create)
	api.PUT("/comments/:id", commentHandler.Update)
	api.DELETE("/comments/:id", commentHandler.Delete)

	// Audit & Activity
	auditHandler := handlers.NewAuditHandler(db)
	api.GET("/audit-logs", auditHandler.ListAuditLogs)
	api.GET("/audit-logs/facets", auditHandler.ListAuditFacets)
	api.GET("/activity-feed", auditHandler.ListActivityFeed)

	// Collection Runner
	runnerHandler := handlers.NewRunnerHandler(db)
	api.POST("/runner/run", runnerHandler.Run)

	// Data-Driven Testing
	dataDrivenHandler := handlers.NewDataDrivenHandler(db)
	api.POST("/runner/data-driven", dataDrivenHandler.Run)

	// Cookies
	cookieHandler := handlers.NewCookieHandler(db)
	api.GET("/cookies", cookieHandler.List)
	api.POST("/cookies", cookieHandler.Set)
	api.DELETE("/cookies/:id", cookieHandler.Delete)
	api.DELETE("/cookies", cookieHandler.Clear)

	// Import - Postman
	api.POST("/import/postman", importHandler.ImportPostman)
	api.POST("/import/postman/bulk", importHandler.ImportPostmanBulk)

	// Import - JUnit XML
	junitHandler := handlers.NewJUnitImportHandler(db)
	api.POST("/import/junit", junitHandler.Import)
	api.GET("/import/junit", junitHandler.List)
	api.GET("/import/junit/:id", junitHandler.Get)
	api.DELETE("/import/junit/:id", junitHandler.Delete)

	// Script Execution
	scriptHandler := handlers.NewScriptHandler(db)
	api.POST("/script/execute", scriptHandler.Execute)

	// Shared Steps
	sharedStepHandler := handlers.NewSharedStepHandler(db)
	api.GET("/shared-steps", sharedStepHandler.List)
	api.POST("/shared-steps", sharedStepHandler.Create)
	api.GET("/shared-steps/:id", sharedStepHandler.Get)
	api.PUT("/shared-steps/:id", sharedStepHandler.Update)
	api.DELETE("/shared-steps/:id", sharedStepHandler.Delete)
	api.POST("/shared-steps/:id/increment-usage", sharedStepHandler.IncrementUsage)
	api.POST("/shared-steps/:id/decrement-usage", sharedStepHandler.DecrementUsage)

	// Test Case Versions
	tcVersionHandler := handlers.NewTestCaseVersionHandler(db)
	api.GET("/test-cases/:id/versions", tcVersionHandler.ListVersions)
	api.GET("/test-cases/:id/versions/:versionId", tcVersionHandler.GetVersion)
	api.POST("/test-cases/:id/versions/:versionId/restore", tcVersionHandler.RestoreVersion)

	// Requirements & Traceability
	reqHandler := handlers.NewRequirementHandler(db)
	api.GET("/requirements", reqHandler.List)
	api.POST("/requirements", reqHandler.Create)
	api.GET("/requirements/:id", reqHandler.Get)
	api.PUT("/requirements/:id", reqHandler.Update)
	api.DELETE("/requirements/:id", reqHandler.Delete)
	api.POST("/requirements/:id/test-cases", reqHandler.LinkTestCase)
	api.DELETE("/requirements/:id/test-cases/:testCaseId", reqHandler.UnlinkTestCase)
	api.GET("/requirements/traceability", reqHandler.GetTraceabilityMatrix)

	// Global Search
	searchHandler := handlers.NewSearchHandler(db)
	api.GET("/search", searchHandler.Search)

	// Collection Sharing & Collaboration
	shareHandler := handlers.NewCollectionShareHandler(db)
	api.POST("/collections/:id/share", shareHandler.CreateShare)
	api.DELETE("/collections/:id/share", shareHandler.RevokeShare)
	api.GET("/collections/:id/collaborators", shareHandler.ListCollaborators)
	api.DELETE("/collections/:id/collaborators/:userId", shareHandler.RemoveCollaborator)
	api.DELETE("/collections/:id/leave", shareHandler.LeaveShare)
	api.POST("/collections/join", shareHandler.JoinByToken)

	// CORS Proxy (lightweight transparent proxy for browser direct mode)
	corsProxyHandler := handlers.NewCORSProxyHandler()
	api.POST("/cors-proxy", corsProxyHandler.Proxy)

	// DB Query tool — see DB_QUERY_TOOL_RFC.md. We reuse the existing
	// GitLab token cipher key (32-byte AES-256-GCM) so deployments
	// don't need a new secret env to start using this feature. If the
	// key is absent the routes still register but the encryption-using
	// handlers refuse with a clear error at request time — that way a
	// half-configured BE doesn't crash at boot.
	// In embedded mode the user almost never sets GITLAB_TOKEN_ENC_KEY
	// in their environment — there's no real `env` to set it in. Derive
	// a stable per-install key from a sibling file next to the SQLite
	// DB so the encryption-gated DB Query Tool routes register on the
	// desktop sidecar without extra configuration. The file is created
	// with 0600 on first run.
	tokenKey := cfg.GitLabTokenEncKey
	if tokenKey == "" && cfg.IsEmbedded() && cfg.DBDriver == "sqlite" {
		// The desktop shell passes the Keychain copy of the key (RFC L5).
		envKey := strings.TrimSpace(os.Getenv("PATCHMAN_CIPHER_KEY"))
		_ = os.Unsetenv("PATCHMAN_CIPHER_KEY")
		if k, err := ensureEmbeddedCipherKey(cfg.DBPath, envKey); err == nil {
			tokenKey = k
		} else {
			log.Printf("embedded: %v", err)
		}
	}
	if tokenKey == "" {
		// Every connection tool (DB, ES, Redis, Kafka, S3, K8s, Git, LLM…)
		// is registered only with a cipher. Without one their routes 404 and
		// the desktop's dual-write leaves connections on the local side only
		// — say so loudly instead of failing quietly per request.
		log.Printf("WARNING: GITLAB_TOKEN_ENC_KEY is not set — connection, LLM provider and Git tool routes are DISABLED on this server (set a base64 32-byte key, e.g. `openssl rand -base64 32`)")
	}

	// GitLab integration handler — constructed once and shared by BOTH the
	// Git tool's remote-read surface (git_remote.go, in the cipher-gated
	// block below) and the existing /integrations/gitlab OAuth routes. Reuses
	// the same token infra (validAccessToken/refresh) so remote reads
	// authenticate as the caller's linked account. Stays nil when GitLab is
	// disabled — remote reads then return the "link your account" 412.
	var gitH *handlers.GitIntegrationHandler
	if cfg.GitLabEnabled() {
		if h, gErr := handlers.NewGitIntegrationHandler(db, cfg); gErr != nil {
			log.Printf("GitLab integration disabled: %v", gErr)
		} else {
			gitH = h
		}
	}

	if tokenKey != "" {
		dbCipher, cErr := services.NewTokenCipher(tokenKey)
		if cErr == nil {
			registry := dbquery.NewRegistry(dbCipher)
			connH := handlers.NewDBConnectionHandler(db, dbCipher, registry)
			execH := handlers.NewDBQueryExecuteHandler(db, registry, connH)
			bqSettings := handlers.NewBigQuerySettingsHandler(db)
			api.GET("/settings/bigquery", bqSettings.Get)
			api.PUT("/settings/bigquery", bqSettings.Put)
			grantH := handlers.NewDBGrantHandler(db)
			savedH := handlers.NewDBSavedQueryHandler(db)
			histH := handlers.NewDBHistoryHandler(db)

			// Connection CRUD + ops
			api.POST("/db-connections", connH.Create)
			api.GET("/db-connections", connH.List)
			api.GET("/db-connections/:id", connH.Get)
			api.PATCH("/db-connections/:id", connH.Update)
			api.DELETE("/db-connections/:id", connH.Delete)
			api.POST("/db-connections/:id/test", connH.Test)
			api.POST("/db-connections/test", connH.Test) // pre-save inline payload
			api.POST("/db-connections/:id/reveal-password", connH.RevealPassword)
			api.GET("/db-connections/:id/schema", connH.Schema)
			api.POST("/db-connections/:id/refresh-schema", connH.RefreshSchema)

			// Grants
			api.GET("/db-connections/:id/grants", grantH.List)
			api.POST("/db-connections/:id/grants", grantH.Add)
			api.DELETE("/db-connections/:id/grants/:grantId", grantH.Delete)

			// Execute + cancel
			api.POST("/db-query/execute", execH.Execute)
			api.POST("/db-query/cancel", execH.Cancel)
			// Mongo indexes (Compass-style Indexes view)
			api.GET("/db-connections/:id/mongo/indexes", execH.MongoIndexes)
			api.POST("/db-connections/:id/mongo/indexes", execH.MongoCreateIndex)
			api.POST("/db-connections/:id/mongo/indexes/drop", execH.MongoDropIndex)
			api.POST("/db-connections/:id/mongo/indexes/hide", execH.MongoHideIndex)
			api.POST("/db-connections/:id/mongo/aggregate-preview", execH.MongoAggregatePreview)

			// Saved queries + history
			api.GET("/saved-db-queries", savedH.List)
			api.POST("/saved-db-queries", savedH.Create)
			api.PATCH("/saved-db-queries/:id", savedH.Update)
			api.DELETE("/saved-db-queries/:id", savedH.Delete)
			api.GET("/db-query/history", histH.List)

			// LLM providers — encrypted API key store (same cipher) + a
			// server-side streaming chat proxy. The key is decrypted only in
			// the proxy/reveal paths and never reaches the browser.
			llmH := handlers.NewLLMProviderHandler(db, dbCipher)
			api.POST("/llm-providers", llmH.Create)
			api.GET("/llm-providers", llmH.List)
			api.GET("/llm-providers/:id", llmH.Get)
			api.PATCH("/llm-providers/:id", llmH.Update)
			api.DELETE("/llm-providers/:id", llmH.Delete)
			api.POST("/llm-providers/:id/test", llmH.Test)
			api.POST("/llm-providers/test", llmH.Test) // pre-save inline payload
			api.POST("/llm-providers/:id/reveal-api-key", llmH.RevealAPIKey)
			api.POST("/llm/chat", llmH.Chat) // SSE streaming completion
			// AI-drawn diagrams from the user's live data: a server-side ReAct
			// loop over a read-only slice of the user's MCP tools → Mermaid.
			// Claude Memory splits remembered text into cards with the
			// person's chosen provider (decrypted with the same cipher).
			noteH.SetLLM(dbCipher)
			llmDiagH := handlers.NewLLMDiagramHandler(db, dbCipher, r, cfg.JWTSecret)
			api.POST("/llm/diagram", llmDiagH.Generate)

			// Claude Code terminal — spawns the locally-installed `claude` CLI in
			// a PTY rooted at the managed git-repos workspace. Desktop only (the
			// handler 403s on a hosted BE). WebSocket, OUR stdin/stdout framing.
			aiShellH := handlers.NewAIShellHandler(db, cfg.Mode == config.ModeEmbedded)
			api.GET("/ai/claude-status", aiShellH.ClaudeStatus)
			api.GET("/ai/claude-shell", aiShellH.ClaudeShell)

			// Kafka tool (RFC: KAFKA_S3_AND_DBQUERY_FIXES_RFC.md §A).
			// Reuses the same cipher for SASL secrets — no new env needed.
			kafkaReg := kafkaquery.NewRegistry(dbCipher)
			kConnH := handlers.NewKafkaConnectionHandler(db, dbCipher, kafkaReg)
			kAdminH := handlers.NewKafkaAdminHandler(db, kafkaReg, kConnH)
			kMsgH := handlers.NewKafkaMessageHandler(kAdminH)
			kGrantH := handlers.NewKafkaGrantHandler(db)

			api.POST("/kafka-connections", kConnH.Create)
			api.GET("/kafka-connections", kConnH.List)
			api.GET("/kafka-connections/:id", kConnH.Get)
			api.PATCH("/kafka-connections/:id", kConnH.Update)
			api.DELETE("/kafka-connections/:id", kConnH.Delete)
			api.POST("/kafka-connections/:id/test", kConnH.Test)
			api.POST("/kafka-connections/test", kConnH.Test)
			api.POST("/kafka-connections/:id/reveal-secret", kConnH.RevealSecret)
			api.GET("/kafka-connections/:id/grants", kGrantH.List)
			api.POST("/kafka-connections/:id/grants", kGrantH.Add)
			api.DELETE("/kafka-connections/:id/grants/:grantId", kGrantH.Delete)

			api.GET("/kafka/:id/topics", kAdminH.Topics)
			api.GET("/kafka/:id/topic-overview", kAdminH.TopicsOverview)
			api.GET("/kafka/:id/topics/:topic/detail", kAdminH.TopicDetail)
			api.GET("/kafka/:id/topics/:topic/config", kAdminH.TopicConfig)
			api.PATCH("/kafka/:id/topics/:topic/config", kAdminH.AlterTopicConfig)
			api.POST("/kafka/:id/topics", kAdminH.CreateTopic)
			api.POST("/kafka/:id/topics/:topic/partitions", kAdminH.AddPartitions)
			api.DELETE("/kafka/:id/topics/:topic", kAdminH.DeleteTopic)
			api.GET("/kafka/:id/brokers", kAdminH.Brokers)
			api.GET("/kafka/:id/groups", kAdminH.Groups)
			api.GET("/kafka/:id/lag", kAdminH.GroupsLag)
			api.GET("/kafka/:id/groups/:group", kAdminH.GroupDetail)
			api.GET("/kafka/:id/groups/:group/lag", kAdminH.GroupLag)
			api.POST("/kafka/:id/consume", kMsgH.Consume)
			api.POST("/kafka/:id/produce", kMsgH.Produce)

			// S3 / object-storage tool (RFC §B).
			s3Reg := s3client.NewRegistry(dbCipher)
			sConnH := handlers.NewS3ConnectionHandler(db, dbCipher, s3Reg)
			sObjH := handlers.NewS3ObjectHandler(db, s3Reg, sConnH)
			sGrantH := handlers.NewS3GrantHandler(db)

			api.POST("/s3-connections", sConnH.Create)
			api.GET("/s3-connections", sConnH.List)
			api.GET("/s3-connections/:id", sConnH.Get)
			api.PATCH("/s3-connections/:id", sConnH.Update)
			api.DELETE("/s3-connections/:id", sConnH.Delete)
			api.POST("/s3-connections/:id/test", sConnH.Test)
			api.POST("/s3-connections/test", sConnH.Test)
			api.POST("/s3-connections/:id/reveal-secret", sConnH.RevealSecret)
			api.GET("/s3-connections/:id/grants", sGrantH.List)
			api.POST("/s3-connections/:id/grants", sGrantH.Add)
			api.DELETE("/s3-connections/:id/grants/:grantId", sGrantH.Delete)

			api.GET("/s3/:id/buckets", sObjH.Buckets)
			api.GET("/s3/:id/objects", sObjH.ListObjects)
			api.GET("/s3/:id/object/meta", sObjH.ObjectMeta)
			api.GET("/s3/:id/object", sObjH.GetObject)
			api.POST("/s3/:id/object", sObjH.PutObject)
			api.POST("/s3/:id/object/copy", sObjH.CopyObject)
			api.DELETE("/s3/:id/object", sObjH.DeleteObject)
			api.POST("/s3/:id/presign", sObjH.Presign)
			api.POST("/s3/:id/folder", sObjH.CreateFolder)

			// Plugins (PLUGIN_MARKETPLACE_RFC §15): sandboxed wasm backends
			// on the shared connection backbone, step-up and MCP hooks.
			if svc, err := pluginapi.New(db, dbCipher, pluginOptions(cfg)); err != nil {
				log.Printf("plugins disabled: %v", err)
			} else {
				svc.Mount(api)
				svc.MountUI(r, append(append([]string{}, pluginapi.DefaultFrameAncestors...), embeddedExtraOrigins()...))
			}

			// Redis tool. Mirrors the Kafka/S3 pattern: encrypted endpoint
			// credentials + delegated grants + activity audit; SCAN-only
			// browse, type-aware value view, guarded command console,
			// commit-less pub/sub peek.
			redisReg := redisquery.NewRegistry(dbCipher)
			rConnH := handlers.NewRedisConnectionHandler(db, dbCipher, redisReg)
			rOpsH := handlers.NewRedisOpsHandler(db, redisReg, rConnH)
			rGrantH := handlers.NewRedisGrantHandler(db)

			api.POST("/redis-connections", rConnH.Create)
			api.GET("/redis-connections", rConnH.List)
			api.GET("/redis-connections/:id", rConnH.Get)
			api.PATCH("/redis-connections/:id", rConnH.Update)
			api.DELETE("/redis-connections/:id", rConnH.Delete)
			api.POST("/redis-connections/:id/test", rConnH.Test)
			api.POST("/redis-connections/test", rConnH.Test)
			api.POST("/redis-connections/:id/reveal-secret", rConnH.RevealSecret)
			api.GET("/redis-connections/:id/grants", rGrantH.List)
			api.POST("/redis-connections/:id/grants", rGrantH.Add)
			api.DELETE("/redis-connections/:id/grants/:grantId", rGrantH.Delete)

			api.GET("/redis/:id/keys", rOpsH.ScanKeys)
			api.GET("/redis/:id/keyspace", rOpsH.Keyspace)
			api.GET("/redis/:id/key/meta", rOpsH.KeyMeta)
			api.GET("/redis/:id/key", rOpsH.GetValue)
			api.POST("/redis/:id/command", rOpsH.RunCommand)
			api.POST("/redis/:id/pubsub/peek", rOpsH.PeekChannel)
			api.DELETE("/redis/:id/key", rOpsH.DeleteKey)
			api.POST("/redis/:id/key/expire", rOpsH.SetTTL)
			api.POST("/redis/:id/key/element/remove", rOpsH.RemoveElement)

			// Elasticsearch tool. Mirrors the Redis pattern: encrypted
			// endpoint credentials + delegated grants + activity audit; a
			// thin authenticated HTTP forwarder (net/http only) with a
			// read/write classifier gating mutating requests. Reuses
			// dbCipher for secret encryption.
			esReg := esquery.NewRegistry(dbCipher)
			esConnH := handlers.NewESConnectionHandler(db, dbCipher, esReg)
			esOpsH := handlers.NewESOpsHandler(db, esReg, esConnH)
			esGrantH := handlers.NewESGrantHandler(db)

			api.POST("/es-connections", esConnH.Create)
			api.GET("/es-connections", esConnH.List)
			api.GET("/es-connections/:id", esConnH.Get)
			api.PATCH("/es-connections/:id", esConnH.Update)
			api.DELETE("/es-connections/:id", esConnH.Delete)
			api.POST("/es-connections/:id/test", esConnH.Test)
			api.POST("/es-connections/test", esConnH.Test)
			api.POST("/es-connections/:id/reveal-secret", esConnH.RevealSecret)
			api.GET("/es-connections/:id/grants", esGrantH.List)
			api.POST("/es-connections/:id/grants", esGrantH.Add)
			api.DELETE("/es-connections/:id/grants/:grantId", esGrantH.Delete)

			api.GET("/es/:id/cluster", esOpsH.Cluster)
			api.GET("/es/:id/indices", esOpsH.Indices)
			api.GET("/es/:id/aliases", esOpsH.Aliases)
			api.GET("/es/:id/mapping", esOpsH.Mapping)
			api.POST("/es/:id/request", esOpsH.Request)
			// Kibana data views (8.x) / index patterns (7.x): list + Discover search.
			api.GET("/es/:id/kibana/spaces", esOpsH.KibanaSpaces)
			api.GET("/es/:id/kibana/tenants", esOpsH.KibanaTenants)
			api.GET("/es/:id/data-views", esOpsH.DataViews)
			api.GET("/es/:id/data-views/:dvId", esOpsH.DataView)
			api.POST("/es/:id/data-views/:dvId/search", esOpsH.DataViewSearch)

			// Grafana — native dashboards from Grafana's HTTP API (no iframe).
			grafanaReg := grafanaquery.NewRegistry(dbCipher, nil)
			grafanaConnH := handlers.NewGrafanaConnectionHandler(db, dbCipher, grafanaReg)
			grafanaOpsH := handlers.NewGrafanaOpsHandler(db, grafanaReg, grafanaConnH)
			grafanaGrantH := handlers.NewGrafanaGrantHandler(db, grafanaConnH)
			api.POST("/grafana-connections", grafanaConnH.Create)
			api.GET("/grafana-connections", grafanaConnH.List)
			api.GET("/grafana-connections/:id", grafanaConnH.Get)
			api.PATCH("/grafana-connections/:id", grafanaConnH.Update)
			api.DELETE("/grafana-connections/:id", grafanaConnH.Delete)
			api.POST("/grafana-connections/:id/test", grafanaConnH.Test)
			api.POST("/grafana-connections/test", grafanaConnH.Test)
			api.POST("/grafana-connections/:id/reveal-secret", grafanaConnH.RevealSecret)
			api.GET("/grafana-connections/:id/grants", grafanaGrantH.List)
			api.POST("/grafana-connections/:id/grants", grafanaGrantH.Add)
			api.DELETE("/grafana-connections/:id/grants/:grantId", grafanaGrantH.Delete)
			api.GET("/grafana/:id/info", grafanaOpsH.Info)
			api.GET("/grafana/:id/search", grafanaOpsH.Search)
			api.GET("/grafana/:id/dashboards/:uid", grafanaOpsH.Dashboard)
			api.POST("/grafana/:id/variables", grafanaOpsH.Variables)
			api.POST("/grafana/:id/query", grafanaOpsH.Query)
			api.POST("/grafana/:id/panel-data", grafanaOpsH.PanelData)
			api.GET("/grafana/:id/ds/:uid/resource", grafanaOpsH.Resource)
			api.GET("/grafana/:id/public/:token", grafanaOpsH.PublicDashboard)
			api.POST("/grafana/:id/public/:token/panels/:panelId/query", grafanaOpsH.PublicPanelQuery)

			// RabbitMQ — management HTTP API + AMQP (stream reads, tail, move).
			// vhost / names travel as query params or in the body (gin would
			// decode the default vhost's %2F in a path segment).
			rabbitReg := rabbitquery.NewRegistry(dbCipher)
			rabbitConnH := handlers.NewRabbitConnectionHandler(db, dbCipher, rabbitReg)
			rabbitOpsH := handlers.NewRabbitOpsHandler(db, rabbitReg, rabbitConnH)
			rabbitGrantH := handlers.NewRabbitGrantHandler(db, rabbitConnH)
			api.POST("/rabbit-connections", rabbitConnH.Create)
			api.GET("/rabbit-connections", rabbitConnH.List)
			api.GET("/rabbit-connections/:id", rabbitConnH.Get)
			api.PATCH("/rabbit-connections/:id", rabbitConnH.Update)
			api.DELETE("/rabbit-connections/:id", rabbitConnH.Delete)
			api.POST("/rabbit-connections/:id/test", rabbitConnH.Test)
			api.POST("/rabbit-connections/test", rabbitConnH.Test)
			api.POST("/rabbit-connections/:id/reveal-secret", rabbitConnH.RevealSecret)
			api.GET("/rabbit-connections/:id/grants", rabbitGrantH.List)
			api.POST("/rabbit-connections/:id/grants", rabbitGrantH.Add)
			api.DELETE("/rabbit-connections/:id/grants/:grantId", rabbitGrantH.Delete)
			api.GET("/rabbit/:id/overview", rabbitOpsH.Overview)
			api.GET("/rabbit/:id/queues", rabbitOpsH.Queues)
			api.GET("/rabbit/:id/queue", rabbitOpsH.Queue)
			api.POST("/rabbit/:id/queue", rabbitOpsH.CreateQueue)
			api.DELETE("/rabbit/:id/queue", rabbitOpsH.DeleteQueue)
			api.GET("/rabbit/:id/exchanges", rabbitOpsH.Exchanges)
			api.GET("/rabbit/:id/exchange", rabbitOpsH.Exchange)
			api.POST("/rabbit/:id/exchange", rabbitOpsH.CreateExchange)
			api.DELETE("/rabbit/:id/exchange", rabbitOpsH.DeleteExchange)
			api.GET("/rabbit/:id/topology", rabbitOpsH.Topology)
			api.GET("/rabbit/:id/connections", rabbitOpsH.Connections)
			api.POST("/rabbit/:id/connections/close", rabbitOpsH.CloseConnection)
			api.GET("/rabbit/:id/channels", rabbitOpsH.Channels)
			api.GET("/rabbit/:id/consumers", rabbitOpsH.Consumers)
			api.GET("/rabbit/:id/policies", rabbitOpsH.Policies)
			api.POST("/rabbit/:id/messages/get", rabbitOpsH.GetMessages)
			api.POST("/rabbit/:id/messages/stream", rabbitOpsH.StreamRead)
			api.GET("/rabbit/:id/tail", rabbitOpsH.Tail)
			api.POST("/rabbit/:id/publish", rabbitOpsH.Publish)
			api.POST("/rabbit/:id/purge", rabbitOpsH.Purge)
			api.POST("/rabbit/:id/move", rabbitOpsH.Move)
			api.POST("/rabbit/:id/bindings", rabbitOpsH.Bind)
			api.POST("/rabbit/:id/bindings/delete", rabbitOpsH.Unbind)

			// Graylog — read-only log search over the REST API (streams,
			// search + histogram, dashboards / saved searches list). Token or
			// username/password; dual-written like the other tools.
			graylogReg := graylogquery.NewRegistry(dbCipher)
			graylogConnH := handlers.NewGraylogConnectionHandler(db, dbCipher, graylogReg)
			graylogOpsH := handlers.NewGraylogOpsHandler(db, graylogReg, graylogConnH)
			graylogGrantH := handlers.NewGraylogGrantHandler(db, graylogConnH)
			api.POST("/graylog-connections", graylogConnH.Create)
			api.GET("/graylog-connections", graylogConnH.List)
			api.GET("/graylog-connections/:id", graylogConnH.Get)
			api.PATCH("/graylog-connections/:id", graylogConnH.Update)
			api.DELETE("/graylog-connections/:id", graylogConnH.Delete)
			api.POST("/graylog-connections/:id/test", graylogConnH.Test)
			api.POST("/graylog-connections/test", graylogConnH.Test)
			api.POST("/graylog-connections/:id/reveal-secret", graylogConnH.RevealSecret)
			api.GET("/graylog-connections/:id/grants", graylogGrantH.List)
			api.POST("/graylog-connections/:id/grants", graylogGrantH.Add)
			api.DELETE("/graylog-connections/:id/grants/:grantId", graylogGrantH.Delete)
			api.GET("/graylog/:id/streams", graylogOpsH.Streams)
			api.POST("/graylog/:id/search", graylogOpsH.Search)
			api.GET("/graylog/:id/views", graylogOpsH.Views)

			// Jira (CR_QA_P0_PLAN.md P0.b / O1) — read-only: Cloud (email +
			// API token) or Data Center (PAT). Dual-written like the other
			// tools; reads go through loadAccessible + grants.
			jiraConnH := handlers.NewJiraConnectionHandler(db, dbCipher)
			jiraGrantH := handlers.NewJiraGrantHandler(db, jiraConnH)
			api.POST("/jira-connections", jiraConnH.Create)
			api.GET("/jira-connections", jiraConnH.List)
			api.GET("/jira-connections/:id", jiraConnH.Get)
			api.PATCH("/jira-connections/:id", jiraConnH.Update)
			api.DELETE("/jira-connections/:id", jiraConnH.Delete)
			api.POST("/jira-connections/:id/test", jiraConnH.Test)
			api.POST("/jira-connections/test", jiraConnH.Test)
			api.POST("/jira-connections/:id/reveal-secret", jiraConnH.RevealSecret)
			api.GET("/jira-connections/:id/grants", jiraGrantH.List)
			api.POST("/jira-connections/:id/grants", jiraGrantH.Add)
			api.DELETE("/jira-connections/:id/grants/:grantId", jiraGrantH.Delete)
			api.GET("/jira-connections/:id/fields", jiraConnH.Fields)
			api.GET("/jira-connections/:id/projects", jiraConnH.Projects)
			api.GET("/jira-connections/:id/search", jiraConnH.Search)
			api.GET("/jira-connections/:id/issues", jiraConnH.Search) // CR_QA_P0_PLAN.md name
			api.GET("/jira-connections/:id/issue/:key", jiraConnH.Issue)

			// Kubernetes tool (read-only explorer, v1). Connection CRUD +
			// delegated grants + activity audit ride the same spine as the
			// other tools; live cluster ops are READ ONLY — contexts (no
			// cluster call), the ServerVersion probe, resource list/get, and
			// the pod-log SSE stream. No create/patch/delete/exec/apply
			// surface exists in v1. Every rest.Config has ExecProvider forced
			// nil (exec-credential-plugin RCE guard). Reuses dbCipher.
			// Google Cloud: shared credentials + Storage / Pub/Sub / Logging /
			// GKE (GOOGLE_CLOUD_RFC.md). GCP_API_BASE points every Google API
			// at one fake / emulator (tests, local runs).
			gcpH := handlers.NewGCPHandler(db, dbCipher, cfg)
			if base := strings.TrimSpace(os.Getenv("GCP_API_BASE")); base != "" {
				log.Printf("gcp: using %s instead of the Google APIs (GCP_API_BASE)", base)
				gcp.UseEndpoint(base)
			}
			k8sclient.GCPTokenSource = func(owner, cred string) (oauth2.TokenSource, error) {
				return gcpH.TokenSourceFor(owner, cred, gcp.ScopeCloud)
			}
			// BigQuery DB connections with auth "credential" sign in with the
			// owner's shared credential the same way.
			dbquery.GCPTokenSource = gcpH.BigQueryTokenSource
			api.GET("/gcp/credentials", gcpH.List)
			api.POST("/gcp/credentials", gcpH.Create)
			api.PATCH("/gcp/credentials/:id", gcpH.Update)
			api.DELETE("/gcp/credentials/:id", gcpH.Delete)
			api.POST("/gcp/credentials/:id/test", gcpH.Test)
			api.GET("/gcp/credentials/:id/projects", gcpH.Projects)
			api.GET("/gcp/adc", gcpH.ADC)
			api.POST("/gcp/oauth/start", gcpH.OAuthStart)
			api.POST("/gcp/oauth/complete", gcpH.OAuthComplete)
			api.GET("/gcp/credentials/:id/gcs/buckets", gcpH.Buckets)
			api.GET("/gcp/credentials/:id/gcs/objects", gcpH.Objects)
			api.GET("/gcp/credentials/:id/gcs/object", gcpH.Object)
			api.POST("/gcp/credentials/:id/gcs/upload", gcpH.Upload)
			api.DELETE("/gcp/credentials/:id/gcs/object", gcpH.DeleteObject)
			api.GET("/gcp/credentials/:id/pubsub/topics", gcpH.Topics)
			api.GET("/gcp/credentials/:id/pubsub/subscriptions", gcpH.Subscriptions)
			api.POST("/gcp/credentials/:id/pubsub/peek", gcpH.Peek)
			api.POST("/gcp/credentials/:id/pubsub/publish", gcpH.Publish)
			api.POST("/gcp/credentials/:id/logging/entries", gcpH.Logs)
			api.GET("/gcp/credentials/:id/gke/clusters", gcpH.Clusters)
			api.POST("/gcp/credentials/:id/gke/clusters", gcpH.AddCluster)
			k8sReg := k8sclient.NewRegistry(dbCipher, cfg.Mode == config.ModeEmbedded)
			k8sPF := k8sclient.NewPFRegistry()
			k8sConnH := handlers.NewK8sConnectionHandler(db, dbCipher, k8sReg)
			k8sOpsH := handlers.NewK8sOpsHandler(db, k8sReg, k8sConnH, cfg.Mode == config.ModeEmbedded, k8sPF)
			k8sGrantH := handlers.NewK8sGrantHandler(db)

			api.POST("/k8s-connections", k8sConnH.Create)
			api.GET("/k8s-connections", k8sConnH.List)
			api.GET("/k8s-connections/:id", k8sConnH.Get)
			api.PATCH("/k8s-connections/:id", k8sConnH.Update)
			api.DELETE("/k8s-connections/:id", k8sConnH.Delete)
			api.POST("/k8s-connections/:id/test", k8sConnH.Test)
			api.POST("/k8s-connections/test", k8sConnH.Test)
			api.POST("/k8s-connections/:id/reveal-secret", k8sConnH.RevealSecret)
			api.GET("/k8s-connections/:id/grants", k8sGrantH.List)
			api.POST("/k8s-connections/:id/grants", k8sGrantH.Add)
			api.DELETE("/k8s-connections/:id/grants/:grantId", k8sGrantH.Delete)

			api.GET("/k8s/:id/contexts", k8sOpsH.Contexts)
			api.GET("/k8s/:id/version", k8sOpsH.Version)
			api.GET("/k8s/:id/resources", k8sOpsH.Resources)
			api.GET("/k8s/:id/resource", k8sOpsH.Resource)
			api.GET("/k8s/:id/related", k8sOpsH.Related)
			api.GET("/k8s/:id/pod-siblings", k8sOpsH.PodSiblings)
			api.GET("/k8s/:id/logs", k8sOpsH.Logs)
			api.GET("/k8s/:id/watch", k8sOpsH.Watch)
			api.GET("/k8s/:id/overview", k8sOpsH.Overview)
			api.GET("/k8s/:id/pod-metrics", k8sOpsH.PodMetrics)
			api.GET("/k8s/:id/pod-metrics-history", k8sOpsH.PodMetricsHistory)

			// v2 WRITE/EXEC surface. Every mutating route enforces the
			// write grant (access(c,true)) + audits the action/target;
			// can-i is the read-only RBAC preflight the FE uses to gate
			// action buttons. Rollout-restart / cronjob-trigger take a
			// FE-supplied timestamp (no time.Now() on the server path).
			api.GET("/k8s/:id/exec", k8sOpsH.Exec)              // websocket; write grant
			api.GET("/k8s/:id/local-shell", k8sOpsH.LocalShell) // websocket; embedded-only + write grant
			api.POST("/k8s/:id/apply", k8sOpsH.Apply)
			api.POST("/k8s/:id/scale", k8sOpsH.Scale)
			api.POST("/k8s/:id/rollout-restart", k8sOpsH.RolloutRestart)
			api.DELETE("/k8s/:id/resource", k8sOpsH.DeleteResource)
			api.POST("/k8s/:id/cordon", k8sOpsH.Cordon)
			api.POST("/k8s/:id/drain", k8sOpsH.Drain)
			api.POST("/k8s/:id/cronjob/trigger", k8sOpsH.CronjobTrigger)
			api.POST("/k8s/:id/can-i", k8sOpsH.CanI)

			// Port-forward: bind a local 127.0.0.1 listener to a pod/service
			// port on the user's own machine. Embedded-only (never on a hosted
			// BE) + write grant, same profile as local-shell. Stateful — a
			// forward lives until stopped or the BE exits.
			api.POST("/k8s/:id/port-forward", k8sOpsH.PortForwardStart)        // embedded-only + write grant
			api.GET("/k8s/:id/port-forwards", k8sOpsH.PortForwardList)         // embedded-only + write grant
			api.DELETE("/k8s/:id/port-forward/:pfId", k8sOpsH.PortForwardStop) // embedded-only + write grant

			// Observability connections (Coroot, Prometheus, Jaeger, Kiali,
			// SigNoz, Datadog) + the merged service map: K8s config layer,
			// the cluster's own Prometheus and every APM source, with the
			// user's saved DB / queue connections matched onto the nodes.
			// All read-only.
			apmReg := apm.NewRegistry(dbCipher)
			obsConnH := handlers.NewObservabilityConnectionHandler(db, dbCipher, apmReg)
			serviceMapH := handlers.NewServiceMapHandler(db, dbCipher, k8sReg, k8sConnH, apmReg, obsConnH)
			api.GET("/observability-providers", obsConnH.Providers)
			api.POST("/observability-connections", obsConnH.Create)
			api.GET("/observability-connections", obsConnH.List)
			api.GET("/observability-connections/:id", obsConnH.Get)
			api.PATCH("/observability-connections/:id", obsConnH.Update)
			api.DELETE("/observability-connections/:id", obsConnH.Delete)
			api.POST("/observability-connections/:id/test", obsConnH.Test)
			api.POST("/observability-connections/test", obsConnH.Test)
			api.POST("/observability-connections/:id/reveal-secret", obsConnH.RevealSecret)
			api.GET("/observability-connections/:id/scopes", obsConnH.Scopes)
			api.POST("/observability-connections/:id/newrelic/nrql", obsConnH.NewRelicNRQL)
			api.GET("/observability-connections/:id/newrelic/entities", obsConnH.NewRelicEntities)
			api.GET("/observability-connections/:id/newrelic/alerts", obsConnH.NewRelicAlerts)
			api.GET("/observability-connections/:id/service-detail", obsConnH.ServiceDetail)
			api.GET("/observability-connections/:id/grants", obsConnH.ListGrants)
			api.POST("/observability-connections/:id/grants", obsConnH.AddGrant)
			api.DELETE("/observability-connections/:id/grants/:grantId", obsConnH.DeleteGrant)
			api.GET("/service-map", serviceMapH.Get)
			api.GET("/service-map/service-detail", serviceMapH.ServiceDetail)

			// Git tools (v1) — see GIT_V1_CONTRACT.md. Connection CRUD +
			// delegated grants ride the same encrypted-secret spine as the
			// other tools (dbCipher encrypts the PAT/SSH secret; oauth
			// connections carry none). Remote reads proxy GitLab REST v4 as
			// the CALLER's linked account (gitH.validAccessToken). Local
			// working-tree ops are embedded-only and land in git_ops.go —
			// Wave 1 ships them as a compiling 501 stub.
			gitConnH := handlers.NewGitConnectionHandler(db, dbCipher)
			gitRemoteH := handlers.NewGitRemoteHandler(db, cfg, gitConnH, gitH)
			gitOps := handlers.NewGitOpsHandler(db, dbCipher, cfg.IsEmbedded())

			gitGroup := api.Group("/git")
			// Connection CRUD + grants (all scopes, dual-write friendly)
			gitGroup.POST("/connections", gitConnH.Create)
			gitGroup.GET("/connections", gitConnH.List)
			gitGroup.GET("/connections/:id", gitConnH.Get)
			gitGroup.PATCH("/connections/:id", gitConnH.Update)
			gitGroup.DELETE("/connections/:id", gitConnH.Delete)
			gitGroup.POST("/connections/:id/test", gitConnH.Test)
			gitGroup.POST("/connections/test", gitConnH.Test) // pre-save draft test
			gitGroup.GET("/connections/:id/secret", gitConnH.RevealSecret)
			gitGroup.GET("/connections/:id/grants", gitConnH.ListGrants)
			gitGroup.POST("/connections/:id/grants", gitConnH.AddGrant)
			gitGroup.DELETE("/connections/:id/grants", gitConnH.DeleteGrant)
			// Remote reads (GitLab REST v4 as the caller; pin remote on the FE)
			gitGroup.GET("/connections/:id/repos", gitRemoteH.Repos)
			gitGroup.GET("/connections/:id/branches", gitRemoteH.Branches)
			gitGroup.GET("/connections/:id/branch_access", gitRemoteH.BranchAccess)
			gitGroup.GET("/connections/:id/commits", gitRemoteH.Commits)
			gitGroup.GET("/connections/:id/commit", gitRemoteH.Commit)
			gitGroup.GET("/connections/:id/tree", gitRemoteH.Tree)
			gitGroup.GET("/connections/:id/file", gitRemoteH.File)
			gitGroup.GET("/connections/:id/compare", gitRemoteH.Compare)
			gitGroup.GET("/connections/:id/contributors", gitRemoteH.Contributors)
			gitGroup.GET("/connections/:id/merge_requests", gitRemoteH.MergeRequests)
			// MR review: single MR + diffs + notes (read), post comment + approve
			// (write — needs a write grant on the connection).
			gitGroup.GET("/connections/:id/merge_request", gitRemoteH.MergeRequest)
			gitGroup.GET("/connections/:id/merge_request_changes", gitRemoteH.MergeRequestChanges)
			gitGroup.GET("/connections/:id/merge_request_notes", gitRemoteH.MergeRequestNotes)
			gitGroup.POST("/connections/:id/merge_request_notes", gitRemoteH.CreateMRNote)
			gitGroup.POST("/connections/:id/merge_request_approve", gitRemoteH.ApproveMR)
			gitGroup.POST("/connections/:id/merge_request_unapprove", gitRemoteH.UnapproveMR)
			gitGroup.POST("/connections/:id/merge_request_create", gitRemoteH.CreateMR)
			gitGroup.POST("/connections/:id/merge_request_update", gitRemoteH.UpdateMR)
			gitGroup.POST("/connections/:id/merge_request_merge", gitRemoteH.MergeMR)
			gitGroup.POST("/connections/:id/merge_request_rebase", gitRemoteH.RebaseMR)
			gitGroup.GET("/connections/:id/merge_request_discussions", gitRemoteH.MRDiscussions)
			gitGroup.POST("/connections/:id/merge_request_discussion", gitRemoteH.CreateMRDiscussion)
			gitGroup.POST("/connections/:id/merge_request_discussion_reply", gitRemoteH.ReplyMRDiscussion)
			gitGroup.POST("/connections/:id/merge_request_discussion_resolve", gitRemoteH.ResolveMRDiscussion)
			gitGroup.GET("/connections/:id/merge_request_approvals", gitRemoteH.MRApprovals)
			gitGroup.GET("/connections/:id/merge_request_pipelines", gitRemoteH.MRPipelines)
			gitGroup.GET("/connections/:id/project_members", gitRemoteH.ProjectMembers)
			// MR page parity: comment edit/delete, commits, cancel auto-merge,
			// emoji awards, label / milestone pickers.
			gitGroup.POST("/connections/:id/merge_request_note_update", gitRemoteH.UpdateMRNote)
			gitGroup.POST("/connections/:id/merge_request_note_delete", gitRemoteH.DeleteMRNote)
			gitGroup.GET("/connections/:id/merge_request_commits", gitRemoteH.MRCommits)
			gitGroup.POST("/connections/:id/merge_request_cancel_auto_merge", gitRemoteH.CancelAutoMergeMR)
			gitGroup.GET("/connections/:id/merge_request_awards", gitRemoteH.MRAwards)
			gitGroup.POST("/connections/:id/merge_request_award", gitRemoteH.ToggleMRAward)
			gitGroup.GET("/connections/:id/project_labels", gitRemoteH.ProjectLabels)
			gitGroup.GET("/connections/:id/project_milestones", gitRemoteH.ProjectMilestones)
			// CI/CD: pipelines, jobs, logs, schedules, variables (read —
			// variables need a write grant), run / retry / cancel / play (write).
			gitGroup.GET("/connections/:id/pipelines", gitRemoteH.Pipelines)
			gitGroup.GET("/connections/:id/pipeline", gitRemoteH.Pipeline)
			gitGroup.GET("/connections/:id/job_log", gitRemoteH.JobLog)
			gitGroup.GET("/connections/:id/pipeline_schedules", gitRemoteH.PipelineSchedules)
			gitGroup.GET("/connections/:id/workflows", gitRemoteH.Workflows)
			gitGroup.GET("/connections/:id/ci_variables", gitRemoteH.CIVariables)
			gitGroup.GET("/connections/:id/ci_variable", gitRemoteH.CIVariable)
			gitGroup.POST("/connections/:id/pipeline_run", gitRemoteH.RunPipeline)
			gitGroup.POST("/connections/:id/pipeline_retry", gitRemoteH.RetryPipeline)
			gitGroup.POST("/connections/:id/pipeline_cancel", gitRemoteH.CancelPipeline)
			gitGroup.POST("/connections/:id/job_play", gitRemoteH.PlayJob)
			gitGroup.POST("/connections/:id/job_retry", gitRemoteH.RetryJob)
			gitGroup.POST("/connections/:id/schedule_play", gitRemoteH.PlaySchedule)
			// Local working-tree ops (embedded-only; 501 stub in Wave 1,
			// real bodies land in Wave 2 — signatures are frozen)
			gitGroup.POST("/connections/:id/clone", gitOps.Clone)
			gitGroup.GET("/repos", gitOps.ListRepos)
			gitGroup.POST("/repos/open", gitOps.OpenFolder)
			gitGroup.POST("/repos/:repoId/link", gitOps.Link)
			gitGroup.GET("/repos/:repoId/status", gitOps.Status)
			gitGroup.GET("/repos/:repoId/log", gitOps.Log)
			gitGroup.GET("/repos/:repoId/branches", gitOps.Branches)
			gitGroup.GET("/repos/:repoId/diff", gitOps.Diff)
			gitGroup.POST("/repos/:repoId/stage", gitOps.Stage)
			gitGroup.POST("/repos/:repoId/unstage", gitOps.Unstage)
			gitGroup.POST("/repos/:repoId/commit", gitOps.Commit)
			gitGroup.POST("/repos/:repoId/push", gitOps.Push)
			gitGroup.POST("/repos/:repoId/pull", gitOps.Pull)
			gitGroup.GET("/repos/:repoId/file", gitOps.LocalFile)
			gitGroup.POST("/repos/:repoId/file", gitOps.WriteFile)
			gitGroup.GET("/repos/:repoId/local-path", gitOps.RevealPath)
			// Branch / remote / update surface (GIT_IDE_PLAN P1)
			gitGroup.GET("/repos/:repoId/state", gitOps.State)
			gitGroup.GET("/repos/:repoId/refs", gitOps.Refs)
			gitGroup.POST("/repos/:repoId/fetch", gitOps.Fetch)
			gitGroup.POST("/repos/:repoId/checkout", gitOps.Checkout)
			gitGroup.POST("/repos/:repoId/branches", gitOps.CreateBranch)
			gitGroup.POST("/repos/:repoId/branches/rename", gitOps.RenameBranch)
			gitGroup.POST("/repos/:repoId/branches/delete", gitOps.DeleteBranch)
			gitGroup.POST("/repos/:repoId/branches/force-delete", gitOps.ForceDeleteBranch)
			gitGroup.POST("/repos/:repoId/branches/update", gitOps.UpdateBranch)
			gitGroup.POST("/repos/:repoId/branches/upstream", gitOps.SetUpstream)
			gitGroup.GET("/repos/:repoId/compare", gitOps.Compare)
			gitGroup.GET("/repos/:repoId/diff-worktree", gitOps.DiffWorkTree)
			gitGroup.POST("/repos/:repoId/remote-branches/delete", gitOps.DeleteRemoteBranch)
			gitGroup.POST("/repos/:repoId/tags/delete", gitOps.DeleteTag)
			gitGroup.POST("/repos/:repoId/worktrees", gitOps.AddWorktree)
			gitGroup.POST("/repos/:repoId/merge", gitOps.Merge)
			gitGroup.POST("/repos/:repoId/rebase", gitOps.Rebase)
			gitGroup.POST("/repos/:repoId/operation", gitOps.Operation)
			gitGroup.GET("/repos/:repoId/remotes", gitOps.Remotes)
			gitGroup.POST("/repos/:repoId/remotes", gitOps.AddRemote)
			gitGroup.POST("/repos/:repoId/remotes/update", gitOps.UpdateRemote)
			gitGroup.POST("/repos/:repoId/remotes/delete", gitOps.DeleteRemote)
			gitGroup.GET("/repos/:repoId/outgoing", gitOps.Outgoing)
			gitGroup.GET("/repos/:repoId/commit-files", gitOps.CommitFiles)
			gitGroup.POST("/repos/:repoId/push-to", gitOps.PushTo)
			gitGroup.POST("/repos/:repoId/push-to/force", gitOps.ForcePushTo)
			gitGroup.GET("/repos/:repoId/ls", gitOps.LsDir)
			gitGroup.GET("/repos/:repoId/blame", gitOps.Blame)
			gitGroup.POST("/repos/:repoId/fs", gitOps.FsOp)
			gitGroup.GET("/repos/:repoId/grep", gitOps.Grep)
			gitGroup.GET("/repos/:repoId/files", gitOps.Files)
			gitGroup.GET("/repos/:repoId/symbols", gitOps.Symbols)

			// CR + QA Hub MR Radar / Inbox (CR_QA_P0_PLAN P0.c): needs the
			// Git and Jira connection handlers, so it lives with them.
			qaRadarH := handlers.NewQARadarHandler(db, gitRemoteH, jiraConnH)
			api.GET("/qa/radar", qaRadarH.Radar)
			api.GET("/qa/inbox", qaRadarH.Inbox)
			api.PUT("/qa/links/:id/mine", qaRadarH.PutMine)
			api.POST("/qa/links/:id/webhook/install", qaRadarH.InstallWebhook)
			api.POST("/qa/links/:id/webhook/setup", qaRadarH.SetupWebhook)
			qaPropH := handlers.NewQAProposalHandler(db, dbCipher)
			api.GET("/qa/proposals", qaPropH.List)
			api.POST("/qa/proposals", qaPropH.Create)
			api.GET("/qa/proposals/:id/request", qaPropH.Request)
			api.POST("/qa/proposals/:id/resolve", qaPropH.Resolve)
			api.GET("/qa/agent-setup-policy", qaPropH.GetAgentPolicy)
			api.PUT("/qa/agent-setup-policy", qaPropH.PutAgentPolicy)
			api.GET("/qa/review-queue", qaRadarH.ReviewQueue)
			api.POST("/qa/reviews/claim", qaRadarH.Claim)
			api.GET("/qa/mr-context", qaRadarH.MRContext)
			api.GET("/qa/reviews", qaRadarH.ListReviews)
			api.GET("/qa/reviews/:id", qaRadarH.GetReview)
			api.POST("/qa/reviews/:id/submit", qaRadarH.Submit)
			api.PATCH("/qa/reviews/:id/findings/:fid", qaRadarH.Decide)
			api.POST("/qa/reviews/:id/findings/:fid/thread", qaRadarH.FindingThread)
			api.POST("/qa/reviews/:id/discard", qaRadarH.Discard)
			api.POST("/qa/reviews/:id/post", qaRadarH.Post)
			api.POST("/qa/reviews/:id/finish", qaRadarH.Finish)
			api.GET("/qa/verify-context", qaRadarH.VerifyContext)
			api.GET("/qa/round-context", qaRadarH.RoundContext)
			api.GET("/qa/rules/effective", qaRadarH.EffectiveRules)
			api.POST("/qa/rounds/:id/submit", qaRadarH.SubmitRound)
			api.GET("/qa/mr-timeline", qaRadarH.MRTimeline)
			api.GET("/qa/links/lookup", qaRadarH.LinkLookup)
			api.GET("/qa/verifications", qaRadarH.ListVerifications)
			api.GET("/qa/threads", qaRadarH.Threads)
			api.POST("/qa/verifications/:id/submit", qaRadarH.SubmitVerification)
			api.POST("/qa/verifications/:id/apply", qaRadarH.ApplyVerification)
			api.POST("/qa/verifications/:id/rerun", qaRadarH.RerunVerification)
			api.GET("/qa/mr-tests", qaRadarH.MRTests)
			api.POST("/qa/mr-tests/run", qaRadarH.RunMRTests)
			api.POST("/qa/mr-tests/post", qaRadarH.PostMRTestResults)
			api.POST("/qa/defects/:id/jira", qaRadarH.DefectToJira)
			qaChannels := handlers.NewQAChannels(db, dbCipher)
			qaWebhookH.SetChannels(qaChannels)
			qaAutoH.SetChannels(qaChannels)
			api.GET("/qa/channels", qaChannels.List)
			api.POST("/qa/channels", qaChannels.Create)
			api.PUT("/qa/channels/:id", qaChannels.Update)
			api.DELETE("/qa/channels/:id", qaChannels.Delete)
			api.POST("/qa/channels/:id/test", qaChannels.Test)
		}
	}

	// MCP (Model Context Protocol) support — Patchman acts as an MCP
	// server so external AI clients (Claude, MCP Inspector) can drive the
	// same CRUD surface a user has by hand.
	//
	// Token management lives under the regular JWT-protected /api group:
	// a signed-in user mints/lists/revokes personal access tokens here.
	mcpTokenH := handlers.NewMCPTokenHandler(db)
	api.POST("/mcp/tokens", mcpTokenH.Create)
	api.GET("/mcp/tokens", mcpTokenH.List)
	api.PATCH("/mcp/tokens/:id", mcpTokenH.UpdateScopes)
	api.DELETE("/mcp/tokens/:id", mcpTokenH.Delete)

	// Desktop terminal — plain login-shell PTYs, one WebSocket per tab. Desktop
	// only (the handler 403s on a hosted BE); registered outside the cipher-gated
	// blocks since it needs no secrets. WebSocket, OUR stdin/stdout framing.
	terminalH := handlers.NewTerminalHandler(cfg.IsEmbedded())
	api.GET("/terminal/status", terminalH.Status)
	api.GET("/terminal/shell", terminalH.Shell)
	api.GET("/terminal/history", terminalH.History)

	// Local (this-device) MCP discovery status for the desktop FE's "Local"
	// card. Embedded-only: the hosted server has no discovery file and no
	// staged bridge, so the route simply isn't registered there (404).
	if cfg.IsEmbedded() {
		mcpLocalH := handlers.NewMCPLocalHandler(bridgePath)
		api.GET("/mcp/local", mcpLocalH.Get)

		// Cloud session handoff: the desktop FE posts the signed-in user's cloud
		// token here (loopback, RAM-only) so the whiteboard MCP tools can act on
		// the hosted BE as the user. Embedded-only; never on the hosted server.
		// See WHITEBOARD_UNIFIED_LOCAL_RFC.md.
		cloudSessionH := handlers.NewCloudSessionHandler()
		api.POST("/cloud-session", cloudSessionH.Set)
		api.DELETE("/cloud-session", cloudSessionH.Clear)
	}

	// The MCP transport endpoint itself is NOT under the JWT group — it
	// authenticates via the MCP personal access token (Authorization:
	// Bearer pmcp_…) and then runs every tool call in-process as that
	// user. Stateless + JSON responses keep it simple and curl-friendly
	// while remaining compatible with Inspector and Claude.
	patchmcp.SetEmbedded(cfg.IsEmbedded())
	handlers.SetEmbeddedMode(cfg.IsEmbedded())
	// BigQuery: an admin ceiling no per-user / per-connection scan limit can
	// exceed (e.g. "100GB"); unset = none (GOOGLE_CLOUD_RFC.md ADR-3).
	handlers.SetBigQueryCeiling(handlers.ParseByteSize(os.Getenv("BIGQUERY_MAX_BYTES_CEILING")))
	// BIGQUERY_API_BASE points BigQuery at an emulator / test server instead
	// of Google (no Google auth is sent then). Unset in real use.
	if base := strings.TrimSpace(os.Getenv("GITHUB_API_BASE")); base != "" {
		log.Printf("github: using %s instead of the GitHub API (GITHUB_API_BASE)", base)
		handlers.SetGitHubAPIBase(base)
	}
	if base := strings.TrimSpace(os.Getenv("BIGQUERY_API_BASE")); base != "" {
		log.Printf("bigquery: using %s instead of Google (BIGQUERY_API_BASE)", base)
		dbquery.UseBigQueryEndpoint(strings.TrimRight(base, "/"), &http.Client{Timeout: 5 * time.Minute})
	}
	mcpServerFor := func(req *http.Request) *mcpsdk.Server {
		userID, _ := req.Context().Value(mcpUserCtxKey{}).(string)
		if userID == "" {
			return nil
		}
		scopes, _ := req.Context().Value(mcpScopesCtxKey{}).(*string)
		agent, _ := req.Context().Value(mcpAgentCtxKey{}).(string)
		project, _ := req.Context().Value(mcpProjectCtxKey{}).(string)
		isInit, _ := req.Context().Value(mcpInitCtxKey{}).(bool)
		lean := patchmcp.IsLeanMode(req.URL.Query().Get("tools")) || patchmcp.IsLeanMode(req.Header.Get(patchmcp.ToolsModeHeader))
		return patchmcp.BuildServerWith(r, cfg.JWTSecret, userID, mcpscope.Parse(scopes), agent, project, isInit, lean)
	}
	mcpStream := mcpsdk.NewStreamableHTTPHandler(mcpServerFor, &mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	// The same endpoint answering as an SSE stream (X-PatchMan-Stream: 1, sent
	// by the stdio bridge): progress notifications reach the client while a
	// long tool call runs. JSON stays the default for curl / other clients.
	mcpStreamSSE := mcpsdk.NewStreamableHTTPHandler(mcpServerFor, &mcpsdk.StreamableHTTPOptions{Stateless: true})
	r.Any("/api/mcp", func(c *gin.Context) {
		tok, ok := handlers.ResolveMCPTokenInfo(db, parseBearer(c.GetHeader("Authorization")))
		userID, scopes := tok.UserID, tok.Scopes
		if !ok {
			// NB: deliberately no WWW-Authenticate header. This endpoint
			// authenticates with a static MCP personal access token, not
			// OAuth. Advertising "Bearer" here makes spec-compliant MCP
			// clients (Inspector, Claude) kick off OAuth discovery against
			// /.well-known/oauth-* — which 404s and breaks the connect
			// flow. Returning a plain 401 keeps clients on token auth.
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid or missing MCP token"})
			return
		}
		// The agent names itself only on initialize (MCP is stateless here):
		// keep that name on the token so later tool calls can sign with it.
		agent := tok.ClientName
		isInit := false
		if name, ok := mcpInitializeClient(c); ok {
			isInit = true
			agent = name
			handlers.RecordMCPClient(db, tok.ID, name)
		}
		// A bridge (≥1.56) names its own agent on every message: several
		// agents share the desktop's token, so the token's last name could be
		// another one's.
		if name := patchmcp.AgentName(c.GetHeader(patchmcp.ClientNameHeader), c.GetHeader(patchmcp.ClientTitleHeader)); name != "" {
			agent = name
		}
		ctx := context.WithValue(c.Request.Context(), mcpUserCtxKey{}, userID)
		ctx = context.WithValue(ctx, mcpScopesCtxKey{}, scopes)
		ctx = context.WithValue(ctx, mcpAgentCtxKey{}, agent)
		ctx = context.WithValue(ctx, mcpProjectCtxKey{}, patchmcp.CleanProject(c.GetHeader(patchmcp.ProjectHeader)))
		ctx = context.WithValue(ctx, mcpInitCtxKey{}, isInit)
		if c.GetHeader("X-PatchMan-Stream") == "1" {
			mcpStreamSSE.ServeHTTP(c.Writer, c.Request.WithContext(ctx))
			return
		}
		mcpStream.ServeHTTP(c.Writer, c.Request.WithContext(ctx))
	})

	// Realtime live-sync WebSocket. Mounted with JWTAuth only (no Audit,
	// no ActAsUser) — Upgrade requests skip CORS preflight and the
	// auditing layer would log a row for every long-lived connection
	// which has no business value. Token arrives via the `?token=`
	// query fallback already supported by JWTAuth (browser WebSocket
	// API can't set custom headers on the Upgrade).
	realtimeHandler := handlers.NewRealtimeHandler(cfg.RealtimeAllowedOrigins)
	r.GET("/api/realtime", authMW, realtimeHandler.Subscribe)

	// WebSocket Client
	wsHandler := handlers.NewWebSocketHandler()
	api.POST("/ws/connect", wsHandler.Connect)
	api.POST("/ws/send/:connectionId", wsHandler.Send)
	api.POST("/ws/disconnect/:connectionId", wsHandler.Disconnect)
	api.GET("/ws/history/:connectionId", wsHandler.History)

	// WebSocket stream (no auth — browser WS can't send headers, connectionId acts as token)
	r.GET("/api/ws/stream/:connectionId", wsHandler.Stream)

	// Load Testing
	loadTestHandler := handlers.NewLoadTestHandler(db)
	api.POST("/load-tests", loadTestHandler.Create)
	api.GET("/load-tests", loadTestHandler.List)
	api.GET("/load-tests/:id", loadTestHandler.Get)
	api.GET("/load-tests/:id/live", loadTestHandler.LiveResults)
	api.POST("/load-tests/:id/cancel", loadTestHandler.Cancel)
	api.DELETE("/load-tests/:id", loadTestHandler.Delete)

	// SSE Client
	sseHandler := handlers.NewSSEHandler()
	api.POST("/sse/connect", sseHandler.Connect)
	api.GET("/sse/connect", sseHandler.ConnectGET)

	// Sync (offline → online data push for freshly registered users)
	syncHandler := handlers.NewSyncHandler(db)
	api.POST("/sync/initial-push", syncHandler.InitialPush)
	// Forward endpoints receive per-event writes mirrored from a user's
	// embedded BE when they execute requests/test-runs locally but want
	// the records stored on the remote (source-of-truth) BE.
	api.POST("/sync/forward/history", syncHandler.ForwardHistory)
	api.POST("/sync/forward/test-runs", syncHandler.ForwardTestRun)

	// GitLab integration — OAuth account linking + typed GitLab calls.
	// Disabled (logged + skipped) when env credentials are missing so dev
	// boxes without integration setup don't fail to start.
	// gitH was constructed once above (shared with the Git tool's remote-read
	// surface). Register the OAuth account-linking + typed GitLab routes when
	// it's available; otherwise log the enable hint.
	if gitH != nil {
		gi := api.Group("/integrations/gitlab")
		gi.POST("/oauth/start", gitH.Start)
		gi.POST("/oauth/callback", gitH.Callback)
		gi.GET("", gitH.Status)
		gi.DELETE("", gitH.Disconnect)
		gi.GET("/token", gitH.Token) // short-lived token for local clone/push (Git tool)
		gi.POST("/import", gitH.Import)
		gi.GET("/collections/:id/binding", gitH.Binding)
		gi.POST("/collections/:id/refresh", gitH.Refresh)
		gi.POST("/collections/:id/push", gitH.Push)
	} else {
		log.Printf("GitLab integration disabled: set GITLAB_OAUTH_CLIENT_ID/SECRET + GITLAB_TOKEN_ENC_KEY to enable")
	}

	// API Documentation (Scalar UI - no auth)
	docsHandler := handlers.NewDocsHandler()
	r.GET("/api/docs", docsHandler.ScalarUI)
	r.GET("/api/docs/openapi.json", docsHandler.OpenAPISpec)

	// Public discovery — no auth. A desktop client that received a
	// `patchman://connect?backend=…` deep link (or typed a URL into the
	// first-run connect screen) fetches this to confirm the backend is
	// reachable and label the remote without the user typing a name.
	// Returned unwrapped (no {data} envelope) so a raw fetch reads it directly.
	r.GET("/api/config", func(c *gin.Context) {
		// Tenant values a client resolves AFTER picking this backend, so an
		// open-source build needn't bake them. The client caches the last
		// value and keeps using it when the backend is unreachable.
		gitlabHost := ""
		if u, err := url.Parse(cfg.GitLabBaseURL); err == nil {
			gitlabHost = u.Host
		}
		emailDomain := ""
		if len(cfg.AllowedEmailDomains) > 0 {
			emailDomain = cfg.AllowedEmailDomains[0] // already bare + lowercased
		}
		// The FE web host — used to build shareable public links (e.g. a
		// no-account whiteboard link) that must open in a browser, not the
		// desktop shell. Reuses the auth redirect allowlist's first entry so
		// there's no separate env to configure and it stays tenant-safe.
		webOrigin := ""
		if len(cfg.AllowedRedirectOrigins) > 0 {
			webOrigin = strings.TrimRight(cfg.AllowedRedirectOrigins[0], "/")
		}
		c.JSON(http.StatusOK, gin.H{
			"webOrigin": webOrigin,
			// `service` is the identity marker a client uses to confirm this is
			// really a PatchMan backend (not just any URL that returns 200) —
			// and `apiVersion` is the contract version it checks against its own
			// supported range to refuse an incompatible backend up front.
			"service":                "patchman",
			"apiVersion":             apicontract.Version,
			"name":                   cfg.AppName,
			"version":                buildVersion,
			"gitlabHostname":         gitlabHost,
			"emailDomainPlaceholder": emailDomain,
			// false = no GITLAB_TOKEN_ENC_KEY: this server stores no
			// connections (DB / ES / Git / LLM…); clients warn instead of
			// letting writes 404.
			"connectionsEnabled": tokenKey != "",
		})
	})

	// Mock catch-all (no auth). The full path after `/mock/` is matched as
	// a single capture so multi-segment user-namespaced prefixes
	// (`jane.doe/test`) survive routing — the handler then walks
	// segments to pick the longest registered prefix.
	mockCatchAll := handlers.NewMockCatchAllHandler(db)
	r.Any("/mock/*fullpath", mockCatchAll.Handle)

	// JSON 404 for anything unmatched. Gin's default writes plain-text
	// "404 page not found", which breaks JSON-only clients — notably MCP
	// clients probing /.well-known/oauth-* endpoints, whose JSON parser
	// chokes on the plain-text body. A valid JSON 404 lets them fall back
	// to token auth cleanly.
	r.NoRoute(func(c *gin.Context) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	})

	// CR + QA scheduled test runs and channel digests (non-LLM jobs).
	qaAutoH.Start()

	addr := cfg.Listen()
	// Bind explicitly BEFORE writing the discovery file so there is no
	// listen/announce race: once net.Listen returns, the kernel accepts
	// connections into the backlog, so a bridge that reads the file and
	// dials immediately can't beat the listener into existence. (This is
	// equivalent to the old r.Run(addr)=http.ListenAndServe, just split so
	// the file names a port that is already bound.)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("Failed to bind %s: %v", addr, err)
	}
	// PATCHMAN_NO_MCP_DISCOVERY=1 keeps a scratch / test embedded backend out
	// of the machine-wide discovery file, so the user's MCP bridges stay on
	// their real PatchMan (a scratch BE once took them over, 2026-11-17).
	if cfg.IsEmbedded() && os.Getenv("PATCHMAN_NO_MCP_DISCOVERY") == "1" {
		log.Printf("mcp: discovery file disabled (PATCHMAN_NO_MCP_DISCOVERY=1)")
	} else if cfg.IsEmbedded() {
		disco := mcpdisco.Info{
			URL:       "http://" + normalizeHost(addr) + "/api/mcp",
			Token:     localToken,
			PID:       os.Getpid(),
			StartedAt: time.Now().UTC(),
			Version:   buildVersion,
		}
		if derr := mcpdisco.Write(disco); derr != nil {
			log.Printf("mcp: could not write discovery file: %v", derr) // non-fatal
		}
		// Self-heal: if another PatchMan (a second instance, a crashed run)
		// leaves the file missing or pointing at a dead backend, this one
		// re-announces itself within seconds — bridges re-read per message.
		go mcpdisco.Keep(context.Background(), disco, 5*time.Second)
		installDiscoveryCleanup() // best-effort SIGINT/SIGTERM removal of our own entry
	}
	log.Printf("PatchMan API server starting in %s mode on %s (driver=%s)", cfg.Mode, addr, cfg.DBDriver)
	if err := http.Serve(ln, r); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}

// ensureEmbeddedCipherKey returns a stable base64 AES-256 key for the
// TokenCipher when the embedded BE has none configured. Order:
//  1. `<db>.cipher.key` (0600) when present — an existing file always wins,
//     even over a differing envKey, so stored secrets stay decryptable;
//  2. envKey — the desktop shell's Keychain copy (DESKTOP_SECURITY_RFC L5),
//     never written to disk;
//  3. `<db>.cipher.key.bak` — left by the Keychain migration, used when the
//     Keychain can't be read (e.g. a dev build with another signature);
//  4. a fresh 32-byte key written to `<db>.cipher.key` (first run, no shell).
//
// `<db>.cipher.kid` pins which key this DB's secrets were sealed with (a
// SHA-256 fingerprint, not secret). Once it exists, sources 2–4 are only
// used when they match it: a wrong or lost Keychain key never replaces the
// real one, and no new key is minted over existing secrets — the BE then
// starts without the cipher (secret-backed tools stay off) instead of
// sealing new data with a key the old data can't be read with. This is what
// makes deleting the key file safe.
func ensureEmbeddedCipherKey(dbPath, envKey string) (string, error) {
	keyPath := dbPath + ".cipher.key"
	kidPath := dbPath + ".cipher.kid"
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	kid := read(kidPath)
	pin := func(k string) (string, error) {
		if kid == "" {
			_ = os.WriteFile(kidPath, []byte(cipherKeyID(k)), 0o600)
		}
		return k, nil
	}
	if s := read(keyPath); s != "" {
		if envKey != "" && envKey != s {
			log.Printf("embedded: Keychain cipher key differs from %s — using the file", keyPath)
		}
		if kid != "" && cipherKeyID(s) != kid {
			log.Printf("embedded: %s does not match %s — using the file", keyPath, kidPath)
		}
		return pin(s)
	}
	matches := func(k string) bool { return kid == "" || cipherKeyID(k) == kid }
	if envKey != "" {
		if matches(envKey) {
			return pin(envKey)
		}
		log.Printf("embedded: Keychain cipher key does not match %s — ignored", kidPath)
	}
	if s := read(keyPath + ".bak"); s != "" {
		if matches(s) {
			return pin(s)
		}
		log.Printf("embedded: %s.bak does not match %s — ignored", keyPath, kidPath)
	}
	if kid != "" {
		return "", fmt.Errorf("cipher key for this database not found (Keychain unreadable and no %s) — secret-backed tools disabled", keyPath)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	encoded := base64.StdEncoding.EncodeToString(raw[:])
	if err := os.WriteFile(keyPath, []byte(encoded), 0o600); err != nil {
		return "", err
	}
	return pin(encoded)
}

// cipherKeyID is the non-secret fingerprint stored in `<db>.cipher.kid`.
func cipherKeyID(k string) string {
	sum := sha256.Sum256([]byte("patchman-cipher-kid:" + strings.TrimSpace(k)))
	return hex.EncodeToString(sum[:16])
}

// mcpLocalTokenName is the fixed marker name for the embedded local user's
// MCP token row. EnsureLocalMCPToken keys on it so regeneration updates the
// same row rather than orphaning old ones.
const mcpLocalTokenName = "Local (desktop bridge)"

// embeddedOrigins: PATCHMAN_ALLOWED_ORIGINS (dev servers) captured before
// the env var is dropped; plugin UI may be framed by them too.
var embeddedOrigins []string

func embeddedExtraOrigins() []string {
	var out []string
	for _, o := range embeddedOrigins {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" && !strings.ContainsAny(o, " ;,") {
			out = append(out, o)
		}
	}
	return out
}

// pluginOptions: dev install only on the desktop sidecar with
// PATCHMAN_PLUGIN_DEV=1; the server never installs unsigned plugins and
// gives private:true rules no private range (RFC §15).
func pluginOptions(cfg *config.Config) pluginapi.Options {
	o := pluginapi.Options{RestrictPrivate: !cfg.IsEmbedded()}
	if !cfg.IsEmbedded() {
		// Hosted: the private ranges plugins may reach (admin-set CIDRs,
		// comma-separated). Empty = none.
		for _, c := range strings.Split(os.Getenv("PLUGIN_PRIVATE_CIDRS"), ",") {
			if c = strings.TrimSpace(c); c == "" {
				continue
			}
			if p, err := netip.ParsePrefix(c); err == nil {
				o.PrivateAllow = append(o.PrivateAllow, p.Masked())
			} else {
				log.Printf("PLUGIN_PRIVATE_CIDRS: ignoring %q: %v", c, err)
			}
		}
	}
	// Trusted publisher keys from the environment: "Name=base64key,Name2=…".
	for _, entry := range strings.Split(os.Getenv("PATCHMAN_PLUGIN_TRUSTED_KEYS"), ",") {
		name, key, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok {
			continue
		}
		if k, err := pkgsig.ParsePublicKey(key); err == nil {
			o.EnvTrustedKeys = append(o.EnvTrustedKeys, pkgsig.TrustedKey{KeyID: pkgsig.KeyID(k), Name: strings.TrimSpace(name), Key: k})
		} else {
			log.Printf("PATCHMAN_PLUGIN_TRUSTED_KEYS: ignoring %q: %v", name, err)
		}
	}
	if cfg.IsEmbedded() {
		o.Manage = true
		o.DevInstall = os.Getenv("PATCHMAN_PLUGIN_DEV") == "1"
		if cfg.DBPath != "" {
			o.CacheDir = filepath.Join(filepath.Dir(cfg.DBPath), "plugin-cache")
		}
	}
	return o
}

// ensureLocalMCPToken provisions a STABLE pmcp_ token for the embedded local
// user so the stdio bridge authenticates against /api/mcp without the user
// minting one by hand. The plaintext is persisted next to the SQLite DB as
// <db>.mcp.token (0600) — mirroring ensureEmbeddedCipherKey — and returned so
// main can write it into the discovery file (the only recoverable copy). The
// matching hashed row is upserted so ResolveMCPToken accepts it.
func ensureLocalMCPToken(db *gorm.DB, dbPath string) (string, error) {
	tokPath := dbPath + ".mcp.token"
	raw := ""
	if b, err := os.ReadFile(tokPath); err == nil {
		raw = strings.TrimSpace(string(b))
	}
	// Regenerate when the file is absent, empty, or doesn't look like a pmcp_
	// token — a truncated/garbage file must not crash-loop the sidecar boot
	// (EnsureLocalMCPToken slices the prefix).
	if len(raw) < 13 || !strings.HasPrefix(raw, "pmcp_") {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		raw = "pmcp_" + hex.EncodeToString(buf)
		if err := os.WriteFile(tokPath, []byte(raw), 0o600); err != nil {
			return "", err
		}
	}
	if err := handlers.EnsureLocalMCPToken(db, middleware.LocalUserID, raw, mcpLocalTokenName); err != nil {
		return "", err
	}
	return raw, nil
}

// normalizeHost guarantees the discovery URL carries a concrete loopback
// host:port even when the bind address omitted the host (":8080") or used a
// wildcard — the bridge only ever dials loopback. Embedded mode always binds
// an explicit 127.0.0.1:<port>, so this is defensive.
func normalizeHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// installDiscoveryCleanup removes the discovery file on a catchable exit
// signal. The Tauri shell kills the sidecar with SIGKILL (uncatchable), so
// this mainly covers `go run`/dev and any future graceful shutdown.
// Correctness does NOT depend on it: overwrite-on-start heals staleness and
// the bridge's dial check is the authoritative liveness signal.
func installDiscoveryCleanup() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-ch
		// Only our own entry: another PatchMan may have announced itself
		// since (a second instance must not cut the running app off).
		_ = mcpdisco.RemoveIfOwner(os.Getpid())
		os.Exit(0)
	}()
}

// ensureLocalUser creates the synthetic user row the embedded backend ties
// every record to. Idempotent — on startup we upsert by primary key.
func ensureLocalUser(db *gorm.DB) error {
	var existing models.User
	err := db.Where("id = ?", middleware.LocalUserID).First(&existing).Error
	if err == nil {
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	user := models.User{
		ID:    middleware.LocalUserID,
		Email: "local@patchman.local",
		Name:  "Local User",
		// Password is never used — LocalUserAuth bypasses the login flow.
		Password: "-",
	}
	return db.Create(&user).Error
}
