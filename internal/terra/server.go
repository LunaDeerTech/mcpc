package terra

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/agent"
	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed assets/install.sh assets/install.ps1
var embeddedInstallScript embed.FS

const defaultVersion = "0.5.4"

type Config struct {
	ListenAddr       string
	PublicURL        string
	AdminPassword    string
	DataPath         string
	LunaArtifactsDir string
	Version          string
	Web              fs.FS
}

type Server struct {
	cfg          Config
	store        *store.Store
	auth         *auth.Service
	broker       *agent.Broker
	router       http.Handler
	mcp          *mcp.StreamableHTTPHandler
	mcpSchemas   *mcp.SchemaCache
	close        sync.Once
	updates      *lunaUpdateRunner
	agentRateMu  sync.Mutex
	agentRate    map[string]agentRateEntry
	auditQueue   chan auditEnvelope
	auditCancel  context.CancelFunc
	auditDone    chan struct{}
	auditPending atomic.Int64
	auditDropped atomic.Uint64
	auditFailed  atomic.Uint64
	auditMu      sync.RWMutex
	auditClosed  bool
}

type agentRateEntry struct {
	started time.Time
	count   int
}

type claimsContextKey struct{}

func New(cfg Config) (*Server, error) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":8080"
	}
	if cfg.DataPath == "" {
		cfg.DataPath = filepath.Join("data", "mcpc.db")
	}
	if cfg.Version == "" {
		cfg.Version = defaultVersion
	}
	if cfg.LunaArtifactsDir == "" {
		cfg.LunaArtifactsDir = filepath.Join("artifacts", "luna")
	}
	if strings.TrimSpace(cfg.PublicURL) == "" {
		return nil, errors.New("MCPC_PUBLIC_URL is required")
	}
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if cfg.AdminPassword == "" {
		return nil, errors.New("MCPC_ADMIN_PASSWORD is required")
	}
	s, err := store.Open(cfg.DataPath)
	if err != nil {
		return nil, err
	}
	a, err := auth.New(s, cfg.PublicURL, cfg.AdminPassword)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	t := &Server{cfg: cfg, store: s, auth: a, broker: agent.NewBroker(s), agentRate: make(map[string]agentRateEntry)}
	// Stateless MCP servers re-register the same tool types on every request.
	// Share the SDK's concurrency-safe cache so schema reflection/resolution is
	// done once per type rather than for every concurrent request.
	t.mcpSchemas = mcp.NewSchemaCache()
	t.updates = newLunaUpdateRunner()
	t.startAuditWorkers()
	t.mcp = mcp.NewStreamableHTTPHandler(t.newMCPServer, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
	t.router = t.routes()
	return t, nil
}

func (s *Server) Close() error {
	var err error
	s.close.Do(func() {
		s.updates.close()
		s.broker.Close()
		if s.auditQueue != nil {
			s.auditMu.Lock()
			s.auditClosed = true
			close(s.auditQueue)
			s.auditMu.Unlock()
			defer s.auditCancel()
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-s.auditDone:
				timer.Stop()
			case <-timer.C:
				s.auditCancel()
				if s.auditPending.Load() > 0 {
					log.Printf("audit worker did not drain within 2s pending=%d", s.auditPending.Load())
				}
			}
		}
		err = s.store.Close()
	})
	return err
}

func (s *Server) Store() *store.Store   { return s.store }
func (s *Server) Auth() *auth.Service   { return s.auth }
func (s *Server) Broker() *agent.Broker { return s.broker }
func (s *Server) Handler() http.Handler { return s.router }
func (s *Server) Backup(path string) error {
	return s.store.Backup(path)
}

type auditEnvelope struct {
	record     store.AuditRecord
	enqueuedAt time.Time
}

const (
	auditQueueCapacity = 1024
	auditBatchSize     = 128
)

