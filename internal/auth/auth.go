package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/google/uuid"
)

const (
	SessionCookie = "mcpc_session"
	CSRFHeader    = "X-CSRF-Token"
	CSRFForm      = "csrf_token"

	OAuthDatabaseTimeout    = 3 * time.Second
	oauthBodyLimit          = 64 << 10
	refreshTokenGracePeriod = 2 * time.Minute
)

var allowedScopes = map[string]bool{
	"files.read":       true,
	"files.write":      true,
	"commands.execute": true,
	"http.fetch":       true,
	"tunnels.manage":   true,
	"computer.use":     true,
}

type Service struct {
	Store               *store.Store
	PublicURL           string
	AdminSecret         string
	Issuer              string
	rateMu              sync.Mutex
	rate                map[string]rateEntry
	clientMetadataMu    sync.Mutex
	clientMetadataCache map[string]cimdCacheEntry
	cimdFetch           func(context.Context, string) (cimdFetchResult, error)
	cimdHTTPClient      *http.Client
	cimdHostValidator   func(context.Context, string) error
	oauthSettingsSaveMu sync.Mutex
	oauthSettingsMu     sync.RWMutex
	oauthSettings       store.OAuthSettings
}

type rateEntry struct {
	Started time.Time
	Count   int
}

type Claims struct {
	ClientID string
	Resource string
	Scopes   map[string]bool
	Expires  time.Time
}

// OAuthDiagnostic carries an internal classification alongside the standard
// OAuth response. It is intentionally kept out of the wire response so that
// clients still receive interoperable error codes such as server_error.
type OAuthDiagnostic struct {
	Code string
}

type oauthError struct {
	status     int
	code       string
	diagnostic string
	message    string
}

func (e *oauthError) Error() string {
	if e.message != "" {
		return e.message
	}
	return e.code
}

func newOAuthError(status int, code, diagnostic, message string) *oauthError {
	return &oauthError{status: status, code: code, diagnostic: diagnostic, message: message}
}

type oauthDiagnosticKey struct{}

func NewOAuthDiagnostic() *OAuthDiagnostic {
	return &OAuthDiagnostic{}
}

func WithOAuthDiagnostic(r *http.Request, diagnostic *OAuthDiagnostic) *http.Request {
	if diagnostic == nil {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), oauthDiagnosticKey{}, diagnostic))
}

func markOAuthDiagnostic(r *http.Request, code string) {
	if r == nil || code == "" {
		return
	}
	if diagnostic, ok := r.Context().Value(oauthDiagnosticKey{}).(*OAuthDiagnostic); ok && diagnostic.Code == "" {
		diagnostic.Code = code
	}
}

func markDatabaseDiagnostic(r *http.Request, err error) {
	if err == nil {
		return
	}
	code := "database_error"
	if r != nil && isDatabaseTimeout(r.Context(), err) {
		code = "database_timeout"
	}
	markOAuthDiagnostic(r, code)
}

func isDatabaseTimeout(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") || strings.Contains(message, "busy timeout") || strings.Contains(message, "database busy")
}

func databaseOAuthError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	diagnostic := "database_error"
	if isDatabaseTimeout(ctx, err) {
		diagnostic = "database_timeout"
	}
	return newOAuthError(http.StatusInternalServerError, "server_error", diagnostic, "database unavailable")
}

// DatabaseOAuthError maps an internal database failure to the standard OAuth
// server_error response while retaining a private diagnostic classification
// for the audit middleware.
func DatabaseOAuthError(ctx context.Context, err error) error {
	return databaseOAuthError(ctx, err)
}

func New(s *store.Store, publicURL, adminSecret string) (*Service, error) {
	if s == nil {
		return nil, errors.New("auth store is required")
	}
	if strings.TrimSpace(publicURL) == "" {
		return nil, errors.New("MCPC_PUBLIC_URL is required")
	}
	if adminSecret == "" {
		return nil, errors.New("MCPC_ADMIN_PASSWORD is required")
	}
	publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
	u, err := url.Parse(publicURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("MCPC_PUBLIC_URL must be an absolute URL")
	}
	if u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
		return nil, errors.New("MCPC_PUBLIC_URL must use HTTPS outside localhost")
	}
	service := &Service{
		Store:               s,
		PublicURL:           publicURL,
		AdminSecret:         adminSecret,
		Issuer:              publicURL,
		rate:                make(map[string]rateEntry),
		clientMetadataCache: make(map[string]cimdCacheEntry),
	}
	// A password change followed by a restart must invalidate old browser
	// sessions immediately, rather than waiting for their normal expiry.
	if _, err := s.DB().Exec(`DELETE FROM web_sessions WHERE password_fingerprint<>?`, passwordFingerprint(adminSecret)); err != nil {
		return nil, err
	}
	settings, err := s.GetOAuthSettings(context.Background())
	if err != nil {
		return nil, err
	}
	service.oauthSettings, err = normalizeOAuthSettings(settings)
	if err != nil {
		return nil, err
	}
	return service, nil
}

func (a *Service) allowRate(key string, max int, window time.Duration) bool {
	now := time.Now()
	a.rateMu.Lock()
	defer a.rateMu.Unlock()
	entry := a.rate[key]
	if entry.Started.IsZero() || now.Sub(entry.Started) >= window {
		entry = rateEntry{Started: now, Count: 0}
	}
	entry.Count++
	a.rate[key] = entry
	return entry.Count <= max
}

func remoteKey(r *http.Request, prefix string) string {
	remote := r.RemoteAddr
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	return prefix + ":" + remote
}

func (a *Service) ProjectResource(projectID string) string {
	return a.PublicURL + "/mcp/" + projectID
}

func (a *Service) ProtectedResourceMetadata(projectID string) map[string]any {
	return map[string]any{
		"resource":                 a.ProjectResource(projectID),
		"authorization_servers":    []string{a.Issuer},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         scopeList(),
		"resource_documentation":   a.PublicURL + "/projects/" + projectID,
	}
}

func scopeList() []string {
	return []string{"files.read", "files.write", "commands.execute", "http.fetch", "tunnels.manage", "computer.use"}
}

// ProjectMCPTokenScope is the default scope granted to the manually managed
// project bearer token. Individual tools still enforce each mount's
// permissions after this project-level scope check.
func ProjectMCPTokenScope() string {
	return strings.Join(scopeList(), " ")
}

// IssueMCPToken creates or replaces the single manually managed bearer token
// for a project. The raw token is returned only to the caller that generated
// it; the store persists only its hash.
func (a *Service) IssueMCPToken(projectID string) (string, time.Time, error) {
	return a.IssueMCPTokenContext(context.Background(), projectID)
}

func (a *Service) IssueMCPTokenContext(ctx context.Context, projectID string) (string, time.Time, error) {
	raw, err := randomToken(32)
	if err != nil {
		return "", time.Time{}, err
	}
	raw = "mcpc_pat_" + raw
	createdAt := time.Now().UTC()
	if err := a.Store.ReplaceMCPToken(ctx, projectID, store.HashSecret(raw), ProjectMCPTokenScope(), createdAt); err != nil {
		return "", time.Time{}, err
	}
	return raw, createdAt, nil
}

// MCPTokenCreatedAt returns the creation time of the active project token.
// sql.ErrNoRows means no token is currently configured.
func (a *Service) MCPTokenCreatedAt(projectID string) (time.Time, error) {
	return a.MCPTokenCreatedAtContext(context.Background(), projectID)
}

func (a *Service) MCPTokenCreatedAtContext(ctx context.Context, projectID string) (time.Time, error) {
	return a.Store.MCPTokenCreatedAt(ctx, projectID)
}

// RevokeMCPToken invalidates the manually managed project bearer token.
func (a *Service) RevokeMCPToken(projectID string) error {
	return a.RevokeMCPTokenContext(context.Background(), projectID)
}

func (a *Service) RevokeMCPTokenContext(ctx context.Context, projectID string) error {
	return a.Store.RevokeMCPToken(ctx, projectID)
}

func (a *Service) AuthorizationMetadata() map[string]any {
	return map[string]any{
		"issuer": a.Issuer,
		"authorization_response_iss_parameter_supported": true,
		"authorization_endpoint":                         a.PublicURL + "/oauth/authorize",
		"token_endpoint":                                 a.PublicURL + "/oauth/token",
		"registration_endpoint":                          a.PublicURL + "/oauth/register",
		"revocation_endpoint":                            a.PublicURL + "/oauth/revoke",
		"client_id_metadata_document_supported":          true,
		"response_types_supported":                       []string{"code"},
		"response_modes_supported":                       []string{"query"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               scopeList(),
	}
}

func JSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func noStore(w http.ResponseWriter) {
	NoStore(w)
}

// NoStore marks OAuth and session responses as non-cacheable. It is exported
// for the router middleware so CORS preflight responses use the same policy.
func NoStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func tooManyRequests(w http.ResponseWriter, retryAfter time.Duration) {
	seconds := int(retryAfter / time.Second)
	if retryAfter%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", fmt.Sprintf("%d", seconds))
	JSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests"})
}

func (a *Service) Login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		a.renderLogin(w, http.StatusOK, "", r.URL.Query().Get("next"))
		return
	}
	next := r.FormValue("next")
	if !a.allowRate(remoteKey(r, "login"), 10, 5*time.Minute) {
		a.renderLogin(w, http.StatusTooManyRequests, "too many login attempts; try again later", next)
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderLogin(w, http.StatusBadRequest, "invalid form", next)
		return
	}
	// MCPC is intentionally a single-admin installation. A legacy username
	// field, if sent by an older client, is ignored and never selects an
	// identity.
	if !a.checkPassword(r.FormValue("password")) {
		a.renderLogin(w, http.StatusUnauthorized, "invalid password", next)
		return
	}
	if err := a.createSession(w); err != nil {
		http.Error(w, "unable to create session", http.StatusInternalServerError)
		return
	}
	redirect := r.FormValue("next")
	if redirect == "" || !strings.HasPrefix(redirect, "/") || strings.HasPrefix(redirect, "//") || strings.ContainsAny(redirect, "\\\r\n") {
		redirect = "/"
	}
	http.Redirect(w, r, redirect, http.StatusFound)
}

// Session exposes the browser session contract used by the embedded Vue
// console. The password is never persisted; only a fingerprint is stored with
// the opaque session token in SQLite.
func (a *Service) Session(w http.ResponseWriter, r *http.Request) {
	// Session state and CSRF material must never be cached by a browser or
	// intermediary, including failed authentication responses.
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodGet:
		if !a.ValidSession(r) {
			JSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication_required"})
			return
		}
		JSON(w, http.StatusOK, map[string]string{"csrf_token": a.CSRFToken(r)})
	case http.MethodPost:
		if !a.allowRate(remoteKey(r, "session"), 10, 5*time.Minute) {
			JSON(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_requests"})
			return
		}
		var payload struct {
			Password string `json:"password"`
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&payload); err != nil {
				JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
				return
			}
		} else {
			// Form encoding is useful for simple curl checks and keeps this
			// endpoint friendly to clients that cannot send JSON.
			if err := r.ParseForm(); err != nil {
				JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
				return
			}
			payload.Password = r.FormValue("password")
		}
		if !a.checkPassword(payload.Password) {
			JSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_password"})
			return
		}
		csrf, err := a.createSessionWithCSRF(w)
		if err != nil {
			JSON(w, http.StatusInternalServerError, map[string]string{"error": "session_unavailable"})
			return
		}
		JSON(w, http.StatusOK, map[string]string{"csrf_token": csrf})
	case http.MethodDelete:
		if !a.ValidSession(r) || !a.validCSRF(r) {
			JSON(w, http.StatusForbidden, map[string]string{"error": "csrf_failed"})
			return
		}
		a.clearSession(w, r)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		JSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
	}
}

func (a *Service) Logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !a.ValidSession(r) || !a.validCSRF(r) {
		JSON(w, http.StatusForbidden, map[string]string{"error": "csrf_failed"})
		return
	}
	a.clearSession(w, r)
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (a *Service) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.ValidSession(r) {
			if strings.HasPrefix(r.URL.Path, "/api/") || strings.Contains(r.Header.Get("Accept"), "application/json") {
				JSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication_required"})
				return
			}
			nextURL := r.URL.RequestURI()
			http.Redirect(w, r, "/login?next="+url.QueryEscape(nextURL), http.StatusFound)
			return
		}
		if r.Method != http.MethodGet && !a.validCSRF(r) {
			JSON(w, http.StatusForbidden, map[string]string{"error": "csrf_failed"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Service) ValidSession(r *http.Request) bool {
	return a.ValidSessionContext(context.Background(), r)
}

func (a *Service) ValidSessionContext(ctx context.Context, r *http.Request) bool {
	valid, _ := a.sessionState(ctx, r)
	return valid
}

func (a *Service) sessionState(ctx context.Context, r *http.Request) (bool, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return false, nil
	}
	var expires, fingerprint string
	err = a.Store.DB().QueryRowContext(ctx, `SELECT expires_at,password_fingerprint FROM web_sessions WHERE token_hash=?`, store.HashSecret(c.Value)).Scan(&expires, &fingerprint)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !expiresAt.After(time.Now().UTC()) || subtle.ConstantTimeCompare([]byte(fingerprint), []byte(passwordFingerprint(a.AdminSecret))) != 1 {
		return false, nil
	}
	return true, nil
}

func (a *Service) CSRFToken(r *http.Request) string {
	return a.CSRFTokenContext(context.Background(), r)
}

func (a *Service) CSRFTokenContext(ctx context.Context, r *http.Request) string {
	token, _ := a.csrfTokenContext(ctx, r)
	return token
}

func (a *Service) csrfTokenContext(ctx context.Context, r *http.Request) (string, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return "", nil
	}
	var token string
	err = a.Store.DB().QueryRowContext(ctx, `SELECT csrf_token FROM web_sessions WHERE token_hash=?`, store.HashSecret(c.Value)).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return token, err
}