func (s *Server) startAuditWorkers() {
	s.auditQueue = make(chan auditEnvelope, auditQueueCapacity)
	s.auditDone = make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	s.auditCancel = cancel
	go func() {
		defer close(s.auditDone)
		ticker := time.NewTicker(store.AuditPruneInterval)
		defer ticker.Stop()
		for {
			select {
			case envelope, ok := <-s.auditQueue:
				if !ok {
					return
				}
				if ctx.Err() != nil {
					s.auditPending.Add(-1)
					continue
				}
				// Acquire the sole SQLite connection once for a bounded batch.
				// One acquisition per event lets concurrent business queries
				// starve this worker and overflow the queue under moderate load.
				batch := []auditEnvelope{envelope}
			collect:
				for len(batch) < auditBatchSize {
					select {
					case next, ok := <-s.auditQueue:
						if !ok {
							break collect
						}
						batch = append(batch, next)
					default:
						break collect
					}
				}
				records := make([]store.AuditRecord, len(batch))
				for i, item := range batch {
					item.record.AuditQueueDelayMS = time.Since(item.enqueuedAt).Milliseconds()
					records[i] = item.record
				}
				persistCtx, persistCancel := context.WithTimeout(ctx, 2*time.Second)
				persistStarted := time.Now()
				err := s.store.RecordAuditEventsContext(persistCtx, records)
				persistCancel()
				if err != nil {
					failed := s.auditFailed.Add(uint64(len(batch)))
					log.Printf("audit persistence failed request_id=%s endpoint=%s events=%d failed_total=%d queue_delay_ms=%d persist_ms=%d error=%v", requestIDOrDash(envelope.record.RequestID), safeAuditValue(envelope.record.Endpoint), len(batch), failed, records[0].AuditQueueDelayMS, time.Since(persistStarted).Milliseconds(), err)
				}
				s.auditPending.Add(-int64(len(batch)))
			case <-ticker.C:
				pruneCtx, pruneCancel := context.WithTimeout(ctx, 2*time.Second)
				pruneStarted := time.Now()
				if err := s.store.PruneAuditEventsContext(pruneCtx, time.Now().UTC().Add(-store.AuditRetention)); err != nil {
					stats := s.store.DB().Stats()
					log.Printf("audit retention cleanup failed error=%v duration_ms=%d context_error=%v db_open=%d db_in_use=%d db_idle=%d db_wait_count=%d db_wait_ms=%d", err, time.Since(pruneStarted).Milliseconds(), pruneCtx.Err(), stats.OpenConnections, stats.InUse, stats.Idle, stats.WaitCount, stats.WaitDuration.Milliseconds())
				}
				pruneCancel()
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (s *Server) enqueueAudit(record store.AuditRecord) {
	s.auditMu.RLock()
	defer s.auditMu.RUnlock()
	if s.auditClosed {
		return
	}
	envelope := auditEnvelope{record: record, enqueuedAt: time.Now()}
	s.auditPending.Add(1)
	select {
	case s.auditQueue <- envelope:
	default:
		s.auditPending.Add(-1)
		dropped := s.auditDropped.Add(1)
		log.Printf("audit queue full; dropping event request_id=%s endpoint=%s dropped=%d", requestIDOrDash(record.RequestID), safeAuditValue(record.Endpoint), dropped)
	}
}

func (s *Server) flushAudit(ctx context.Context) error {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.auditPending.Load() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func oauthTimeoutMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isOAuthRequestPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		auth.NoStore(w)
		ctx, cancel := context.WithTimeout(r.Context(), auth.OAuthDatabaseTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isOAuthRequestPath(requestPath string) bool {
	return strings.HasPrefix(requestPath, "/oauth/") ||
		requestPath == "/.well-known/oauth-authorization-server" ||
		strings.HasPrefix(requestPath, "/.well-known/oauth-protected-resource/")
}

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(s.mcpDiagnosticsMiddleware)
	r.Use(middleware.Recoverer)
	// Keep the timeout and audit wrappers outside CORS so even handled
	// preflight requests are bounded and visible in the OAuth diagnostics.
	r.Use(oauthTimeoutMiddleware)
	r.Use(s.oauthAuditMiddleware)
	r.Use(s.publicCORS)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
			if !strings.HasPrefix(req.URL.Path, "/tunnel/") {
				w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'; object-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:")
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Body != nil && !strings.HasPrefix(req.URL.Path, "/tunnel/") {
				// A 1 MiB file is base64-encoded in JSON, so allow a little
				// protocol overhead while still rejecting unbounded requests.
				req.Body = http.MaxBytesReader(w, req.Body, 4<<20)
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	r.Get("/readyz", s.ready)

	r.Get("/.well-known/oauth-authorization-server", s.auth.AuthorizationServerMetadata)
	r.Get("/.well-known/oauth-protected-resource/mcp/{project_id}", func(w http.ResponseWriter, r *http.Request) {
		auth.NoStore(w)
		projectID := chi.URLParam(r, "project_id")
		if _, err := s.store.GetProjectContext(r.Context(), projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.NotFound(w, r)
			} else {
				auth.WriteOAuthError(w, r, auth.DatabaseOAuthError(r.Context(), err))
			}
			return
		}
		s.auth.ProtectedResource(w, r, projectID)
	})
	r.Get("/oauth/authorize", s.oauthAuthorizePage)
	r.Post("/oauth/authorize", s.auth.Authorization)
	r.Post("/oauth/token", s.auth.Token)
	r.Post("/oauth/register", s.auth.RegisterClient)
	r.Post("/oauth/revoke", s.auth.Revoke)

	r.Get("/login", s.frontendPage)
	r.Post("/login", s.auth.Login)
	r.Get("/logout", s.auth.Logout)
	r.Post("/logout", s.auth.Logout)

	r.Post("/agent/v1/enroll", s.enrollAgent)
	r.Get("/agent/v1/challenge", s.agentChallenge)
	r.Get("/agent/v1/connect", s.agentConnect)
	r.Get("/agent/v1/tunnel-stream", s.agentTunnelStream)
	r.Handle("/tunnel/{secret}", http.HandlerFunc(s.tunnelProxy))
	r.Handle("/tunnel/{secret}/*", http.HandlerFunc(s.tunnelProxy))

	r.Get("/install.sh", s.installScript)
	r.Get("/install.ps1", s.installPowerShellScript)
	r.Get("/downloads/luna/manifest", s.downloadManifest)
	r.Get("/downloads/luna/{os}/{arch}", s.downloadLuna)

	// A project MCP endpoint is stateless: each request creates an SDK server
	// containing only that project's tools and resource template.
	r.With(s.mcpAuth).Handle("/mcp/{project_id}", s.mcp)
	r.With(s.mcpAuth).Handle("/mcp/{project_id}/", s.mcp)

	// Session endpoints are intentionally public so the SPA can establish a
	// browser session before the authenticated API middleware is applied.
	r.Get("/api/v1/session", s.auth.Session)
	r.Post("/api/v1/session", s.auth.Session)
	r.Delete("/api/v1/session", s.auth.Session)
	r.Route("/api/v1", func(api chi.Router) {
		api.Use(s.auth.RequireSession)
		api.Get("/settings/oauth", s.getOAuthSettings)
		api.Put("/settings/oauth", s.updateOAuthSettings)
		api.Get("/overview", s.overview)
		api.Get("/lunas", s.listLunas)
		api.Post("/lunas", s.createLuna)
		api.Patch("/lunas/{luna_id}", s.renameLuna)
		api.Post("/lunas/{luna_id}", s.renameLuna)
		api.Delete("/lunas/{luna_id}", s.deleteLuna)
		api.Post("/lunas/{luna_id}/delete", s.deleteLuna)
		api.Post("/lunas/{luna_id}/rotate-token", s.rotateLunaToken)
		api.Post("/lunas/{luna_id}/revoke", s.revokeLuna)
		api.Patch("/lunas/{luna_id}/keep-awake", s.setLunaKeepAwake)
		api.Get("/lunas/{luna_id}/update", s.handleLunaUpdate)
		api.Post("/lunas/{luna_id}/update", s.handleLunaUpdate)
		api.Get("/lunas/{luna_id}/browse", s.browseLuna)
		api.Get("/projects", s.listProjects)
		api.Post("/projects", s.createProject)
		api.Patch("/projects/{project_id}", s.renameProject)
		api.Post("/projects/{project_id}", s.renameProject)
		api.Delete("/projects/{project_id}", s.deleteProject)
		api.Post("/projects/{project_id}/delete", s.deleteProject)
		api.Get("/projects/{project_id}/mcp-token", s.mcpTokenStatus)
		api.Post("/projects/{project_id}/mcp-token", s.issueMCPToken)
		api.Delete("/projects/{project_id}/mcp-token", s.revokeMCPToken)
		api.Get("/projects/{project_id}/mounts", s.listMounts)
		api.Post("/projects/{project_id}/mounts", s.addMount)
		api.Patch("/projects/{project_id}/mounts/{mount_id}", s.updateMount)
		api.Post("/projects/{project_id}/mounts/{mount_id}", s.updateMount)
		api.Delete("/projects/{project_id}/mounts/{mount_id}", s.deleteMount)
		api.Post("/projects/{project_id}/mounts/{mount_id}/delete", s.deleteMount)
		api.Get("/projects/{project_id}/tunnels", s.listProjectTunnels)
		api.Delete("/projects/{project_id}/tunnels/{tunnel_id}", s.closeProjectTunnel)
		api.Delete("/projects/{project_id}/tunnels/{tunnel_id}/delete", s.deleteProjectTunnel)
		api.Post("/projects/{project_id}/tunnels/{tunnel_id}/delete", s.deleteProjectTunnel)
		api.Get("/audit", s.listAudit)
	})

	r.With(s.auth.RequireSession).Get("/", s.frontendPage)
	r.With(s.auth.RequireSession).Get("/lunas", s.frontendPage)
	r.With(s.auth.RequireSession).Get("/lunas/{luna_id}", s.frontendPage)
	r.With(s.auth.RequireSession).Get("/projects", s.frontendPage)
	r.With(s.auth.RequireSession).Get("/projects/{project_id}", s.frontendPage)
	r.With(s.auth.RequireSession).Get("/audit", s.frontendPage)
	r.With(s.auth.RequireSession).Get("/settings", s.frontendPage)
	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		// Keep unknown API/protocol paths as API errors instead of serving the
		// SPA index, which makes client-side failures much easier to diagnose.
		for _, prefix := range []string{"/api", "/mcp", "/oauth", "/agent", "/downloads", "/tunnel", "/.well-known"} {
			if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
				auth.JSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
				return
			}
		}
		if s.cfg.Web == nil {
			http.NotFound(w, r)
			return
		}
		s.serveFrontend(w, r)
	})
	return r
}

// publicCORS uses the same host allowlist as OAuth callback validation to
// permit configured browser origins to read public MCP/OAuth responses.
func (s *Server) publicCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !corsPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		origin := r.Header.Get("Origin")
		w.Header().Add("Vary", "Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		settings, err := s.auth.OAuthSettings(r.Context())
		if err != nil {
			auth.NoStore(w)
			auth.JSON(w, http.StatusServiceUnavailable, map[string]string{"error": "settings_unavailable"})
			return
		}
		if !auth.CORSOriginAllowed(origin, settings.AllowedHosts) {
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, Last-Event-ID, Mcp-Protocol-Version, Mcp-Session-Id")
		w.Header().Set("Access-Control-Expose-Headers", "Last-Event-ID, Mcp-Session-Id, WWW-Authenticate, X-Request-ID")
		if isOAuthRequestPath(r.URL.Path) {
			auth.NoStore(w)
			w.Header().Set("Access-Control-Max-Age", "0")
		} else {
			w.Header().Set("Access-Control-Max-Age", "600")
		}

		if r.Method == http.MethodOptions {
			requestedMethod := r.Header.Get("Access-Control-Request-Method")
			if requestedMethod != "" && requestedMethod != http.MethodGet && requestedMethod != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func corsPath(requestPath string) bool {
	return requestPath == "/oauth/authorize" ||
		requestPath == "/oauth/register" ||
		requestPath == "/oauth/token" ||
		requestPath == "/oauth/revoke" ||
		strings.HasPrefix(requestPath, "/mcp/") ||
		strings.HasPrefix(requestPath, "/.well-known/")
}

func (s *Server) oauthAuthorizePage(w http.ResponseWriter, r *http.Request) {
	if _, err := s.auth.ValidateAuthorizationRequestContext(r.Context(), r.URL.Query()); err != nil {
		auth.NoStore(w)
		auth.WriteOAuthError(w, r, err)
		return
	}
	auth.NoStore(w)
	// Browsers apply form-action to the redirect after the consent POST too.
	// Permit only this validated callback origin, while keeping other pages
	// restricted to same-origin submissions.
	callback, _ := url.Parse(r.URL.Query().Get("redirect_uri"))
	origin := callback.Scheme + "://" + callback.Host
	if strings.ContainsAny(origin, "; \t\r\n") {
		http.Error(w, "invalid callback origin", http.StatusBadRequest)
		return
	}
	policy := w.Header().Get("Content-Security-Policy")
	w.Header().Set("Content-Security-Policy", strings.Replace(policy, "form-action 'self'", "form-action 'self' "+origin, 1))
	if s.cfg.Web == nil {
		s.auth.Authorization(w, r)
		return
	}
	s.serveFrontend(w, r)
}

// frontendPage serves the embedded Vue application for every user-facing
// route. The legacy template handlers remain available as a development
// fallback when a Server is constructed without Web (for example, by small
// package-level tests).
func (s *Server) frontendPage(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Web == nil {
		switch {
		case r.URL.Path == "/":
			s.dashboard(w, r)
		case r.URL.Path == "/login":
			s.auth.Login(w, r)
		case strings.HasPrefix(r.URL.Path, "/lunas/"):
			s.lunaPage(w, r)
		case strings.HasPrefix(r.URL.Path, "/projects/"):
			s.projectPage(w, r)
		default:
			http.NotFound(w, r)
		}
		return
	}
	s.serveFrontend(w, r)
}

func (s *Server) serveFrontend(w http.ResponseWriter, r *http.Request) {
	requestedPath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	requestPath := requestedPath
	if requestPath == "." || requestPath == "" || !fs.ValidPath(requestPath) {
		requestPath = "index.html"
	}
	data, err := fs.ReadFile(s.cfg.Web, requestPath)
	if err != nil {
		// Missing hashed assets must remain a real 404. Only extensionless
		// application routes fall back to index.html for Vue Router.
		if requestedPath == "assets" || strings.HasPrefix(requestedPath, "assets/") || path.Ext(requestedPath) != "" {
			http.NotFound(w, r)
			return
		}
		requestPath = "index.html"
		data, err = fs.ReadFile(s.cfg.Web, requestPath)
	}
	if err != nil {
		http.Error(w, "frontend unavailable", http.StatusInternalServerError)
		return
	}
	contentType := mime.TypeByExtension(path.Ext(requestPath))
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}
	w.Header().Set("Content-Type", contentType)
	if requestPath == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
		if r.URL.Path == "/oauth/authorize" {
			auth.NoStore(w)
			display, err := s.auth.AuthorizationDisplayContext(r.Context(), r.URL.Query())
			if err != nil {
				auth.WriteOAuthError(w, r, err)
				return
			}
			payload, _ := json.Marshal(display)
			element := append([]byte(`<script id="mcpc-oauth-context" type="application/json">`), payload...)
			element = append(element, []byte(`</script>`)...)
			if bytes.Contains(data, []byte("</head>")) {
				data = bytes.Replace(data, []byte("</head>"), append(element, []byte("</head>")...), 1)
			} else {
				data = append(element, data...)
			}
		}
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	_, _ = w.Write(data)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	// The SQLite driver's Ping executes SELECT 1. Read an actual table so
	// readiness also exercises the application's database, with a deadline.
	var hasProjects int
	if err := s.store.DB().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM projects)`).Scan(&hasProjects); err != nil {
		log.Printf("readiness failed error=%v", err)
		auth.JSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready", "version": s.cfg.Version})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]string{"status": "ready", "version": s.cfg.Version})
}

const auditCategoryOAuth = "oauth"

type oauthAuditWriter struct {
	http.ResponseWriter
	status      int
	body        bytes.Buffer
	outputBytes int64
}

func (w *oauthAuditWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *oauthAuditWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	original := p
	if w.status >= http.StatusBadRequest && w.body.Len() < 4096 {
		remaining := 4096 - w.body.Len()
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = w.body.Write(p)
	}
	n, err := w.ResponseWriter.Write(original)
	w.outputBytes += int64(n)
	return n, err
}

func (w *oauthAuditWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) oauthAuditMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isOAuthAuditEndpoint(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		started := time.Now()
		diagnostic := auth.NewOAuthDiagnostic()
		r = auth.WithOAuthDiagnostic(r, diagnostic)
		bodyCounter := &countingReadCloser{ReadCloser: r.Body}
		if r.Body != nil {
			r.Body = bodyCounter
		}
		requestID := safeAuditValue(middleware.GetReqID(r.Context()))
		if requestID != "" {
			w.Header().Set("X-Request-ID", requestID)
		}
		recorder := &oauthAuditWriter{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}

		grantType := oauthAuditFormValue(r, "grant_type")
		clientID := oauthAuditFormValue(r, "client_id")
		code, hasError := oauthAuditError(status, recorder.body.Bytes(), recorder.Header().Get("Location"))
		outcome := "ok"
		if hasError {
			outcome = "error"
		}
		if requestID == "" {
			requestID = safeAuditValue(r.Header.Get("X-Request-ID"))
		}
		clientIDHash := ""
		if clientID != "" {
			clientIDHash = store.HashSecret(clientID)
		}
		duration := time.Since(started)
		record := store.AuditRecord{
			Method:         r.Method,
			Category:       auditCategoryOAuth,
			Outcome:        outcome,
			Code:           code,
			Duration:       duration,
			InputBytes:     bodyCounter.bytes,
			OutputBytes:    recorder.outputBytes,
			RequestID:      requestID,
			Endpoint:       r.URL.Path,
			GrantType:      safeAuditValue(grantType),
			ClientIDHash:   clientIDHash,
			HTTPStatus:     status,
			DiagnosticCode: safeAuditValue(diagnostic.Code),
		}
		log.Printf("oauth request_id=%s endpoint=%s method=%s grant_type=%s client_id_hash=%s status=%d outcome=%s code=%s diagnostic_code=%s handler_ms=%d input_bytes=%d output_bytes=%d", requestIDOrDash(requestID), safeAuditValue(r.URL.Path), r.Method, safeAuditValue(grantType), clientIDHashOrDash(clientIDHash), status, outcome, safeAuditValue(code), safeAuditValue(diagnostic.Code), duration.Milliseconds(), bodyCounter.bytes, recorder.outputBytes)
		s.enqueueAudit(record)
	})
}

type countingReadCloser struct {
	io.ReadCloser
	bytes int64
}

func (r *countingReadCloser) Read(p []byte) (int, error) {
	if r.ReadCloser == nil {
		return 0, io.EOF
	}
	n, err := r.ReadCloser.Read(p)
	r.bytes += int64(n)
	return n, err
}

func oauthAuditFormValue(r *http.Request, key string) string {
	if r.PostForm != nil {
		if value := r.PostForm.Get(key); value != "" {
			return value
		}
	}
	if r.Form != nil {
		if value := r.Form.Get(key); value != "" {
			return value
		}
	}
	return r.URL.Query().Get(key)
}

func isOAuthAuditEndpoint(path string) bool {
	switch path {
	case "/oauth/authorize", "/oauth/register", "/oauth/token", "/oauth/revoke", "/.well-known/oauth-authorization-server":
		return true
	default:
		return strings.HasPrefix(path, "/.well-known/oauth-protected-resource/")
	}
}

func oauthAuditError(status int, body []byte, location string) (string, bool) {
	var payload struct {
		Error string `json:"error"`
	}
	if len(body) > 0 && json.Unmarshal(body, &payload) == nil && payload.Error != "" {
		return safeAuditValue(payload.Error), true
	}
	if location != "" {
		if parsed, err := url.Parse(location); err == nil {
			if code := parsed.Query().Get("error"); code != "" {
				return safeAuditValue(code), true
			}
		}
	}
	if status >= http.StatusBadRequest {
		return "http_" + strconv.Itoa(status), true
	}
	return "", false
}

func safeAuditValue(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 128 {
		value = value[:128]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, value)
}

func requestIDOrDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func clientIDHashOrDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func (s *Server) allowAgentRate(r *http.Request, prefix string, max int, window time.Duration) bool {
	key := prefix + ":" + r.RemoteAddr
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		key = prefix + ":" + host
	}
	now := time.Now()
	s.agentRateMu.Lock()
	defer s.agentRateMu.Unlock()
	if s.agentRate == nil {
		s.agentRate = make(map[string]agentRateEntry)
	}
	entry := s.agentRate[key]
	if entry.started.IsZero() || now.Sub(entry.started) >= window {
		entry = agentRateEntry{started: now}
	}
	entry.count++
	s.agentRate[key] = entry
	return entry.count <= max
}

func (s *Server) mcpAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dbCtx, cancel := context.WithTimeout(r.Context(), mcpAuthDatabaseTimeout)
		defer cancel()
		projectID := chi.URLParam(r, "project_id")
		if _, err := s.store.GetProjectContext(dbCtx, projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.NotFound(w, r)
			} else {
				mcpDatabaseUnavailable(w, r, "project", err)
			}
			return
		}
		resource := s.auth.ProjectResource(projectID)
		claims, err := s.auth.AuthenticateBearerContext(dbCtx, r, resource, "")
		cancel()
		if err != nil {
			if errors.Is(err, auth.ErrBearerDatabaseUnavailable) {
				mcpDatabaseUnavailable(w, r, "bearer", err)
				return
			}
			metadata := s.cfg.PublicURL + "/.well-known/oauth-protected-resource/mcp/" + url.PathEscape(projectID)
			challenge := `Bearer resource_metadata="` + metadata + `"`
			if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
				challenge += `, error="invalid_token", error_description="The access token is invalid or expired"`
			}
			challenge += `, scope="` + auth.ProjectMCPTokenScope() + `"`
			w.Header().Set("WWW-Authenticate", challenge)
			auth.JSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token", "error_description": err.Error()})
			return
		}
		ctx := context.WithValue(r.Context(), claimsContextKey{}, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) newMCPServer(r *http.Request) *mcp.Server {
	projectID := chi.URLParam(r, "project_id")
	claims, _ := r.Context().Value(claimsContextKey{}).(*auth.Claims)
	server := mcp.NewServer(&mcp.Implementation{Name: "mcpc-terra", Version: s.cfg.Version}, &mcp.ServerOptions{SchemaCache: s.mcpSchemas})
	addProjectTools(s, server, projectID, claims)
	if claims != nil && claims.Scopes["files.read"] {
		server.AddResourceTemplate(&mcp.ResourceTemplate{
			URITemplate: "mcpc://mount/{mount_id}/{+relative_path}",
			Name:        "mounted-file",
			Title:       "Mounted file",
			Description: "Read a complete file (up to 1 MiB). Separate path segments with / and percent-encode their names (including ? and #). Use read_file with offset/limit for larger files.",
		}, s.resourceReadHandler(projectID, claims))
	}
	server.AddReceivingMiddleware(mcpHTTPRequestContext(r.Context()), s.auditMCPMiddleware(projectID))
	return server
}

const (
	auditCategoryBusiness     = "business"
	auditCategoryHandshake    = "handshake"
	auditCategoryDiscovery    = "discovery"
	auditCategoryNotification = "notification"
	auditCategoryProtocol     = "protocol"
)

func auditCategory(method string) string {
	switch {
	case method == "tools/call" || method == "resources/read":
		return auditCategoryBusiness
	case method == "initialize":
		return auditCategoryHandshake
	case method == "tools/list" || method == "resources/list" || method == "resources/templates/list" || method == "prompts/list":
		return auditCategoryDiscovery
	case strings.HasPrefix(method, "notifications/"):
		return auditCategoryNotification
	default:
		return auditCategoryProtocol
	}
}

func validAuditCategory(category string) bool {
	switch category {
	case auditCategoryBusiness, auditCategoryHandshake, auditCategoryDiscovery, auditCategoryNotification, auditCategoryProtocol, auditCategoryOAuth:
		return true
	default:
		return false
	}
}

func auditJSONSummary(value any) (int64, string) {
	if value == nil {
		return 0, ""
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return 0, ""
	}
	digest := sha256.Sum256(raw)
	return int64(len(raw)), hex.EncodeToString(digest[:])
}

func auditMCPIdentity(method string, req mcp.Request) (tool, mountID string) {
	switch method {
	case "tools/call":
		request, ok := req.(*mcp.CallToolRequest)
		if !ok || request.Params == nil {
			return "", ""
		}
		tool = request.Params.Name
		var args struct {
			MountID string `json:"mount_id"`
		}
		if len(request.Params.Arguments) != 0 {
			_ = json.Unmarshal(request.Params.Arguments, &args)
		}
		return tool, args.MountID
	case "resources/read":
		request, ok := req.(*mcp.ReadResourceRequest)
		if !ok || request.Params == nil {
			return "", ""
		}
		return "mounted-file", resourceMountID(request.Params.URI)
	default:
		return "", ""
	}
}

func resourceMountID(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "mcpc" || u.Host != "mount" {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(parts) < 2 || parts[0] == "" {
		return ""
	}
	mountID, err := url.PathUnescape(parts[0])
	if err != nil {
		return ""
	}
	return mountID
}

func (s *Server) auditMCPMiddleware(projectID string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			started := time.Now()
			var input any
			if req != nil {
				input = req.GetParams()
			}
			inputBytes, inputSHA256 := auditJSONSummary(input)
			tool, mountID := auditMCPIdentity(method, req)

			result, callErr := next(ctx, method, req)
			outputBytes, outputSHA256 := auditJSONSummary(result)
			outcome, code := "ok", ""
			if callErr != nil {
				outcome = "error"
				var coded codedError
				if errors.As(callErr, &coded) {
					code = coded.code
				} else {
					var protocolErr *jsonrpc.Error
					if errors.As(callErr, &protocolErr) {
						code = strconv.FormatInt(protocolErr.Code, 10)
					} else {
						code = "MCP_ERROR"
					}
				}
			} else if toolResult, ok := result.(*mcp.CallToolResult); ok && toolResult.IsError {
				outcome = "error"
				code = "TOOL_ERROR"
			}
			if outcome == "error" || time.Since(started) >= 5*time.Second {
				log.Printf("mcp method request_id=%q method=%q outcome=%s code=%q duration_ms=%d", requestIDOrDash(safeAuditValue(middleware.GetReqID(ctx))), safeAuditValue(method), outcome, code, time.Since(started).Milliseconds())
			}
			s.enqueueAudit(store.AuditRecord{
				RequestID:    safeAuditValue(middleware.GetReqID(ctx)),
				ProjectID:    projectID,
				MountID:      mountID,
				Tool:         tool,
				Method:       method,
				Category:     auditCategory(method),
				Outcome:      outcome,
				Code:         code,
				Duration:     time.Since(started),
				InputBytes:   inputBytes,
				OutputBytes:  outputBytes,
				InputSHA256:  inputSHA256,
				OutputSHA256: outputSHA256,
			})
			return result, callErr
		}
	}
}

type toolFunc[In any] func(context.Context, *auth.Claims, string, In) (any, error)

// projectContextKey is kept separate from claimsContextKey because the SDK
// invokes handlers with its own derived context. newMCPServer installs both
// values on the server request context through the stateless handler wrapper.
type projectContextKey struct{}

func (s *Server) call(ctx context.Context, claims *auth.Claims, projectID, mountID, operation, scope string, payload any) (any, error) {
	raw, err := s.callRaw(ctx, claims, projectID, mountID, operation, scope, payload)
	if err != nil {
		return nil, err
	}
	var out any
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Server) callRaw(ctx context.Context, claims *auth.Claims, projectID, mountID, operation, scope string, payload any) (json.RawMessage, error) {
	if claims == nil || !claims.Scopes[scope] {
		return nil, codedError{"PERMISSION_DENIED", "OAuth token does not grant " + scope}
	}
	mount, err := s.store.GetMountContext(ctx, mountID)
	if err != nil || mount.ProjectID != projectID {
		return nil, codedError{"PERMISSION_DENIED", "mount is not part of this project"}
	}
	luna, err := s.store.GetLunaContext(ctx, mount.LunaID)
	if err != nil || luna.Revoked {
		return nil, codedError{"LUNA_OFFLINE", "Luna is unavailable"}
	}
	if !s.mountAllows(mount, scope) {
		return nil, codedError{"PERMISSION_DENIED", "mount permission is disabled"}
	}
	if fetch, ok := payload.(protocol.HTTPFetchRequest); ok && fetch.MaxBytes != nil {
		if *fetch.MaxBytes < 1 || *fetch.MaxBytes > protocol.MaxHTTPFetchBytes {
			return nil, codedError{"INVALID_ARGUMENT", "max_bytes must be between 1 and 2097152"}
		}
		if !s.broker.Online(mount.LunaID) {
			return nil, codedError{"LUNA_OFFLINE", "Luna is unavailable"}
		}
		if !s.broker.HasCapability(mount.LunaID, protocol.HTTPFetchMaxBytesCapability) {
			return nil, codedError{"LUNA_UPGRADE_REQUIRED", "upgrade Luna to use max_bytes with http_fetch"}
		}
	}
	if scope == "computer.use" {
		if !s.broker.Online(mount.LunaID) {
			return nil, codedError{"LUNA_OFFLINE", "Luna is unavailable"}
		}
		if !s.broker.HasCapability(mount.LunaID, "computer_use") {
			return nil, codedError{"COMPUTER_UNSUPPORTED", "upgrade and restart Luna to enable computer use"}
		}
		if operation == protocol.ComputerScreenshotRegion && !s.broker.HasCapability(mount.LunaID, protocol.ComputerScreenshotRegion) {
			return nil, codedError{"COMPUTER_UNSUPPORTED", "upgrade and restart Luna to capture a screenshot region"}
		}
		if operation == protocol.ComputerActionObserve && !s.broker.HasCapability(mount.LunaID, protocol.ComputerActionObserve) {
			return nil, codedError{"COMPUTER_UNSUPPORTED", "upgrade and restart Luna to return a screenshot with a desktop action"}
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
	}
	var needsPaging bool
	switch p := payload.(type) {
	case protocol.DirectoryRequest:
		needsPaging = p.Cursor != "" || p.Limit != 0
	case protocol.SearchRequest:
		needsPaging = p.Cursor != ""
	}
	if needsPaging && s.broker.Online(mount.LunaID) && !s.broker.HasCapability(mount.LunaID, protocol.FileNavigationCapability) {
		return nil, codedError{"UNSUPPORTED", "update Luna to enable file navigation pagination"}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	request := protocol.Request{ProjectID: projectID, MountID: mount.ID, MountPath: mount.Path, Permissions: map[string]bool{"read": mount.CanRead, "write": mount.CanWrite, "execute": mount.CanExec, "http_fetch": mount.CanHTTP, "tunnel": mount.CanTunnel, "computer_use": mount.CanComputer}, Payload: raw}
	callCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		dispatchBudget := 15 * time.Minute
		if operation == "run_command" {
			// Allow a maximum-duration command to send its timeout diagnostics.
			dispatchBudget += 5 * time.Second
		}
		callCtx, cancel = context.WithTimeout(ctx, dispatchBudget)
		defer cancel()
	}
	response, dispatchErr := s.broker.Dispatch(callCtx, mount.LunaID, operation, request)
	if dispatchErr != nil {
		code := "UNKNOWN_OUTCOME"
		if errors.Is(dispatchErr, agent.ErrOffline) {
			code = "LUNA_OFFLINE"
		} else if errors.Is(dispatchErr, context.DeadlineExceeded) {
			code = "TIMEOUT"
		}
		return nil, codedError{code, dispatchErr.Error()}
	}
	if !response.OK {
		code := response.Code
		if code == "" {
			code = "OPERATION_FAILED"
		}
		failure := codedError{code, response.Message}
		if operation == "run_command" && code == "TIMEOUT" {
			var result protocol.CommandResult
			if json.Unmarshal(response.Payload, &result) == nil && result.TimedOut {
				return nil, &commandTimeoutError{codedError: failure, result: result}
			}
		}
		return nil, failure
	}
	return response.Payload, nil
}

func (s *Server) mountAllows(mount *store.Mount, scope string) bool {
	switch scope {
	case "files.read":
		return mount.CanRead
	case "files.write":
		return mount.CanWrite
	case "commands.execute":
		return mount.CanExec
	case "http.fetch":
		return mount.CanHTTP
	case "tunnels.manage":
		return mount.CanTunnel
	case "computer.use":
		return mount.CanComputer
	default:
		return false
	}
}

type codedError struct{ code, message string }

func (e codedError) Error() string {
	if e.message == "" {
		return e.code
	}
	return e.code + ": " + e.message
}

type commandTimeoutError struct {
	codedError
	result protocol.CommandResult
}

type mountArgs struct {
	MountID string `json:"mount_id" jsonschema:"stable mount UUID"`
}
type pathArgs struct {
	MountID string `json:"mount_id" jsonschema:"stable mount UUID"`
	Path    string `json:"path,omitempty" jsonschema:"path relative to the mount"`
}
type directoryArgs struct {
	MountID string `json:"mount_id" jsonschema:"stable mount UUID"`
	Path    string `json:"path,omitempty" jsonschema:"directory relative to the mount"`
	Limit   int    `json:"limit,omitempty" jsonschema:"1 to 500 entries per page (default 100)"`
	Cursor  string `json:"cursor,omitempty" jsonschema:"next_cursor from the previous directory page"`
}
type readArgs struct {
	MountID    string `json:"mount_id" jsonschema:"stable mount UUID"`
	Path       string `json:"path" jsonschema:"path relative to the mount"`
	Offset     int64  `json:"offset,omitempty" jsonschema:"byte offset"`
	Limit      int64  `json:"limit,omitempty" jsonschema:"maximum 1 MiB per call"`
	OmitSHA256 bool   `json:"omit_sha256,omitempty" jsonschema:"omit the full-file SHA-256 to avoid scanning the whole file on each page"`
}
type searchArgs struct {
	MountID       string `json:"mount_id" jsonschema:"stable mount UUID"`
	Path          string `json:"path,omitempty" jsonschema:"directory relative to the mount"`
	Query         string `json:"query" jsonschema:"text or regular expression"`
	Glob          string `json:"glob,omitempty" jsonschema:"basename glob at any depth or slash-separated path relative to the search root; ** spans folders"`
	Regex         bool   `json:"regex,omitempty"`
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
	MaxResults    int    `json:"max_results,omitempty" jsonschema:"1 to 500 matches per page (default 100)"`
	Cursor        string `json:"cursor,omitempty" jsonschema:"next_cursor from the same search"`
}
type writeArgs struct {
	MountID        string `json:"mount_id" jsonschema:"stable mount UUID"`
	Path           string `json:"path" jsonschema:"path relative to the mount"`
	Content        string `json:"content" jsonschema:"UTF-8 text or base64"`
	Encoding       string `json:"encoding,omitempty" jsonschema:"utf8 or base64"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty" jsonschema:"optimistic-lock hash"`
	CreateParents  bool   `json:"create_parents,omitempty"`
}
type patchArgs struct {
	MountID        string `json:"mount_id" jsonschema:"stable mount UUID"`
	Patch          string `json:"patch" jsonschema:"single-file *** Update File patch with @@ hunks and space/+/- line prefixes; use actual newlines in this string"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty" jsonschema:"SHA-256 from read_file; a mismatch rejects the whole patch"`
}

const patchToolDescription = `Atomically patch one existing UTF-8 file (maximum 1 MiB) with optional expected_sha256 from read_file. Supply one *** Update File: <mount-relative path> and one or more @@ hunks in source order. Prefix every hunk line with space (context), - (remove) or + (add), including blank lines. The optional *** Begin Patch / *** End Patch wrapper must be complete. An @@ <exact source line> header anchors the forward search; *** End of File may end the final hunk to target EOF. Include context for insertions into non-empty files, or use an anchor/EOF marker. Multiple files, Add/Delete/Move operations and unified-diff line-number headers are unsupported. Invalid syntax or any conflict leaves the file unchanged. Context matches exactly, including indentation, except LF/CRLF terminators. Existing line endings are preserved; added lines use the file's first line ending (LF if none). Preserve whether the original file ends with a newline; empty files default to LF with a final newline. Example:
*** Begin Patch
*** Update File: src/example.txt
@@
-old
+first
+second
*** End Patch`

type moveArgs struct {
	MountID string `json:"mount_id" jsonschema:"stable mount UUID"`
	Source  string `json:"source" jsonschema:"source path relative to mount"`
	Target  string `json:"target" jsonschema:"target path relative to mount"`
}
type commandArgs struct {
	MountID string            `json:"mount_id" jsonschema:"stable mount UUID"`
	Command string            `json:"command" jsonschema:"shell command; high risk"`
	CWD     string            `json:"cwd,omitempty" jsonschema:"path relative to the selected mount; empty means the mount root"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout int               `json:"timeout_seconds,omitempty" jsonschema:"execution timeout in seconds; default 60, maximum 900"`
}
type startArgs struct {
	MountID string            `json:"mount_id" jsonschema:"stable mount UUID"`
	Command string            `json:"command" jsonschema:"long-running shell command; high risk"`
	CWD     string            `json:"cwd,omitempty" jsonschema:"path relative to the selected mount; empty means the mount root"`
	Env     map[string]string `json:"env,omitempty"`
	PortEnv string            `json:"port_env,omitempty"`
}
type processArgs struct {
	MountID   string `json:"mount_id" jsonschema:"stable mount UUID"`
	ProcessID string `json:"process_id" jsonschema:"ID returned by start_process"`
	Stream    string `json:"stream,omitempty" jsonschema:"stdout (default) or stderr"`
	Cursor    uint64 `json:"cursor,omitempty" jsonschema:"byte cursor returned by a previous read of this stream"`
	Limit     int    `json:"limit,omitempty" jsonschema:"maximum bytes to read; default 131072, maximum 4194304"`
}

var processOutputSchema = func() *jsonschema.Schema {
	schema, err := jsonschema.For[processArgs](nil)
	if err != nil {
		panic(err)
	}
	schema.Properties["stream"].Enum = []any{"stdout", "stderr"}
	return schema
}()

type stopArgs struct {
	MountID   string `json:"mount_id" jsonschema:"stable mount UUID"`
	ProcessID string `json:"process_id" jsonschema:"ID returned by start_process"`
}

type fetchArgs struct {
	MaxBytes  *int              `json:"max_bytes,omitempty" jsonschema:"maximum response body bytes before encoding; 1–2097152, default 2097152"`
	MountID   string            `json:"mount_id" jsonschema:"stable mount UUID"`
	ProcessID string            `json:"process_id" jsonschema:"managed process UUID"`
	Path      string            `json:"path" jsonschema:"local URL path beginning with / and optional query string"`
	Headers   map[string]string `json:"headers,omitempty"`
	Method    string            `json:"method,omitempty" jsonschema:"GET or HEAD"`
}

func readOnlyAnnotations() *mcp.ToolAnnotations {
	falseValue := false
	return &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &falseValue, OpenWorldHint: &falseValue}
}
func writeAnnotations(destructive bool) *mcp.ToolAnnotations {
	open := false
	return &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &destructive, OpenWorldHint: &open}
}
func openWorldAnnotations() *mcp.ToolAnnotations {
	trueValue := true
	falseValue := false
	return &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &falseValue, OpenWorldHint: &trueValue}
}

func addProjectTools(s *Server, server *mcp.Server, projectID string, claims *auth.Claims) {
	addComputerTools(s, server, projectID, claims)
	addToolWithProject(server, projectID, claims, "list_mounts", "Discover authorized mounts. Compare display_name, description, luna_name and path before selecting a mount_id. Permission flags are effective for this token. Online devices may report their OS and shell.", "", readOnlyAnnotations(), s.listToolMounts)
	addToolWithProject(server, projectID, claims, "list_directory", "List a mounted directory in stable name order; pass next_cursor to continue", "files.read", readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in directoryArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "list_directory", "files.read", protocol.DirectoryRequest{Path: in.Path, Limit: in.Limit, Cursor: in.Cursor})
	})
	addToolWithProject(server, projectID, claims, "stat_path", "Stat a mounted path", "files.read", readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in pathArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "stat_path", "files.read", protocol.PathRequest{Path: in.Path})
	})
	addToolWithProject(server, projectID, claims, "read_file", "Read UTF-8 or base64 file content", "files.read", readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in readArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "read_file", "files.read", protocol.FileReadRequest{Path: in.Path, Offset: in.Offset, Limit: in.Limit, OmitSHA256: in.OmitSHA256})
	})
	addToolWithProject(server, projectID, claims, "search_files", "Search UTF-8 text up to 4 MiB per file; results include skip counts, bounded line snippets and next_cursor when more work remains", "files.read", readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in searchArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "search_files", "files.read", protocol.SearchRequest{Path: in.Path, Query: in.Query, Glob: in.Glob, Regex: in.Regex, CaseSensitive: in.CaseSensitive, MaxResults: in.MaxResults, Cursor: in.Cursor})
	})
	addToolWithProject(server, projectID, claims, "write_file", "Atomically write a file with optional optimistic locking", "files.write", writeAnnotations(true), func(ctx context.Context, c *auth.Claims, p string, in writeArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "write_file", "files.write", protocol.FileWriteRequest{Path: in.Path, Content: in.Content, Encoding: in.Encoding, ExpectedSHA256: in.ExpectedSHA256, CreateParents: in.CreateParents})
	})
	addToolWithProject(server, projectID, claims, "apply_patch", patchToolDescription, "files.write", writeAnnotations(true), func(ctx context.Context, c *auth.Claims, p string, in patchArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "apply_patch", "files.write", protocol.PatchRequest{Patch: in.Patch, ExpectedSHA256: in.ExpectedSHA256})
	})
	addToolWithProject(server, projectID, claims, "create_directory", "Create a directory", "files.write", writeAnnotations(false), func(ctx context.Context, c *auth.Claims, p string, in pathArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "create_directory", "files.write", protocol.PathRequest{Path: in.Path})
	})
	addToolWithProject(server, projectID, claims, "copy_path", "Copy a file or directory within a mount", "files.write", writeAnnotations(true), func(ctx context.Context, c *auth.Claims, p string, in moveArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "copy_path", "files.write", protocol.MoveCopyRequest{Source: in.Source, Target: in.Target})
	})
	addToolWithProject(server, projectID, claims, "move_path", "Move a path within a mount", "files.write", writeAnnotations(true), func(ctx context.Context, c *auth.Claims, p string, in moveArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "move_path", "files.write", protocol.MoveCopyRequest{Source: in.Source, Target: in.Target})
	})
	addToolWithProject(server, projectID, claims, "delete_path", "Delete a path from a mount; high risk", "files.write", writeAnnotations(true), func(ctx context.Context, c *auth.Claims, p string, in pathArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "delete_path", "files.write", protocol.PathRequest{Path: in.Path})
	})
	addToolWithProject(server, projectID, claims, "run_command", "Run a non-interactive shell command in the selected mount; cwd is relative to that mount and empty means the mount root; high risk", "commands.execute", tunnelAnnotations(false, true), func(ctx context.Context, c *auth.Claims, p string, in commandArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "run_command", "commands.execute", protocol.RunCommandRequest{Command: in.Command, CWD: in.CWD, Env: in.Env, Timeout: in.Timeout})
	})
	addToolWithProject(server, projectID, claims, "start_process", "Start a managed process in the selected mount and allocate a loopback PORT; cwd is relative to that mount and empty means the mount root; high risk", "commands.execute", tunnelAnnotations(false, true), func(ctx context.Context, c *auth.Claims, p string, in startArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "start_process", "commands.execute", protocol.StartProcessRequest{Command: in.Command, CWD: in.CWD, Env: in.Env, PortEnv: in.PortEnv})
	})
	addToolWithProject(server, projectID, claims, "list_processes", "List running processes and recently completed processes with exit status. Completed records expire after 15 minutes or earlier when the history budget is full.", "commands.execute", readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in mountArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "list_processes", "commands.execute", protocol.ProcessOutputRequest{})
	})
	addToolWithProject(server, projectID, claims, "read_process_output", "Read one stdout or stderr page. Pass next_cursor to continue; compare with first_available_cursor to detect overwritten logs. A finished process reports its exit code.", "commands.execute", readOnlyAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in processArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "read_process_output", "commands.execute", protocol.ProcessOutputRequest{ProcessID: in.ProcessID, Stream: in.Stream, Cursor: in.Cursor, Limit: in.Limit})
	}, processOutputSchema)
	addToolWithProject(server, projectID, claims, "stop_process", "Stop a managed process group; high risk", "commands.execute", writeAnnotations(true), func(ctx context.Context, c *auth.Claims, p string, in stopArgs) (any, error) {
		out, err := s.call(ctx, c, p, in.MountID, "stop_process", "commands.execute", protocol.StopProcessRequest{ProcessID: in.ProcessID})
		if err == nil {
			_ = s.store.CloseTunnelsForProcessContext(ctx, p, in.MountID, in.ProcessID)
		}
		return out, err
	})
	addToolWithProject(server, projectID, claims, "http_fetch", "GET or HEAD a path on a managed loopback process", "http.fetch", openWorldAnnotations(), func(ctx context.Context, c *auth.Claims, p string, in fetchArgs) (any, error) {
		return s.call(ctx, c, p, in.MountID, "http_fetch", "http.fetch", protocol.HTTPFetchRequest{ProcessID: in.ProcessID, Path: in.Path, Headers: in.Headers, Method: in.Method, MaxBytes: in.MaxBytes})
	})
	addToolWithProject(server, projectID, claims, "create_tunnel", "Expose a running MCPC managed process through a temporary public bearer URL for external testing. Only use when the user needs external access; keep the returned URL secret.", "tunnels.manage", tunnelAnnotations(false, false), func(ctx context.Context, c *auth.Claims, p string, in createTunnelArgs) (any, error) {
		return s.createTunnel(ctx, c, p, in)
	})
	addToolWithProject(server, projectID, claims, "list_tunnels", "List temporary public tunnels for this project", "tunnels.manage", tunnelAnnotations(true, false), func(ctx context.Context, c *auth.Claims, p string, in listTunnelArgs) (any, error) {
		return s.listTunnels(ctx, c, p, in)
	})
	addToolWithProject(server, projectID, claims, "close_tunnel", "Close a public tunnel immediately", "tunnels.manage", tunnelAnnotations(false, true), func(ctx context.Context, c *auth.Claims, p string, in closeTunnelArgs) (any, error) {
		return s.closeTunnel(ctx, c, p, in.TunnelID)
	})
}

func addToolWithProject[In any](server *mcp.Server, projectID string, claims *auth.Claims, name, description, scope string, annotations *mcp.ToolAnnotations, fn toolFunc[In], inputSchema ...*jsonschema.Schema) {
	if claims == nil || (scope != "" && !claims.Scopes[scope]) {
		return
	}
	var schemes []any
	for _, granted := range projectToolScopes {
		if (scope == "" || granted == scope) && claims.Scopes[granted] {
			schemes = append(schemes, map[string]any{"type": "oauth2", "scopes": []string{granted}})
		}
	}
	if len(schemes) == 0 {
		return
	}
	meta := mcp.Meta{"securitySchemes": schemes}
	tool := &mcp.Tool{Name: name, Description: description, Annotations: annotations, Meta: meta}
	if output := projectToolOutputs[name]; output != nil {
		tool.OutputSchema = output
	}
	if len(inputSchema) > 0 {
		tool.InputSchema = inputSchema[0]
	}
	mcp.AddTool[In, any](server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		ctx = context.WithValue(ctx, claimsContextKey{}, claims)
		ctx = context.WithValue(ctx, projectContextKey{}, projectID)
		out, err := fn(ctx, claims, projectID, input)
		if failure, ok := err.(*commandTimeoutError); ok {
			partial, _ := json.Marshal(failure.result)
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: failure.Error() + "\n" + string(partial)}}}, failure.result, nil
		}
		return nil, out, err
	})
}

func (s *Server) resourceReadHandler(projectID string, claims *auth.Claims) mcp.ResourceHandler {
	return func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if claims == nil || !claims.Scopes["files.read"] {
			return nil, codedError{"PERMISSION_DENIED", "OAuth token does not grant files.read"}
		}
		u, err := url.Parse(req.Params.URI)
		if err != nil || u.Scheme != "mcpc" || u.Host != "mount" {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		if strings.ContainsAny(req.Params.URI, "?#") {
			return nil, codedError{"INVALID_RESOURCE_URI", "resource is a file path; percent-encode ? and # in filenames"}
		}
		parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
		if len(parts) < 2 || parts[0] == "" {
			return nil, mcp.ResourceNotFoundError(req.Params.URI)
		}
		relative, err := url.PathUnescape(strings.Join(parts[1:], "/"))
		if err != nil {
			return nil, err
		}
		raw, err := s.callRaw(ctx, claims, projectID, parts[0], "read_file", "files.read", protocol.FileReadRequest{Path: relative, Limit: 1 << 20, OmitSHA256: true})
		if err != nil {
			return nil, err
		}
		var file protocol.FileResult
		if err := json.Unmarshal(raw, &file); err != nil {
			return nil, err
		}
		if file.Truncated {
			return nil, codedError{"RESOURCE_TOO_LARGE", "file exceeds the 1 MiB resource limit; use read_file with offset and limit"}
		}
		content, encoding := file.Content, file.Encoding
		contents := &mcp.ResourceContents{URI: req.Params.URI, MIMEType: "text/plain"}
		if encoding == "base64" {
			contents.MIMEType = "application/octet-stream"
			contents.Blob, err = base64.StdEncoding.DecodeString(content)
			if err != nil {
				return nil, err
			}
		} else {
			contents.Text = content
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{contents}}, nil
	}
}

type enrollmentRequest struct {
	Token     string `json:"token"`
	PublicKey string `json:"public_key"`
	Version   string `json:"version,omitempty"`
	OS        string `json:"os,omitempty"`
	Arch      string `json:"arch,omitempty"`
}

func (s *Server) enrollAgent(w http.ResponseWriter, r *http.Request) {
	if !s.allowAgentRate(r, "enroll", 10, time.Hour) {
		auth.JSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests"})
		return
	}
	var req enrollmentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	luna, err := s.store.EnrollLuna(req.Token, req.PublicKey, req.Version, req.OS, req.Arch)
	if err != nil {
		auth.JSON(w, http.StatusUnauthorized, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	auth.JSON(w, http.StatusOK, map[string]any{"luna_id": luna.ID, "name": luna.Name, "terra_url": s.cfg.PublicURL, "version": luna.Version, "terra_version": s.cfg.Version, "keep_awake": protocol.KeepAwakeSettings{Mode: luna.KeepAwakeMode, Revision: luna.KeepAwakeRevision}})
}

func (s *Server) agentChallenge(w http.ResponseWriter, r *http.Request) {
	if !s.allowAgentRate(r, "challenge", 60, 5*time.Minute) {
		auth.JSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests"})
		return
	}
	nonce, expires, err := s.broker.IssueChallenge(r.URL.Query().Get("luna_id"))
	if err != nil {
		auth.JSON(w, http.StatusUnauthorized, map[string]string{"error": "challenge_denied"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	auth.JSON(w, http.StatusOK, map[string]any{"nonce": nonce, "expires_at": expires.Format(time.RFC3339Nano)})
}

func (s *Server) agentConnect(w http.ResponseWriter, r *http.Request) {
	lunaID := r.URL.Query().Get("luna_id")
	if err := s.broker.VerifyChallenge(lunaID, r.URL.Query().Get("nonce"), r.URL.Query().Get("signature"), r.URL.Query().Get("timestamp")); err != nil {
		auth.JSON(w, http.StatusUnauthorized, map[string]string{"error": "challenge_denied"})
		return
	}
	if err := s.broker.ServeAgent(w, r, lunaID); err != nil {
		return
	}
}

func (s *Server) installScript(w http.ResponseWriter, _ *http.Request) {
	data, err := embeddedInstallScript.ReadFile("assets/install.sh")
	if err != nil {
		http.Error(w, "installer unavailable", http.StatusInternalServerError)
		return
	}
	// The installer is streamed through `sh`, so it cannot infer the URL it
	// was downloaded from. Inject the configured canonical URL into the script
	// while keeping MCPC_TERRA_URL/--terra available as explicit overrides.
	data = []byte(strings.ReplaceAll(string(data), "__MCPC_PUBLIC_URL__", shellQuote(s.cfg.PublicURL)))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) downloadLuna(w http.ResponseWriter, r *http.Request) {
	goos, arch := chi.URLParam(r, "os"), chi.URLParam(r, "arch")
	name, ok := lunaArtifactName(goos, arch)
	if !ok {
		http.NotFound(w, r)
		return
	}
	downloadName := "mcpc-luna"
	if goos == "windows" {
		downloadName += ".exe"
	}
	path := filepath.Join(s.cfg.LunaArtifactsDir, name)
	if filepath.Clean(path) != path {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+downloadName+`"`)
	if info, err := file.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	_, _ = io.Copy(w, file)
}

func (s *Server) downloadManifest(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.cfg.LunaArtifactsDir, "SHA256SUMS")
	data, err := os.ReadFile(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(data)
}

func decodeBody(r *http.Request, target any) error {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(target)
	}
	if err := r.ParseForm(); err != nil {
		return err
	}
	data := make(map[string]any)
	for key, vals := range r.Form {
		if len(vals) > 0 {
			value := any(vals[0])
			switch key {
			case "read", "write", "execute", "http_fetch", "tunnel", "computer_use":
				value = strings.EqualFold(vals[0], "true") || vals[0] == "1" || strings.EqualFold(vals[0], "on")
			}
			data[key] = value
		}
	}
	raw, _ := json.Marshal(data)
	return json.Unmarshal(raw, target)
}

type lunaRequest struct {
	Name string `json:"name"`
}

func optionalTime(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func (s *Server) listLunas(w http.ResponseWriter, _ *http.Request) {
	lunas, err := s.store.ListLunas()
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type item struct {
		ID                   string        `json:"id"`
		Name                 string        `json:"name"`
		Version              string        `json:"version"`
		OS                   string        `json:"os"`
		Arch                 string        `json:"arch"`
		Revoked              bool          `json:"revoked"`
		Online               bool          `json:"online"`
		LastSeen             *time.Time    `json:"last_seen,omitempty"`
		UpdateCommand        string        `json:"update_command"`
		UnixUpdateCommand    string        `json:"unix_update_command"`
		WindowsUpdateCommand string        `json:"windows_update_command"`
		KeepAwake            KeepAwakeView `json:"keep_awake"`
	}
	out := make([]item, 0, len(lunas))
	for _, l := range lunas {
		out = append(out, item{ID: l.ID, Name: l.Name, Version: l.Version, OS: l.OS, Arch: l.Arch, Revoked: l.Revoked, Online: s.broker.Online(l.ID), LastSeen: optionalTime(l.LastSeen), UpdateCommand: platformUpdateCommand(s.cfg.PublicURL, l.OS), UnixUpdateCommand: updateCommand(s.cfg.PublicURL), WindowsUpdateCommand: windowsInstallCommand(s.cfg.PublicURL, ""), KeepAwake: s.lunaKeepAwakeView(l)})
	}
	auth.JSON(w, http.StatusOK, out)
}

func updateCommand(publicURL string) string {
	return "curl -fsSL " + shellSafeURL(strings.TrimRight(publicURL, "/")+"/install.sh") + " | sh"
}

func installCommand(publicURL, token string) string {
	return updateCommand(publicURL) + " -s -- --token " + shellQuote(token)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func shellSafeURL(value string) string {
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune(":/._~@%-", r) {
			continue
		}
		return shellQuote(value)
	}
	return value
}

func (s *Server) createLuna(w http.ResponseWriter, r *http.Request) {
	var req lunaRequest
	if err := decodeBody(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	enrollment, err := s.store.CreateLuna(req.Name)
	if err != nil {
		auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	auth.JSON(w, http.StatusCreated, map[string]any{"luna": enrollment.Luna, "token": enrollment.Token, "install_command": installCommand(s.cfg.PublicURL, enrollment.Token), "windows_install_command": windowsInstallCommand(s.cfg.PublicURL, enrollment.Token)})
}

func (s *Server) renameLuna(w http.ResponseWriter, r *http.Request) {
	var req lunaRequest
	if err := decodeBody(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	id := chi.URLParam(r, "luna_id")
	if _, err := s.store.GetLuna(id); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "Luna not found"})
		return
	}
	if err := s.store.RenameLuna(id, req.Name); err != nil {
		auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"updated": true})
}

func (s *Server) deleteLuna(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "luna_id")
	if _, err := s.store.GetLuna(id); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "Luna not found"})
		return
	}
	if err := s.store.DeleteLuna(id); err != nil {
		if errors.Is(err, store.ErrLunaHasMounts) {
			auth.JSON(w, http.StatusConflict, map[string]string{"error": "Luna still has project mounts; remove them before deleting"})
			return
		}
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broker.Disconnect(id)
	auth.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) rotateLunaToken(w http.ResponseWriter, r *http.Request) {
	lunaID := chi.URLParam(r, "luna_id")
	if _, err := s.store.GetLuna(lunaID); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "Luna not found"})
		return
	}
	enrollment, err := s.store.RotateLunaToken(lunaID)
	if err != nil {
		auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.CloseTunnelsForLuna(lunaID)
	s.broker.Disconnect(lunaID)
	w.Header().Set("Cache-Control", "no-store")
	auth.JSON(w, http.StatusOK, map[string]any{"token": enrollment.Token, "install_command": installCommand(s.cfg.PublicURL, enrollment.Token), "windows_install_command": windowsInstallCommand(s.cfg.PublicURL, enrollment.Token)})
}