func (a *Service) validCSRF(r *http.Request) bool {
	return a.validCSRFContext(context.Background(), r)
}

func (a *Service) validCSRFContext(ctx context.Context, r *http.Request) bool {
	valid, _ := a.validCSRFContextWithError(ctx, r)
	return valid
}

func (a *Service) validCSRFContextWithError(ctx context.Context, r *http.Request) (bool, error) {
	provided := r.Header.Get(CSRFHeader)
	if provided == "" {
		provided = r.FormValue(CSRFForm)
	}
	want, err := a.csrfTokenContext(ctx, r)
	if err != nil {
		return false, err
	}
	return provided != "" && want != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(want)) == 1, nil
}

func (a *Service) checkPassword(got string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.AdminSecret)) == 1
}

func passwordFingerprint(password string) string {
	sum := sha256.Sum256([]byte(password))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (a *Service) createSession(w http.ResponseWriter) error {
	_, err := a.createSessionWithCSRF(w)
	return err
}

func (a *Service) createSessionWithCSRF(w http.ResponseWriter) (string, error) {
	return a.createSessionWithCSRFContext(context.Background(), w)
}

func (a *Service) createSessionWithCSRFContext(ctx context.Context, w http.ResponseWriter) (string, error) {
	raw, csrf, err := a.newSessionContext(ctx)
	if err != nil {
		return "", err
	}
	http.SetCookie(w, a.sessionCookie(raw, time.Now().UTC().Add(12*time.Hour)))
	return csrf, nil
}

func (a *Service) newSession() (string, string, error) {
	return a.newSessionContext(context.Background())
}

func (a *Service) newSessionContext(ctx context.Context) (string, string, error) {
	raw, err := randomToken(32)
	if err != nil {
		return "", "", err
	}
	csrf, err := randomToken(24)
	if err != nil {
		return "", "", err
	}
	now := time.Now().UTC()
	_, err = a.Store.DB().ExecContext(ctx, `INSERT INTO web_sessions(id,token_hash,csrf_token,password_fingerprint,expires_at,created_at) VALUES(?,?,?,?,?,?)`, uuid.NewString(), store.HashSecret(raw), csrf, passwordFingerprint(a.AdminSecret), now.Add(12*time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err != nil {
		return "", "", err
	}
	return raw, csrf, nil
}

func (a *Service) sessionCookie(value string, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: SessionCookie, Value: value, Path: "/", Expires: expires, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: a.isHTTPS()}
}

func (a *Service) clearSession(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(SessionCookie); err == nil {
		_, _ = a.Store.DB().Exec(`DELETE FROM web_sessions WHERE token_hash=?`, store.HashSecret(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: SessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: a.isHTTPS()})
}

func (a *Service) isHTTPS() bool {
	u, _ := url.Parse(a.PublicURL)
	return u != nil && u.Scheme == "https"
}

var loginPage = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MCPC 登录</title>
<style>body{font-family:system-ui,sans-serif;max-width:28rem;margin:12vh auto;padding:1rem;background:#f6f7f9}main{background:white;border:1px solid #ddd;border-radius:12px;padding:2rem;box-shadow:0 5px 24px #0001}input,button{box-sizing:border-box;width:100%;padding:.7rem;margin-top:.5rem;font:inherit}button{background:#1577ea;color:white;border:0;border-radius:6px;cursor:pointer}.error{color:#a11}</style></head>
<body><main><h1>MCPC Terra</h1><p>请输入管理员密码继续。</p>{{if .Error}}<p class="error">{{.Error}}</p>{{end}}<form method="post" action="/login"><input type="hidden" name="next" value="{{.Next}}"><label>管理员密码<input type="password" name="password" autocomplete="current-password" required autofocus></label><button type="submit">登录</button></form></main></body></html>`))

func (a *Service) renderLogin(w http.ResponseWriter, status int, message, next string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = loginPage.Execute(w, map[string]string{"Error": message, "Next": next})
}

func (a *Service) ProtectedResource(w http.ResponseWriter, r *http.Request, projectID string) {
	NoStore(w)
	JSON(w, http.StatusOK, a.ProtectedResourceMetadata(projectID))
}

func (a *Service) AuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	NoStore(w)
	JSON(w, http.StatusOK, a.AuthorizationMetadata())
}

type clientMetadata struct {
	ClientID                          string   `json:"client_id,omitempty"`
	ClientName                        string   `json:"client_name,omitempty"`
	RedirectURIs                      []string `json:"redirect_uris"`
	GrantTypes                        []string `json:"grant_types,omitempty"`
	ResponseTypes                     []string `json:"response_types,omitempty"`
	Scope                             string   `json:"scope,omitempty"`
	TokenEndpointAuthMethod           string   `json:"token_endpoint_auth_method,omitempty"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	ClientIDIssuedAt                  int64    `json:"client_id_issued_at,omitempty"`
}

func (a *Service) RegisterClient(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		JSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "invalid_request"})
		return
	}
	if !a.allowRate(remoteKey(r, "register"), 20, time.Hour) {
		tooManyRequests(w, time.Hour)
		return
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		markOAuthDiagnostic(r, "invalid_content_type")
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	var meta clientMetadata
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, oauthBodyLimit))
	if err := decoder.Decode(&meta); err != nil {
		markOAuthDiagnostic(r, "invalid_client_metadata")
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		markOAuthDiagnostic(r, "invalid_client_metadata")
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	if meta.ClientID != "" || normalizeClientMetadata(&meta, false) != nil {
		markOAuthDiagnostic(r, "invalid_client_metadata")
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	if err := a.checkRedirectPolicy(r.Context(), meta.RedirectURIs); err != nil {
		var policyError *oauthError
		if errors.As(err, &policyError) && policyError.diagnostic == "redirect_uri_not_allowed" {
			markOAuthDiagnostic(r, policyError.diagnostic)
			JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		} else {
			writeOAuthError(w, r, err)
		}
		return
	}
	clientID := "mcpc_" + uuid.NewString()
	meta.ClientID = clientID
	meta.ClientIDIssuedAt = time.Now().UTC().Unix()
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		writeOAuthError(w, r, newOAuthError(http.StatusInternalServerError, "server_error", "client_metadata_encode_failed", "client metadata unavailable"))
		return
	}
	_, err = a.Store.DB().ExecContext(r.Context(), `INSERT INTO oauth_clients(id,client_id,metadata_json,created_at) VALUES(?,?,?,?)`, uuid.NewString(), clientID, metaJSON, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	JSON(w, http.StatusCreated, meta)
}

var (
	supportedGrantTypes    = []string{"authorization_code", "refresh_token"}
	supportedResponseTypes = []string{"code"}
)

func normalizeClientMetadata(meta *clientMetadata, requireClientID bool) error {
	return normalizeClientMetadataWithOptions(meta, requireClientID, false)
}

func normalizeCIMDMetadata(meta *clientMetadata, requireClientID bool) error {
	return normalizeClientMetadataWithOptions(meta, requireClientID, true)
}

func normalizeClientMetadataWithOptions(meta *clientMetadata, requireClientID, allowAuthMethodList bool) error {
	if requireClientID && strings.TrimSpace(meta.ClientID) == "" {
		return errors.New("client_id is required")
	}
	meta.ClientID = strings.TrimSpace(meta.ClientID)
	meta.ClientName = strings.TrimSpace(meta.ClientName)
	if len(meta.RedirectURIs) == 0 || !validRedirects(meta.RedirectURIs) {
		return errors.New("redirect_uris are invalid")
	}
	seenRedirects := make(map[string]bool, len(meta.RedirectURIs))
	for _, redirect := range meta.RedirectURIs {
		if seenRedirects[redirect] {
			return errors.New("redirect_uris contain duplicates")
		}
		seenRedirects[redirect] = true
	}
	if meta.TokenEndpointAuthMethod == "" {
		meta.TokenEndpointAuthMethod = "none"
	}
	if allowAuthMethodList {
		if len(meta.TokenEndpointAuthMethodsSupported) > 0 {
			seenMethods := make(map[string]bool, len(meta.TokenEndpointAuthMethodsSupported))
			supportsNone := false
			for _, method := range meta.TokenEndpointAuthMethodsSupported {
				method = strings.TrimSpace(method)
				if method == "" || seenMethods[method] {
					return errors.New("client authentication methods are invalid")
				}
				seenMethods[method] = true
				if method == "none" {
					supportsNone = true
				}
			}
			if !supportsNone {
				return errors.New("client authentication methods have no supported intersection")
			}
			// ChatGPT currently publishes private_key_jwt as its legacy
			// preference while also publishing "none" in the plural list.
			// The authorization server advertises only "none", so select the
			// supported intersection instead of treating the legacy preference
			// as an unconditional requirement.
			meta.TokenEndpointAuthMethod = "none"
		} else if meta.TokenEndpointAuthMethod != "none" {
			return errors.New("only public clients are supported")
		}
	} else {
		// RFC 7591 registration is deliberately limited to public clients.
		// The plural CIMD field is not a registration input and must not be
		// used to override token_endpoint_auth_method here.
		if len(meta.TokenEndpointAuthMethodsSupported) > 0 || meta.TokenEndpointAuthMethod != "none" {
			return errors.New("only public clients are supported")
		}
	}
	if len(meta.GrantTypes) == 0 {
		meta.GrantTypes = append([]string(nil), supportedGrantTypes...)
	}
	if !containsAll(supportedGrantTypes, meta.GrantTypes) {
		return errors.New("unsupported grant type")
	}
	if len(meta.ResponseTypes) == 0 {
		meta.ResponseTypes = append([]string(nil), supportedResponseTypes...)
	}
	if !containsAll(supportedResponseTypes, meta.ResponseTypes) {
		return errors.New("unsupported response type")
	}
	if meta.Scope != "" {
		meta.Scope = normalizeScopes(meta.Scope)
		if !validScopeString(meta.Scope) {
			return errors.New("unsupported scope")
		}
	}
	return nil
}

func containsAll(allowed []string, requested []string) bool {
	set := make(map[string]bool, len(allowed))
	for _, value := range allowed {
		set[value] = true
	}
	seen := make(map[string]bool, len(requested))
	for _, value := range requested {
		if !set[value] || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func (a *Service) Authorization(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	allowed := a.allowRate(remoteKey(r, "authorize"), 30, 5*time.Minute)
	q := r.URL.Query()
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, oauthBodyLimit)
		if err := r.ParseForm(); err != nil {
			markOAuthDiagnostic(r, "invalid_request_body")
			http.Error(w, "invalid authorization request", http.StatusBadRequest)
			return
		}
		// Consent forms may carry the OAuth parameters in hidden form fields
		// rather than in the action URL. Merge them before validating the request.
		for key, values := range r.Form {
			if q.Get(key) == "" && len(values) > 0 {
				q.Set(key, values[0])
			}
		}
	}
	scope, err := a.ValidateAuthorizationRequestContext(r.Context(), q)
	if err != nil {
		writeOAuthError(w, r, err)
		return
	}
	if !allowed {
		markOAuthDiagnostic(r, "rate_limited")
		w.Header().Set("Retry-After", "300")
		a.consentError(w, r, q, "rate_limited")
		return
	}
	authenticated, sessionErr := a.sessionState(r.Context(), r)
	if sessionErr != nil {
		markDatabaseDiagnostic(r, sessionErr)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), sessionErr))
		return
	}
	switch r.Method {
	case http.MethodGet:
		csrf, csrfErr := a.csrfTokenContext(r.Context(), r)
		if csrfErr != nil {
			markDatabaseDiagnostic(r, csrfErr)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), csrfErr))
			return
		}
		q.Set("scope", scope)
		a.renderConsent(w, r, q, "", !authenticated, csrf)
		return
	case http.MethodPost:
		if r.FormValue("decision") == "deny" {
			// Denial creates no credentials and needs no password. For existing
			// sessions retain the same CSRF protection as the grant path.
			if authenticated {
				csrfValid, csrfErr := a.validCSRFContextWithError(r.Context(), r)
				if csrfErr != nil {
					markDatabaseDiagnostic(r, csrfErr)
					writeOAuthError(w, r, databaseOAuthError(r.Context(), csrfErr))
					return
				}
				if !csrfValid {
					markOAuthDiagnostic(r, "csrf_failed")
					a.consentError(w, r, q, "csrf_failed")
					return
				}
			}
			redirect, _ := url.Parse(q.Get("redirect_uri"))
			params := redirect.Query()
			params.Del("code")
			params.Set("error", "access_denied")
			params.Set("state", q.Get("state"))
			params.Set("iss", a.Issuer)
			redirect.RawQuery = params.Encode()
			http.Redirect(w, r, redirect.String(), http.StatusFound)
			return
		}
		if decision := r.FormValue("decision"); decision != "" && decision != "allow" {
			markOAuthDiagnostic(r, "invalid_decision")
			http.Error(w, "invalid decision", http.StatusBadRequest)
			return
		}
		if !authenticated {
			if !a.checkPassword(r.FormValue("password")) {
				// Return to the SPA consent screen without rendering a legacy
				// template or echoing the submitted password. The error is carried
				// as a short-lived query hint and the OAuth parameters remain
				// authoritative on the next GET/POST validation pass.
				a.consentError(w, r, q, "invalid_password")
				return
			}
			// The cookie cannot be observed on the request that creates it. A
			// successful password submission is nevertheless authenticated for
			// this one authorization transaction.
			if _, err := a.createSessionWithCSRFContext(r.Context(), w); err != nil {
				markDatabaseDiagnostic(r, err)
				writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
				return
			}
			a.issueAuthorizationCode(w, r, q, scope)
			return
		}
		csrfValid, csrfErr := a.validCSRFContextWithError(r.Context(), r)
		if csrfErr != nil {
			markDatabaseDiagnostic(r, csrfErr)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), csrfErr))
			return
		}
		if !csrfValid {
			markOAuthDiagnostic(r, "csrf_failed")
			a.consentError(w, r, q, "csrf_failed")
			return
		}
		a.issueAuthorizationCode(w, r, q, scope)
		return
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *Service) consentError(w http.ResponseWriter, r *http.Request, q url.Values, code string) {
	markOAuthDiagnostic(r, code)
	clean := url.Values{}
	for _, key := range []string{"response_type", "client_id", "redirect_uri", "resource", "scope", "code_challenge", "code_challenge_method", "state"} {
		if value := q.Get(key); value != "" {
			clean.Set(key, value)
		}
	}
	clean.Set("error", code)
	http.Redirect(w, r, "/oauth/authorize?"+clean.Encode(), http.StatusSeeOther)
}