func (s *Server) revokeLuna(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "luna_id")
	if _, err := s.store.GetLuna(id); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "Luna not found"})
		return
	}
	if err := s.store.RevokeLuna(id); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.CloseTunnelsForLuna(id)
	s.broker.Disconnect(id)
	auth.JSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (s *Server) browseLuna(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "luna_id")
	path := r.URL.Query().Get("path")
	if !protocol.IsAbsoluteMountPath(path) {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "path must be absolute"})
		return
	}
	cursor := r.URL.Query().Get("cursor")
	if cursor != "" && !s.broker.HasCapability(id, protocol.FileNavigationCapability) {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "update Luna to enable directory pagination"})
		return
	}
	payload, _ := json.Marshal(protocol.DirectoryRequest{Path: ".", Cursor: cursor})
	request := protocol.Request{MountPath: protocol.CleanMountPath(path), Permissions: map[string]bool{"read": true}, Payload: payload}
	response, err := s.broker.Dispatch(r.Context(), id, "list_directory", request)
	if err != nil {
		auth.JSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if !response.OK {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": response.Code + ": " + response.Message})
		return
	}
	var value any
	_ = json.Unmarshal(response.Payload, &value)
	auth.JSON(w, http.StatusOK, value)
}

type projectRequest struct {
	Name string `json:"name"`
}