func writeOAuthError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	var oauthErr *oauthError
	if errors.As(err, &oauthErr) {
		markOAuthDiagnostic(r, oauthErr.diagnostic)
		status := oauthErr.status
		if status == 0 {
			status = http.StatusBadRequest
		}
		code := oauthErr.code
		if status >= http.StatusInternalServerError {
			code = "server_error"
		}
		JSON(w, status, map[string]string{"error": code})
		return
	}
	markOAuthDiagnostic(r, "invalid_request")
	JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
}

// WriteOAuthError lets the HTTP router return the same safe OAuth error shape
// when it performs validation before entering the auth service handler.
func WriteOAuthError(w http.ResponseWriter, r *http.Request, err error) {
	writeOAuthError(w, r, err)
}

type ConsentDisplay struct {
	ClientName  string   `json:"client_name"`
	ProjectName string   `json:"project_name"`
	ProjectID   string   `json:"project_id"`
	Resource    string   `json:"resource"`
	Scopes      []string `json:"scopes"`
}

func (a *Service) AuthorizationDisplay(q url.Values) (*ConsentDisplay, error) {
	return a.AuthorizationDisplayContext(context.Background(), q)
}

func (a *Service) AuthorizationDisplayContext(ctx context.Context, q url.Values) (*ConsentDisplay, error) {
	scope, err := a.ValidateAuthorizationRequestContext(ctx, q)
	if err != nil {
		return nil, err
	}
	id := strings.TrimPrefix(q.Get("resource"), a.PublicURL+"/mcp/")
	project, err := a.Store.GetProjectContext(ctx, id)
	if err != nil {
		return nil, databaseOAuthError(ctx, err)
	}
	metadata, err := a.loadClientMetadata(ctx, q.Get("client_id"))
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(metadata.ClientName)
	if name == "" {
		name = q.Get("client_id")
	}
	return &ConsentDisplay{ClientName: name, ProjectName: project.Name, ProjectID: id, Resource: a.ProjectResource(id), Scopes: strings.Fields(scope)}, nil
}

// ValidateAuthorizationRequest checks the complete set of OAuth parameters
// without rendering a response. Terra uses it before handing a valid GET
// request to the embedded SPA, while Authorization uses it for the POST that
// actually issues the code.
func (a *Service) ValidateAuthorizationRequest(q url.Values) (string, error) {
	return a.ValidateAuthorizationRequestContext(context.Background(), q)
}

func (a *Service) ValidateAuthorizationRequestContext(ctx context.Context, q url.Values) (string, error) {
	if q.Get("response_type") != "code" || q.Get("client_id") == "" || q.Get("redirect_uri") == "" || q.Get("resource") == "" || !validCodeChallenge(q.Get("code_challenge")) || q.Get("code_challenge_method") != "S256" {
		return "", newOAuthError(http.StatusBadRequest, "invalid_request", "invalid_authorization_request", "invalid authorization request")
	}
	if mode := q.Get("response_mode"); mode != "" && mode != "query" {
		return "", newOAuthError(http.StatusBadRequest, "unsupported_response_mode", "unsupported_response_mode", "unsupported response mode")
	}
	metadata, err := a.validClientRedirectContext(ctx, q.Get("client_id"), q.Get("redirect_uri"))
	if err != nil {
		return "", err
	}
	if !containsValue(metadata.ResponseTypes, "code") || !containsValue(metadata.GrantTypes, "authorization_code") || metadata.TokenEndpointAuthMethod != "none" {
		return "", newOAuthError(http.StatusBadRequest, "invalid_client", "client_capability_mismatch", "invalid client")
	}
	if err := a.validResourceContext(ctx, q.Get("resource")); err != nil {
		return "", err
	}
	scope := normalizeScopes(q.Get("scope"))
	if scope == "" {
		scope = "files.read"
	}
	if !validScopeString(scope) {
		return "", newOAuthError(http.StatusBadRequest, "invalid_scope", "invalid_scope", "invalid scope")
	}
	if metadata.Scope != "" && !scopeSubset(scope, metadata.Scope) {
		return "", newOAuthError(http.StatusBadRequest, "invalid_scope", "client_scope_exceeded", "invalid scope")
	}
	return scope, nil
}

func (a *Service) validResource(resource string) bool {
	return a.validResourceContext(context.Background(), resource) == nil
}

func (a *Service) validResourceContext(ctx context.Context, resource string) error {
	prefix := a.PublicURL + "/mcp/"
	if !strings.HasPrefix(resource, prefix) {
		return newOAuthError(http.StatusBadRequest, "invalid_target", "invalid_resource", "invalid resource")
	}
	projectID := strings.TrimPrefix(resource, prefix)
	if projectID == "" || strings.ContainsAny(projectID, "/?#") {
		return newOAuthError(http.StatusBadRequest, "invalid_target", "invalid_resource", "invalid resource")
	}
	if _, err := a.Store.GetProjectContext(ctx, projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return newOAuthError(http.StatusBadRequest, "invalid_target", "invalid_resource", "invalid resource")
		}
		return databaseOAuthError(ctx, err)
	}
	return nil
}