type projectSummary struct {
	store.Project
	MountCount int    `json:"mount_count"`
	MCPURL     string `json:"mcp_url"`
}

func (s *Server) projectSummaries() ([]projectSummary, error) {
	projects, err := s.store.ListProjects()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.DB().Query(`SELECT project_id, COUNT(*) FROM project_mounts GROUP BY project_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, err
		}
		counts[id] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]projectSummary, 0, len(projects))
	for _, project := range projects {
		out = append(out, projectSummary{Project: project, MountCount: counts[project.ID], MCPURL: s.auth.ProjectResource(project.ID)})
	}
	return out, nil
}

func (s *Server) listProjects(w http.ResponseWriter, _ *http.Request) {
	projects, err := s.projectSummaries()
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, projects)
}

func (s *Server) projectForMCPToken(w http.ResponseWriter, r *http.Request) (*store.Project, bool) {
	project, err := s.store.GetProjectContext(r.Context(), chi.URLParam(r, "project_id"))
	if err == nil {
		return project, true
	}
	if errors.Is(err, sql.ErrNoRows) {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return nil, false
	}
	auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
	return nil, false
}

func (s *Server) mcpTokenStatus(w http.ResponseWriter, r *http.Request) {
	auth.NoStore(w)
	project, ok := s.projectForMCPToken(w, r)
	if !ok {
		return
	}
	createdAt, err := s.auth.MCPTokenCreatedAtContext(r.Context(), project.ID)
	if errors.Is(err, sql.ErrNoRows) {
		auth.JSON(w, http.StatusOK, map[string]any{"active": false})
		return
	}
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]any{"active": true, "created_at": createdAt})
}

func (s *Server) issueMCPToken(w http.ResponseWriter, r *http.Request) {
	auth.NoStore(w)
	project, ok := s.projectForMCPToken(w, r)
	if !ok {
		return
	}
	raw, createdAt, err := s.auth.IssueMCPTokenContext(r.Context(), project.ID)
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	auth.JSON(w, http.StatusCreated, map[string]any{
		"token":      raw,
		"mcp_url":    s.auth.ProjectResource(project.ID),
		"scope":      auth.ProjectMCPTokenScope(),
		"created_at": createdAt,
	})
}

func (s *Server) revokeMCPToken(w http.ResponseWriter, r *http.Request) {
	auth.NoStore(w)
	project, ok := s.projectForMCPToken(w, r)
	if !ok {
		return
	}
	if err := s.auth.RevokeMCPTokenContext(r.Context(), project.ID); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"revoked": true})
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	page, pageErr := auditQueryInt(query.Get("page"), 1)
	if pageErr != nil {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "page must be a positive integer"})
		return
	}
	pageSize, pageSizeErr := auditQueryInt(query.Get("page_size"), 50)
	if pageSizeErr != nil || pageSize < 1 || pageSize > 100 {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "page_size must be between 1 and 100"})
		return
	}
	category := strings.TrimSpace(query.Get("category"))
	if category != "" && !validAuditCategory(category) {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid audit category"})
		return
	}
	pageData, err := s.store.ListAuditEvents(store.AuditQuery{
		ProjectID: strings.TrimSpace(query.Get("project_id")),
		Category:  category,
		Page:      page,
		PageSize:  pageSize,
	})
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, pageData)
}

func auditQueryInt(raw string, fallback int) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return 0, errors.New("invalid positive integer")
	}
	return value, nil
}

func (s *Server) overview(w http.ResponseWriter, _ *http.Request) {
	lunas, err := s.store.ListLunas()
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	projects, err := s.store.ListProjects()
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var mountCount int
	if err := s.store.DB().QueryRow(`SELECT COUNT(*) FROM project_mounts`).Scan(&mountCount); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type lunaItem struct {
		ID                   string        `json:"id"`
		Name                 string        `json:"name"`
		Version              string        `json:"version"`
		OS                   string        `json:"os"`
		Arch                 string        `json:"arch"`
		Revoked              bool          `json:"revoked"`
		Online               bool          `json:"online"`
		LastSeen             *time.Time    `json:"last_seen,omitempty"`
		UpdateCommand        string        `json:"update_command"`
		UnixUpdateCommand    string        `json:"unix_update_command"`
		WindowsUpdateCommand string        `json:"windows_update_command"`
		KeepAwake            KeepAwakeView `json:"keep_awake"`
	}
	toLuna := func(l store.Luna) lunaItem {
		return lunaItem{ID: l.ID, Name: l.Name, Version: l.Version, OS: l.OS, Arch: l.Arch, Revoked: l.Revoked, Online: s.broker.Online(l.ID), LastSeen: optionalTime(l.LastSeen), UpdateCommand: platformUpdateCommand(s.cfg.PublicURL, l.OS), UnixUpdateCommand: updateCommand(s.cfg.PublicURL), WindowsUpdateCommand: windowsInstallCommand(s.cfg.PublicURL, ""), KeepAwake: s.lunaKeepAwakeView(l)}
	}
	sort.SliceStable(lunas, func(i, j int) bool { return lunas[i].LastSeen.After(lunas[j].LastSeen) })
	recentLunas := make([]lunaItem, 0, len(lunas))
	for _, luna := range lunas {
		recentLunas = append(recentLunas, toLuna(luna))
	}
	type projectItem struct {
		ID         string    `json:"id"`
		Name       string    `json:"name"`
		CreatedAt  time.Time `json:"created_at"`
		MountCount int       `json:"mount_count"`
		MCPURL     string    `json:"mcp_url"`
	}
	recentProjects := make([]projectItem, 0, len(projects))
	for i, project := range projects {
		mounts, listErr := s.store.ListMounts(project.ID)
		if listErr != nil {
			auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": listErr.Error()})
			return
		}
		if i < 8 {
			recentProjects = append(recentProjects, projectItem{ID: project.ID, Name: project.Name, CreatedAt: project.CreatedAt, MountCount: len(mounts), MCPURL: s.auth.ProjectResource(project.ID)})
		}
	}
	online := 0
	for _, luna := range recentLunas {
		if luna.Online && !luna.Revoked {
			online++
		}
	}
	auth.JSON(w, http.StatusOK, map[string]any{
		"metrics":         map[string]int{"luna_count": len(lunas), "online_luna_count": online, "project_count": len(projects), "mount_count": mountCount},
		"recent_lunas":    recentLunas,
		"recent_projects": recentProjects,
	})
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var req projectRequest
	if err := decodeBody(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	project, err := s.store.CreateProject(req.Name)
	if err != nil {
		auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusCreated, project)
}

func (s *Server) renameProject(w http.ResponseWriter, r *http.Request) {
	var req projectRequest
	if err := decodeBody(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	projectID := chi.URLParam(r, "project_id")
	if _, err := s.store.GetProject(projectID); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	if err := s.store.RenameProject(projectID, req.Name); err != nil {
		auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"updated": true})
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "project_id")
	if _, err := s.store.GetProject(id); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	_ = s.stopProjectProcesses(id)
	_ = s.auth.RevokeResourceTokensContext(r.Context(), s.auth.ProjectResource(id))
	_ = s.auth.RevokeMCPTokenContext(r.Context(), id)
	if err := s.store.DeleteProject(id); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) stopProjectProcesses(projectID string) error {
	mounts, err := s.store.ListMounts(projectID)
	if err != nil {
		return err
	}
	for _, mount := range mounts {
		// Ask the connected Luna for a fresh process list. The periodic hello
		// snapshot can be up to one heartbeat old, which is not sufficient when
		// deleting a project must stop every process immediately.
		listPayload, _ := json.Marshal(protocol.ProcessOutputRequest{})
		listResponse, dispatchErr := s.broker.Dispatch(context.Background(), mount.LunaID, "list_processes", protocol.Request{ProjectID: projectID, MountID: mount.ID, MountPath: mount.Path, Permissions: map[string]bool{"execute": true}, Payload: listPayload})
		var processes []protocol.ProcessInfo
		if dispatchErr == nil && listResponse.OK {
			_ = json.Unmarshal(listResponse.Payload, &processes)
		}
		if len(processes) == 0 {
			if hello, ok := s.broker.Status(mount.LunaID); ok {
				processes = hello.Processes
			}
		}
		for _, process := range processes {
			if process.ProjectID != projectID || process.MountID != mount.ID || !process.Running {
				continue
			}
			payload, _ := json.Marshal(protocol.StopProcessRequest{ProcessID: process.ID})
			_, _ = s.broker.Dispatch(context.Background(), mount.LunaID, "stop_process", protocol.Request{ProjectID: projectID, MountID: mount.ID, MountPath: mount.Path, Permissions: map[string]bool{"execute": true}, Payload: payload})
		}
	}
	return nil
}

func (s *Server) listMounts(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "project_id")
	if _, err := s.store.GetProject(projectID); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	mounts, err := s.store.ListMounts(projectID)
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, mounts)
}

type mountRequest struct {
	LunaID      string  `json:"luna_id"`
	Path        string  `json:"path"`
	Alias       *string `json:"alias"`
	Description *string `json:"description"`
	Read        bool    `json:"read"`
	Write       bool    `json:"write"`
	Execute     bool    `json:"execute"`
	HTTPFetch   bool    `json:"http_fetch"`
	Tunnel      bool    `json:"tunnel"`
	ComputerUse *bool   `json:"computer_use"`
}

func (s *Server) addMount(w http.ResponseWriter, r *http.Request) {
	var req mountRequest
	if err := decodeBody(r, &req); err != nil || req.LunaID == "" || !protocol.IsAbsoluteMountPath(req.Path) {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "luna_id and absolute path are required"})
		return
	}
	projectID := chi.URLParam(r, "project_id")
	if _, err := s.store.GetProject(projectID); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	if luna, err := s.store.GetLuna(req.LunaID); err != nil || luna.Revoked || !s.broker.Online(req.LunaID) {
		auth.JSON(w, http.StatusBadGateway, map[string]string{"error": "Luna must be online to validate a mount"})
		return
	}
	path := protocol.CleanMountPath(req.Path)
	// Older Lunas ignore validate_only and return their usual directory listing.
	payload, _ := json.Marshal(protocol.DirectoryRequest{Path: ".", ValidateOnly: true})
	response, err := s.broker.Dispatch(r.Context(), req.LunaID, "list_directory", protocol.Request{ProjectID: projectID, MountPath: path, Permissions: map[string]bool{"read": true}, Payload: payload})
	if err != nil || !response.OK {
		message := "unable to validate path"
		if err != nil {
			message = err.Error()
		} else {
			message = response.Code + ": " + response.Message
		}
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": message})
		return
	}
	var validation struct {
		CanonicalMountPath string `json:"canonical_mount_path"`
	}
	if json.Unmarshal(response.Payload, &validation) == nil && protocol.IsAbsoluteMountPath(validation.CanonicalMountPath) {
		path = protocol.CleanMountPath(validation.CanonicalMountPath)
	}
	alias, description := "", ""
	if req.Alias != nil {
		alias = *req.Alias
	}
	if req.Description != nil {
		description = *req.Description
	}
	computerUse := req.ComputerUse != nil && *req.ComputerUse
	mount, err := s.store.AddMountWithMetadata(projectID, req.LunaID, path, alias, description, req.Read || (!req.Write && !req.Execute && !req.HTTPFetch && !req.Tunnel && !computerUse), req.Write, req.Execute, req.HTTPFetch, req.Tunnel, computerUse)
	if err != nil {
		auth.JSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusCreated, mount)
}

func (s *Server) updateMount(w http.ResponseWriter, r *http.Request) {
	var req mountRequest
	if err := decodeBody(r, &req); err != nil {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	mount, err := s.store.GetMount(chi.URLParam(r, "mount_id"))
	if err != nil || mount.ProjectID != chi.URLParam(r, "project_id") {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "mount not found"})
		return
	}
	alias, description := mount.Alias, mount.Description
	if req.Alias != nil {
		alias = *req.Alias
	}
	if req.Description != nil {
		description = *req.Description
	}
	permissions := []bool{req.Tunnel}
	if req.ComputerUse != nil {
		permissions = append(permissions, *req.ComputerUse)
	}
	if err := s.store.UpdateMount(mount.ID, alias, description, req.Read, req.Write, req.Execute, req.HTTPFetch, permissions...); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if mount.CanTunnel && !req.Tunnel {
		_ = s.store.CloseTunnelsForMount(mount.ID)
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"updated": true})
}

func (s *Server) deleteMount(w http.ResponseWriter, r *http.Request) {
	mount, err := s.store.GetMount(chi.URLParam(r, "mount_id"))
	if err != nil || mount.ProjectID != chi.URLParam(r, "project_id") {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "mount not found"})
		return
	}
	if err := s.store.DeleteMount(mount.ID); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

var dashboardTemplate = template.Must(template.New("dashboard").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MCPC Terra</title>
<style>body{font-family:system-ui,sans-serif;max-width:70rem;margin:2rem auto;padding:0 1rem;background:#f7f8fa;color:#18202a}header{display:flex;justify-content:space-between;align-items:center}main{display:grid;grid-template-columns:repeat(auto-fit,minmax(20rem,1fr));gap:1rem}.card{background:#fff;border:1px solid #dde2e8;border-radius:12px;padding:1rem;box-shadow:0 2px 12px #0000000d}code{word-break:break-all}.online{color:#087443}.offline{color:#9b1c1c}input,button{font:inherit;padding:.55rem;margin:.25rem 0}button{background:#18202a;color:#fff;border:0;border-radius:6px;cursor:pointer}form{display:flex;gap:.4rem;flex-wrap:wrap}a{color:#1455b8}</style></head>
<body><header><h1>MCPC Terra</h1><form method="post" action="/logout"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><button type="submit">Sign out</button></form></header><main>
<section class="card"><h2>Luna agents</h2><form method="post" action="/api/v1/lunas"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><input name="name" placeholder="Luna name" required><button>Create enrollment</button></form>{{range .Lunas}}<p><a href="/lunas/{{.ID}}"><strong>{{.Name}}</strong></a> <span class="{{if .Online}}online{{else}}offline{{end}}">{{if .Online}}online{{else}}offline{{end}}</span><br><small>{{.ID}}</small></p>{{end}}</section>
<section class="card"><h2>Projects</h2><form method="post" action="/api/v1/projects"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><input name="name" placeholder="Project name" required><button>Create project</button></form>{{range .Projects}}<p><a href="/projects/{{.ID}}"><strong>{{.Name}}</strong></a><br><small>MCP: <code>{{$.PublicURL}}/mcp/{{.ID}}</code></small></p>{{end}}</section>
</main></body></html>`))

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	lunas, _ := s.store.ListLunas()
	projects, _ := s.store.ListProjects()
	_ = dashboardTemplate.Execute(w, map[string]any{"CSRF": s.auth.CSRFToken(r), "Lunas": func() []map[string]any {
		out := make([]map[string]any, 0, len(lunas))
		for _, l := range lunas {
			out = append(out, map[string]any{"ID": l.ID, "Name": l.Name, "Online": s.broker.Online(l.ID)})
		}
		return out
	}(), "Projects": projects, "PublicURL": s.cfg.PublicURL})
}