func (a *Service) validClientRedirect(clientID, redirect string) bool {
	_, err := a.validClientRedirectContext(context.Background(), clientID, redirect)
	return err == nil
}

func (a *Service) validClientRedirectContext(ctx context.Context, clientID, redirect string) (clientMetadata, error) {
	// Check the actual callback with the current policy even when client
	// metadata came from the CIMD cache or the built-in ChatGPT registration.
	if err := a.checkRedirectPolicy(ctx, []string{redirect}); err != nil {
		return clientMetadata{}, err
	}
	metadata, err := a.loadClientMetadata(ctx, clientID)
	if err != nil {
		return clientMetadata{}, err
	}
	for _, candidate := range metadata.RedirectURIs {
		if candidate == redirect {
			return metadata, nil
		}
	}
	return clientMetadata{}, newOAuthError(http.StatusBadRequest, "invalid_request", "redirect_uri_mismatch", "invalid client or redirect URI")
}

func (a *Service) loadClientMetadata(ctx context.Context, clientID string) (clientMetadata, error) {
	var raw string
	err := a.Store.DB().QueryRowContext(ctx, `SELECT metadata_json FROM oauth_clients WHERE client_id=?`, clientID).Scan(&raw)
	if err == nil {
		var metadata clientMetadata
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil || normalizeClientMetadata(&metadata, false) != nil {
			return clientMetadata{}, newOAuthError(http.StatusInternalServerError, "server_error", "client_metadata_invalid", "client metadata unavailable")
		}
		metadata.ClientID = clientID
		return metadata, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return clientMetadata{}, databaseOAuthError(ctx, err)
	}
	return a.loadCIMD(ctx, clientID)
}

func containsValue(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func scopeSubset(requested, allowed string) bool {
	allowedSet := make(map[string]bool)
	for _, value := range strings.Fields(allowed) {
		allowedSet[value] = true
	}
	for _, value := range strings.Fields(requested) {
		if !allowedSet[value] {
			return false
		}
	}
	return true
}

func normalizeScopes(raw string) string {
	parts := strings.Fields(raw)
	seen := make(map[string]bool)
	var out []string
	for _, part := range parts {
		if !seen[part] {
			seen[part] = true
			out = append(out, part)
		}
	}
	return strings.Join(out, " ")
}

func validScopeString(scope string) bool {
	for _, item := range strings.Fields(scope) {
		if !allowedScopes[item] {
			return false
		}
	}
	return true
}

func (a *Service) issueAuthorizationCode(w http.ResponseWriter, r *http.Request, q url.Values, scope string) {
	code, err := randomToken(32)
	if err != nil {
		writeOAuthError(w, r, newOAuthError(http.StatusInternalServerError, "server_error", "code_generation_failed", "authorization unavailable"))
		return
	}
	resource := q.Get("resource")
	expires := time.Now().UTC().Add(5 * time.Minute)
	_, err = a.Store.DB().ExecContext(r.Context(), `INSERT INTO oauth_codes(code_hash,client_id,redirect_uri,resource,scope,code_challenge,expires_at) VALUES(?,?,?,?,?,?,?)`, store.HashSecret(code), q.Get("client_id"), q.Get("redirect_uri"), resource, scope, q.Get("code_challenge"), expires.Format(time.RFC3339Nano))
	if err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	redirect, _ := url.Parse(q.Get("redirect_uri"))
	params := redirect.Query()
	params.Set("code", code)
	if state := q.Get("state"); state != "" {
		params.Set("state", state)
	}
	params.Set("iss", a.Issuer)
	redirect.RawQuery = params.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MCPC Authorization</title><style>body{font-family:system-ui,sans-serif;max-width:34rem;margin:8vh auto;padding:1rem;background:#f6f7f9}main{background:#fff;padding:2rem;border:1px solid #ddd;border-radius:12px}input,button{width:100%;box-sizing:border-box;padding:.7rem;margin:.45rem 0;font:inherit}button{background:#111;color:#fff;border:0;border-radius:6px}.error{color:#a11}</style></head><body><main><h1>Authorize MCPC</h1><p>An MCP client is requesting access to this project.</p><p><code>{{.Scope}}</code></p>{{if .Error}}<p class="error">{{.Error}}</p>{{end}}<form method="post">{{range $k,$vals := .Params}}{{range $vals}}<input type="hidden" name="{{$k}}" value="{{.}}">{{end}}{{end}}{{if .NeedsPassword}}<label>terra password<input type="password" name="password" required autofocus></label>{{else}}<input type="hidden" name="csrf_token" value="{{.CSRF}}">{{end}}<button type="submit">Allow</button></form></main></body></html>`))

func (a *Service) renderConsent(w http.ResponseWriter, r *http.Request, q url.Values, message string, needsPassword bool, csrf string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = consentPage.Execute(w, map[string]any{"Params": q, "Scope": normalizeScopes(q.Get("scope")), "Error": message, "NeedsPassword": needsPassword, "CSRF": csrf, "RequestURI": r.URL.RequestURI()})
}

func (a *Service) Token(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		JSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "invalid_request"})
		return
	}
	form, ok := parseOAuthForm(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" || hasUnsupportedClientAuthentication(form) {
		markOAuthDiagnostic(r, "unsupported_client_authentication")
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		JSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	if !a.allowRate(tokenRateKey(r), 60, 5*time.Minute) {
		markOAuthDiagnostic(r, "rate_limited")
		tooManyRequests(w, 5*time.Minute)
		return
	}
	grantType := form.Get("grant_type")
	if grantType == "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_request", "missing_grant_type")
		return
	}
	switch grantType {
	case "authorization_code":
		a.exchangeCode(w, r, form)
	case "refresh_token":
		a.refreshToken(w, r, form)
	default:
		oauthTokenError(w, r, http.StatusBadRequest, "unsupported_grant_type", "unsupported_grant_type")
	}
}

func parseOAuthForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	for _, key := range []string{"code", "refresh_token", "client_id", "redirect_uri", "code_verifier", "token", "grant_type", "resource", "scope", "token_type_hint", "client_secret", "client_assertion", "client_assertion_type"} {
		if _, present := r.URL.Query()[key]; present {
			markOAuthDiagnostic(r, "sensitive_parameter_in_query")
			JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
			return nil, false
		}
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/x-www-form-urlencoded" {
		markOAuthDiagnostic(r, "invalid_content_type")
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, oauthBodyLimit)
	if err := r.ParseForm(); err != nil {
		markOAuthDiagnostic(r, "invalid_request_body")
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return nil, false
	}
	if r.PostForm == nil {
		r.PostForm = make(url.Values)
	}
	return r.PostForm, true
}