var lunaTemplate = template.Must(template.New("luna").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Luna.Name}} · MCPC</title><style>body{font-family:system-ui,sans-serif;max-width:52rem;margin:2rem auto;padding:0 1rem;background:#f7f8fa}.card{background:#fff;border:1px solid #dde2e8;border-radius:12px;padding:1rem;margin:1rem 0}input,button{font:inherit;padding:.5rem;margin:.2rem}button{background:#18202a;color:#fff;border:0;border-radius:6px}.danger{color:#9b1c1c}code{word-break:break-all}</style></head><body><p><a href="/">← dashboard</a></p><h1>{{.Luna.Name}}</h1><p><code>{{.Luna.ID}}</code></p><section class="card"><h2>Status</h2><p>{{if .Online}}online{{else}}offline{{end}}{{if .Luna.Revoked}} · revoked{{end}}</p><p>Platform: {{.Luna.OS}}/{{.Luna.Arch}} · Version: {{.Luna.Version}}</p><p>Last seen: {{.Luna.LastSeen}}</p></section><section class="card"><h2>Browse local directory</h2><form method="get" action="/api/v1/lunas/{{.Luna.ID}}/browse"><input name="path" placeholder="/absolute/path" required><button type="submit">Browse</button></form><p><small>The Luna must be online. The API response lists entries and the canonical path.</small></p></section><section class="card"><h2>Enrollment</h2><form method="post" action="/api/v1/lunas/{{.Luna.ID}}/rotate-token"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><button type="submit">Rotate one-time install token</button></form><p class="danger"><small>Rotating invalidates any unused token. The response contains the new install command.</small></p></section><section class="card"><h2>Danger zone</h2><form method="post" action="/api/v1/lunas/{{.Luna.ID}}/revoke"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><button type="submit">Revoke Luna</button></form><p class="danger"><small>Revocation disconnects the agent and blocks future connections.</small></p></section></body></html>`))

var projectTemplate = template.Must(template.New("project").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>{{.Project.Name}} · MCPC</title><style>body{font-family:system-ui,sans-serif;max-width:70rem;margin:2rem auto;padding:0 1rem;background:#f7f8fa}.card{background:#fff;border:1px solid #dde2e8;border-radius:12px;padding:1rem;margin:1rem 0}input,select,button{font:inherit;padding:.5rem;margin:.2rem}button{background:#18202a;color:#fff;border:0;border-radius:6px}code{word-break:break-all}.danger{color:#9b1c1c}</style></head><body><p><a href="/">← dashboard</a></p><h1>{{.Project.Name}}</h1><p>MCP endpoint: <code>{{.PublicURL}}/mcp/{{.Project.ID}}</code></p><section class="card"><h2>Project settings</h2><form method="post" action="/api/v1/projects/{{.Project.ID}}"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><input name="name" value="{{.Project.Name}}" required><button type="submit">Rename project</button></form><form method="post" action="/api/v1/projects/{{.Project.ID}}/delete"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><button type="submit">Delete project</button></form></section><section class="card"><h2>Add mount</h2><form method="post" action="/api/v1/projects/{{.Project.ID}}/mounts"><input type="hidden" name="csrf_token" value="{{.CSRF}}"><select name="luna_id" required>{{range .Lunas}}<option value="{{.ID}}">{{.Name}}</option>{{end}}</select><input name="path" placeholder="/absolute/path" required><label><input type="checkbox" name="read" value="true" checked> read</label><label><input type="checkbox" name="write" value="true"> write</label><label><input type="checkbox" name="execute" value="true"> execute</label><label><input type="checkbox" name="http_fetch" value="true"> http</label><label><input type="checkbox" name="tunnel" value="true"> tunnel</label><label>Desktop <select name="computer_use"><option value="false">Disabled</option><option value="true">Enabled (whole desktop)</option></select></label><button>Add (Luna must be online)</button></form><p class="danger"><small>Execute grants arbitrary commands with the Luna user's full operating-system privileges.</small></p></section><section class="card"><h2>Mounts</h2>{{range .Mounts}}<div><p><strong>{{.LunaName}}:{{.Path}}</strong><br><small>{{.ID}}</small></p><form method="post" action="/api/v1/projects/{{$.Project.ID}}/mounts/{{.ID}}"><input type="hidden" name="csrf_token" value="{{$.CSRF}}"><label><input type="checkbox" name="read" value="true"{{if .CanRead}} checked{{end}}> read</label><label><input type="checkbox" name="write" value="true"{{if .CanWrite}} checked{{end}}> write</label><label><input type="checkbox" name="execute" value="true"{{if .CanExec}} checked{{end}}> execute</label><label><input type="checkbox" name="http_fetch" value="true"{{if .CanHTTP}} checked{{end}}> http</label><label><input type="checkbox" name="tunnel" value="true"{{if .CanTunnel}} checked{{end}}> tunnel</label><label>Desktop <select name="computer_use"><option value="false"{{if not .CanComputer}} selected{{end}}>Disabled</option><option value="true"{{if .CanComputer}} selected{{end}}>Enabled (whole desktop)</option></select></label><button type="submit">Save permissions</button></form><form method="post" action="/api/v1/projects/{{$.Project.ID}}/mounts/{{.ID}}/delete"><input type="hidden" name="csrf_token" value="{{$.CSRF}}"><button type="submit">Remove mount</button></form></div>{{else}}<p>No mounts yet.</p>{{end}}</section></body></html>`))

func (s *Server) lunaPage(w http.ResponseWriter, r *http.Request) {
	luna, err := s.store.GetLuna(chi.URLParam(r, "luna_id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	_ = lunaTemplate.Execute(w, map[string]any{"Luna": luna, "Online": s.broker.Online(luna.ID), "CSRF": s.auth.CSRFToken(r)})
}

func (s *Server) projectPage(w http.ResponseWriter, r *http.Request) {
	project, err := s.store.GetProject(chi.URLParam(r, "project_id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	mounts, _ := s.store.ListMounts(project.ID)
	lunas, _ := s.store.ListLunas()
	_ = projectTemplate.Execute(w, map[string]any{"Project": project, "Mounts": mounts, "Lunas": lunas, "CSRF": s.auth.CSRFToken(r), "PublicURL": s.cfg.PublicURL})
}