func hasUnsupportedClientAuthentication(form url.Values) bool {
	for _, key := range []string{"client_secret", "client_assertion", "client_assertion_type"} {
		if _, present := form[key]; present {
			return true
		}
	}
	return false
}

func oauthTokenError(w http.ResponseWriter, r *http.Request, status int, code, diagnostic string) {
	markOAuthDiagnostic(r, diagnostic)
	JSON(w, status, map[string]string{"error": code})
}

func (a *Service) exchangeCode(w http.ResponseWriter, r *http.Request, form url.Values) {
	raw := form.Get("code")
	if raw == "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "code_missing")
		return
	}
	clientIDRequest := strings.TrimSpace(form.Get("client_id"))
	if clientIDRequest == "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_request", "missing_client_id")
		return
	}
	tx, err := a.Store.DB().BeginTx(r.Context(), nil)
	if err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	defer tx.Rollback()
	var clientID, redirectURI, resource, scope, challenge, expires, used string
	err = tx.QueryRowContext(r.Context(), `SELECT client_id,redirect_uri,resource,scope,code_challenge,expires_at,used_at FROM oauth_codes WHERE code_hash=?`, store.HashSecret(raw)).Scan(&clientID, &redirectURI, &resource, &scope, &challenge, &expires, &used)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "code_not_found")
		} else {
			markDatabaseDiagnostic(r, err)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		}
		return
	}
	if used != "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "code_replayed")
		return
	}
	if !future(expires) {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "code_expired")
		return
	}
	if clientID != clientIDRequest || redirectURI != form.Get("redirect_uri") || !verifyPKCE(form.Get("code_verifier"), challenge) {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "code_binding_failed")
		return
	}
	if resource != form.Get("resource") && form.Get("resource") != "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "resource_binding_failed")
		return
	}
	result, updateErr := tx.ExecContext(r.Context(), `UPDATE oauth_codes SET used_at=? WHERE code_hash=? AND used_at=''`, time.Now().UTC().Format(time.RFC3339Nano), store.HashSecret(raw))
	if updateErr != nil {
		markDatabaseDiagnostic(r, updateErr)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), updateErr))
		return
	}
	affected, err := result.RowsAffected()
	if err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	if affected != 1 {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "code_replayed")
		return
	}
	pair, err := newIssuedTokens(clientID, resource, scope)
	if err != nil {
		oauthTokenError(w, r, http.StatusInternalServerError, "server_error", "token_generation_failed")
		return
	}
	if err := insertIssuedTokens(r.Context(), tx, pair); err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	if err := tx.Commit(); err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	writeTokenResponse(w, pair)
}

func verifyPKCE(verifier, challenge string) bool {
	if !validCodeVerifier(verifier) || !validCodeChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func validCodeVerifier(verifier string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for _, char := range verifier {
		if !(char >= 'A' && char <= 'Z') && !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') && !strings.ContainsRune("-._~", char) {
			return false
		}
	}
	return true
}

func validCodeChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(challenge)
	return err == nil && len(decoded) == sha256.Size
}

func future(raw string) bool {
	t, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && t.After(time.Now().UTC())
}

type issuedTokens struct {
	accessToken  string
	refreshToken string
	clientID     string
	resource     string
	scope        string
	expiresAt    time.Time
	refreshUntil time.Time
}

func newIssuedTokens(clientID, resource, scope string) (issuedTokens, error) {
	access, err := randomToken(32)
	if err != nil {
		return issuedTokens{}, err
	}
	refresh, err := randomToken(48)
	if err != nil {
		return issuedTokens{}, err
	}
	now := time.Now().UTC()
	return issuedTokens{
		accessToken: access, refreshToken: refresh, clientID: clientID, resource: resource, scope: scope,
		expiresAt: now.Add(15 * time.Minute), refreshUntil: now.Add(30 * 24 * time.Hour),
	}, nil
}

type contextExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertIssuedTokens(ctx context.Context, execer contextExecer, pair issuedTokens) error {
	_, err := execer.ExecContext(ctx, `INSERT INTO oauth_tokens(token_hash,token_type,client_id,resource,scope,expires_at,refresh_hash,refresh_expires_at) VALUES(?,?,?,?,?,?,?,?)`, store.HashSecret(pair.accessToken), "Bearer", pair.clientID, pair.resource, pair.scope, pair.expiresAt.Format(time.RFC3339Nano), store.HashSecret(pair.refreshToken), pair.refreshUntil.Format(time.RFC3339Nano))
	return err
}

func writeTokenResponse(w http.ResponseWriter, pair issuedTokens) {
	noStore(w)
	JSON(w, http.StatusOK, map[string]any{"access_token": pair.accessToken, "token_type": "Bearer", "expires_in": 900, "refresh_token": pair.refreshToken, "scope": pair.scope})
}

func (a *Service) issueTokens(w http.ResponseWriter, clientID, resource, scope string, requests ...*http.Request) {
	noStore(w)
	pair, err := newIssuedTokens(clientID, resource, scope)
	if err != nil {
		if len(requests) > 0 {
			markOAuthDiagnostic(requests[0], "token_generation_failed")
		}
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	ctx := context.Background()
	if len(requests) > 0 && requests[0] != nil {
		ctx = requests[0].Context()
	}
	if err := insertIssuedTokens(ctx, a.Store.DB(), pair); err != nil {
		if len(requests) > 0 {
			markDatabaseDiagnostic(requests[0], err)
		}
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeTokenResponse(w, pair)
}

func (a *Service) refreshToken(w http.ResponseWriter, r *http.Request, form url.Values) {
	raw := form.Get("refresh_token")
	if raw == "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_token_missing")
		return
	}
	refreshHash := store.HashSecret(raw)
	tx, err := a.Store.DB().BeginTx(r.Context(), nil)
	if err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	defer tx.Rollback()
	var clientID, resource, scope, refreshExpires, graceUntil, revoked string
	var replayCount int64
	err = tx.QueryRowContext(r.Context(), `SELECT client_id,resource,scope,refresh_expires_at,refresh_grace_until,revoked_at,refresh_replay_count FROM oauth_tokens WHERE refresh_hash=?`, refreshHash).Scan(&clientID, &resource, &scope, &refreshExpires, &graceUntil, &revoked, &replayCount)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_token_not_found")
		} else {
			markDatabaseDiagnostic(r, err)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		}
		return
	}
	if !future(refreshExpires) {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_token_expired")
		return
	}
	if form.Get("client_id") != "" && form.Get("client_id") != clientID {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_client_binding_failed")
		return
	}
	if form.Get("resource") != "" && form.Get("resource") != resource {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_resource_binding_failed")
		return
	}
	requestedScope := scope
	if _, provided := form["scope"]; provided {
		requestedScope = normalizeScopes(form.Get("scope"))
		if requestedScope == "" || !validScopeString(requestedScope) || !scopeSubset(requestedScope, scope) {
			oauthTokenError(w, r, http.StatusBadRequest, "invalid_scope", "refresh_scope_exceeded")
			return
		}
	}

	if revoked != "" {
		if !future(graceUntil) {
			oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_grace_expired")
			return
		}
		// A retry of the just-rotated token is safe for a short window. This
		// covers concurrent refreshes and a lost response without making the
		// refresh token permanently reusable. Keep a counter so repeated
		// retries can be investigated as possible replay.
		if _, err := tx.ExecContext(r.Context(), `UPDATE oauth_tokens SET refresh_replay_count=refresh_replay_count+1 WHERE refresh_hash=?`, refreshHash); err != nil {
			markDatabaseDiagnostic(r, err)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
			return
		}
		markOAuthDiagnostic(r, "refresh_replay_grace")
	} else {
		now := time.Now().UTC()
		result, updateErr := tx.ExecContext(r.Context(), `UPDATE oauth_tokens SET revoked_at=?,refresh_grace_until=? WHERE refresh_hash=? AND revoked_at=''`, now.Format(time.RFC3339Nano), now.Add(refreshTokenGracePeriod).Format(time.RFC3339Nano), refreshHash)
		if updateErr != nil {
			markDatabaseDiagnostic(r, updateErr)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), updateErr))
			return
		}
		affected, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			markDatabaseDiagnostic(r, rowsErr)
			writeOAuthError(w, r, databaseOAuthError(r.Context(), rowsErr))
			return
		}
		if affected != 1 {
			oauthTokenError(w, r, http.StatusBadRequest, "invalid_grant", "refresh_replay_race")
			return
		}
	}
	pair, err := newIssuedTokens(clientID, resource, requestedScope)
	if err != nil {
		oauthTokenError(w, r, http.StatusInternalServerError, "server_error", "token_generation_failed")
		return
	}
	if err := insertIssuedTokens(r.Context(), tx, pair); err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	if err := tx.Commit(); err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	writeTokenResponse(w, pair)
}

func tokenRateKey(r *http.Request) string {
	clientID := strings.TrimSpace(r.PostForm.Get("client_id"))
	refresh := strings.TrimSpace(r.PostForm.Get("refresh_token"))
	if clientID == "" && refresh == "" {
		return remoteKey(r, "token")
	}
	key := "token"
	if clientID != "" {
		key += ":client:" + store.HashSecret(clientID)
	}
	if refresh != "" {
		key += ":refresh:" + store.HashSecret(refresh)
	}
	return key
}

func (a *Service) Revoke(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		JSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "invalid_request"})
		return
	}
	form, ok := parseOAuthForm(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(r.Header.Get("Authorization")) != "" || hasUnsupportedClientAuthentication(form) {
		markOAuthDiagnostic(r, "unsupported_client_authentication")
		w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		JSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	if !a.allowRate(remoteKey(r, "revoke"), 60, 5*time.Minute) {
		markOAuthDiagnostic(r, "rate_limited")
		tooManyRequests(w, 5*time.Minute)
		return
	}
	raw := form.Get("token")
	if raw == "" {
		oauthTokenError(w, r, http.StatusBadRequest, "invalid_request", "token_missing")
		return
	}
	if _, err := a.Store.DB().ExecContext(r.Context(), `UPDATE oauth_tokens SET revoked_at=CASE WHEN revoked_at='' THEN ? ELSE revoked_at END,refresh_grace_until='' WHERE token_hash=? OR refresh_hash=?`, time.Now().UTC().Format(time.RFC3339Nano), store.HashSecret(raw), store.HashSecret(raw)); err != nil {
		markDatabaseDiagnostic(r, err)
		writeOAuthError(w, r, databaseOAuthError(r.Context(), err))
		return
	}
	w.WriteHeader(http.StatusOK)
}

// RevokeResourceTokens immediately invalidates every access/refresh token and
// authorization code issued for a project resource.
func (a *Service) RevokeResourceTokens(resource string) error {
	return a.RevokeResourceTokensContext(context.Background(), resource)
}

func (a *Service) RevokeResourceTokensContext(ctx context.Context, resource string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := a.Store.DB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET revoked_at=CASE WHEN revoked_at='' THEN ? ELSE revoked_at END,refresh_grace_until='' WHERE resource=?`, now, resource); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_codes SET used_at=? WHERE resource=? AND used_at=''`, now, resource); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrBearerDatabaseUnavailable distinguishes a transient database failure from
// invalid credentials so callers do not prompt clients to discard valid tokens.
var ErrBearerDatabaseUnavailable = errors.New("bearer authentication database unavailable")

func (a *Service) AuthenticateBearer(r *http.Request, resource string, required string) (*Claims, error) {
	return a.AuthenticateBearerContext(r.Context(), r, resource, required)
}

func (a *Service) AuthenticateBearerContext(ctx context.Context, r *http.Request, resource string, required string) (*Claims, error) {
	header := r.Header.Get("Authorization")
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return nil, errors.New("missing bearer token")
	}
	raw := parts[1]
	if raw == "" {
		return nil, errors.New("missing bearer token")
	}
	tokenHash := store.HashSecret(raw)
	var clientID, storedResource, scope, expires, revoked string
	err := a.Store.DB().QueryRowContext(ctx, `SELECT client_id,resource,scope,expires_at,revoked_at FROM oauth_tokens WHERE token_hash=?`, tokenHash).Scan(&clientID, &storedResource, &scope, &expires, &revoked)
	if err == nil {
		if revoked != "" || !future(expires) || storedResource != resource {
			return nil, errors.New("invalid bearer token")
		}
		return claimsForBearer(clientID, storedResource, scope, expires, required)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %w", ErrBearerDatabaseUnavailable, err)
	}

	projectToken, err := a.Store.FindMCPTokenByHash(ctx, tokenHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %w", ErrBearerDatabaseUnavailable, err)
	}
	if err != nil || projectToken == nil || a.ProjectResource(projectToken.ProjectID) != resource {
		return nil, errors.New("invalid bearer token")
	}
	return claimsForBearer("mcp_token:"+projectToken.ProjectID, resource, projectToken.Scope, "", required)
}

func claimsForBearer(clientID, resource, scope, expires, required string) (*Claims, error) {
	claims := &Claims{ClientID: clientID, Resource: resource, Scopes: make(map[string]bool)}
	for _, item := range strings.Fields(scope) {
		claims.Scopes[item] = true
	}
	if expires != "" {
		claims.Expires, _ = time.Parse(time.RFC3339Nano, expires)
	}
	if required != "" && !claims.Scopes[required] {
		return nil, fmt.Errorf("missing scope %s", required)
	}
	return claims, nil
}
