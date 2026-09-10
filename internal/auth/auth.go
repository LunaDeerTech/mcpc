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

	refreshTokenGracePeriod = 2 * time.Minute
)

var allowedScopes = map[string]bool{
	"files.read":       true,
	"files.write":      true,
	"commands.execute": true, "http.fetch": true, "tunnels.manage": true}

type Service struct {
	Store       *store.Store
	PublicURL   string
	AdminSecret string
	Issuer      string
	rateMu      sync.Mutex
	rate        map[string]rateEntry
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
	service := &Service{Store: s, PublicURL: publicURL, AdminSecret: adminSecret, Issuer: publicURL, rate: make(map[string]rateEntry)}
	// A password change followed by a restart must invalidate old browser
	// sessions immediately, rather than waiting for their normal expiry.
	if _, err := s.DB().Exec(`DELETE FROM web_sessions WHERE password_fingerprint<>?`, passwordFingerprint(adminSecret)); err != nil {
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
		"resource":               a.ProjectResource(projectID),
		"authorization_servers":  []string{a.Issuer},
		"scopes_supported":       scopeList(),
		"resource_documentation": a.PublicURL + "/projects/" + projectID,
	}
}

func scopeList() []string {
	return []string{"files.read", "files.write", "commands.execute", "http.fetch", "tunnels.manage"}
}
func (a *Service) AuthorizationMetadata() map[string]any {
	return map[string]any{
		"issuer": a.Issuer,
		"authorization_response_iss_parameter_supported": true,
		"authorization_endpoint":                         a.PublicURL + "/oauth/authorize",
		"token_endpoint":                                 a.PublicURL + "/oauth/token",
		"registration_endpoint":                          a.PublicURL + "/oauth/register",
		"client_id_metadata_document_supported":          true,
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
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	var expires, fingerprint string
	err = a.Store.DB().QueryRow(`SELECT expires_at,password_fingerprint FROM web_sessions WHERE token_hash=?`, store.HashSecret(c.Value)).Scan(&expires, &fingerprint)
	if err != nil {
		return false
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expires)
	if err != nil || !expiresAt.After(time.Now().UTC()) || subtle.ConstantTimeCompare([]byte(fingerprint), []byte(passwordFingerprint(a.AdminSecret))) != 1 {
		return false
	}
	return true
}

func (a *Service) CSRFToken(r *http.Request) string {
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return ""
	}
	var token string
	_ = a.Store.DB().QueryRow(`SELECT csrf_token FROM web_sessions WHERE token_hash=?`, store.HashSecret(c.Value)).Scan(&token)
	return token
}

func (a *Service) validCSRF(r *http.Request) bool {
	provided := r.Header.Get(CSRFHeader)
	if provided == "" {
		provided = r.FormValue(CSRFForm)
	}
	want := a.CSRFToken(r)
	return provided != "" && want != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(want)) == 1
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
	raw, csrf, err := a.newSession()
	if err != nil {
		return "", err
	}
	http.SetCookie(w, a.sessionCookie(raw, time.Now().UTC().Add(12*time.Hour)))
	return csrf, nil
}

func (a *Service) newSession() (string, string, error) {
	raw, err := randomToken(32)
	if err != nil {
		return "", "", err
	}
	csrf, err := randomToken(24)
	if err != nil {
		return "", "", err
	}
	now := time.Now().UTC()
	_, err = a.Store.DB().Exec(`INSERT INTO web_sessions(id,token_hash,csrf_token,password_fingerprint,expires_at,created_at) VALUES(?,?,?,?,?,?)`, uuid.NewString(), store.HashSecret(raw), csrf, passwordFingerprint(a.AdminSecret), now.Add(12*time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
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
	JSON(w, http.StatusOK, a.ProtectedResourceMetadata(projectID))
}

func (a *Service) AuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	JSON(w, http.StatusOK, a.AuthorizationMetadata())
}

type clientMetadata struct {
	ClientID                string   `json:"client_id,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
}

func (a *Service) RegisterClient(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !a.allowRate(remoteKey(r, "register"), 20, time.Hour) {
		tooManyRequests(w, time.Hour)
		return
	}
	var meta clientMetadata
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&meta); err != nil {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	if len(meta.RedirectURIs) == 0 || !validRedirects(meta.RedirectURIs) {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
		return
	}
	clientID := "mcpc_" + uuid.NewString()
	metaJSON, _ := json.Marshal(meta)
	_, err := a.Store.DB().Exec(`INSERT INTO oauth_clients(id,client_id,metadata_json,created_at) VALUES(?,?,?,?)`, uuid.NewString(), clientID, metaJSON, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		markOAuthDiagnostic(r, "database_error")
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "registration_failed"})
		return
	}
	meta.ClientID = clientID
	JSON(w, http.StatusCreated, meta)
}

func validRedirects(redirects []string) bool {
	for _, raw := range redirects {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return false
		}
		if u.Scheme == "http" {
			if u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1" {
				return false
			}
		} else if u.Scheme == "https" {
			host := strings.ToLower(u.Hostname())
			if host != "localhost" && host != "127.0.0.1" && host != "::1" && host != "chatgpt.com" && !strings.HasSuffix(host, ".chatgpt.com") && host != "chat.openai.com" && !strings.HasSuffix(host, ".chat.openai.com") {
				return false
			}
		} else {
			return false
		}
	}
	return true
}

func (a *Service) Authorization(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	allowed := a.allowRate(remoteKey(r, "authorize"), 30, 5*time.Minute)
	q := r.URL.Query()
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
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
	scope, err := a.ValidateAuthorizationRequest(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !allowed {
		w.Header().Set("Retry-After", "300")
		a.consentError(w, r, q, "rate_limited")
		return
	}
	authenticated := a.ValidSession(r)
	switch r.Method {
	case http.MethodGet:
		a.renderConsent(w, r, q, "", !authenticated, a.CSRFToken(r))
		return
	case http.MethodPost:
		if r.FormValue("decision") == "deny" {
			// Denial creates no credentials and needs no password. For existing
			// sessions retain the same CSRF protection as the grant path.
			if authenticated && !a.validCSRF(r) {
				a.consentError(w, r, q, "csrf_failed")
				return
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
			if err := a.createSession(w); err != nil {
				markOAuthDiagnostic(r, "database_error")
				a.consentError(w, r, q, "server_error")
				return
			}
			a.issueAuthorizationCode(w, r, q, scope)
			return
		}
		if !a.validCSRF(r) {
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
	clean := url.Values{}
	for _, key := range []string{"response_type", "client_id", "redirect_uri", "resource", "scope", "code_challenge", "code_challenge_method", "state"} {
		if value := q.Get(key); value != "" {
			clean.Set(key, value)
		}
	}
	clean.Set("error", code)
	http.Redirect(w, r, "/oauth/authorize?"+clean.Encode(), http.StatusSeeOther)
}

type ConsentDisplay struct {
	ClientName  string   `json:"client_name"`
	ProjectName string   `json:"project_name"`
	ProjectID   string   `json:"project_id"`
	Resource    string   `json:"resource"`
	Scopes      []string `json:"scopes"`
}

func (a *Service) AuthorizationDisplay(q url.Values) (*ConsentDisplay, error) {
	scope, err := a.ValidateAuthorizationRequest(q)
	if err != nil {
		return nil, err
	}
	id := strings.TrimPrefix(q.Get("resource"), a.PublicURL+"/mcp/")
	project, err := a.Store.GetProject(id)
	if err != nil {
		return nil, err
	}
	name := "ChatGPT"
	var raw string
	if err := a.Store.DB().QueryRow(`SELECT metadata_json FROM oauth_clients WHERE client_id=?`, q.Get("client_id")).Scan(&raw); err == nil {
		var metadata clientMetadata
		if err := json.Unmarshal([]byte(raw), &metadata); err != nil {
			return nil, err
		}
		name = strings.TrimSpace(metadata.ClientName)
		if name == "" {
			name = q.Get("client_id")
		}
	}
	return &ConsentDisplay{ClientName: name, ProjectName: project.Name, ProjectID: id, Resource: a.ProjectResource(id), Scopes: strings.Fields(scope)}, nil
}

// ValidateAuthorizationRequest checks the complete set of OAuth parameters
// without rendering a response. Terra uses it before handing a valid GET
// request to the embedded SPA, while Authorization uses it for the POST that
// actually issues the code.
func (a *Service) ValidateAuthorizationRequest(q url.Values) (string, error) {
	if q.Get("response_type") != "code" || q.Get("client_id") == "" || q.Get("redirect_uri") == "" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		return "", errors.New("invalid authorization request")
	}
	if !a.validClientRedirect(q.Get("client_id"), q.Get("redirect_uri")) || !a.validResource(q.Get("resource")) {
		return "", errors.New("invalid client or resource")
	}
	scope := normalizeScopes(q.Get("scope"))
	if scope == "" {
		scope = "files.read"
	}
	if !validScopeString(scope) {
		return "", errors.New("invalid scope")
	}
	return scope, nil
}

func (a *Service) validResource(resource string) bool {
	prefix := a.PublicURL + "/mcp/"
	if !strings.HasPrefix(resource, prefix) {
		return false
	}
	projectID := strings.TrimPrefix(resource, prefix)
	if projectID == "" || strings.ContainsAny(projectID, "/?#") {
		return false
	}
	_, err := a.Store.GetProject(projectID)
	return err == nil
}

func (a *Service) validClientRedirect(clientID, redirect string) bool {
	var metadata string
	err := a.Store.DB().QueryRow(`SELECT metadata_json FROM oauth_clients WHERE client_id=?`, clientID).Scan(&metadata)
	if err == nil {
		var meta clientMetadata
		if json.Unmarshal([]byte(metadata), &meta) == nil {
			for _, candidate := range meta.RedirectURIs {
				if candidate == redirect {
					return true
				}
			}
		}
		return false
	}
	// ChatGPT CIMD clients are stable HTTPS metadata URLs. Only accept the
	// official callback family; no arbitrary URL fetch is performed.
	return (strings.HasPrefix(clientID, "https://chatgpt.com/") || strings.HasPrefix(clientID, "https://chat.openai.com/")) && validRedirects([]string{redirect})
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
		a.consentError(w, r, q, "server_error")
		return
	}
	resource := q.Get("resource")
	expires := time.Now().UTC().Add(5 * time.Minute)
	_, err = a.Store.DB().Exec(`INSERT INTO oauth_codes(code_hash,client_id,redirect_uri,resource,scope,code_challenge,expires_at) VALUES(?,?,?,?,?,?,?)`, store.HashSecret(code), q.Get("client_id"), q.Get("redirect_uri"), resource, scope, q.Get("code_challenge"), expires.Format(time.RFC3339Nano))
	if err != nil {
		markOAuthDiagnostic(r, "database_error")
		a.consentError(w, r, q, "server_error")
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

var consentPage = template.Must(template.New("consent").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>MCPC Authorization</title><style>body{font-family:system-ui,sans-serif;max-width:34rem;margin:8vh auto;padding:1rem;background:#f6f7f9}main{background:#fff;padding:2rem;border:1px solid #ddd;border-radius:12px}input,button{width:100%;box-sizing:border-box;padding:.7rem;margin:.45rem 0;font:inherit}button{background:#111;color:#fff;border:0;border-radius:6px}.error{color:#a11}</style></head><body><main><h1>Authorize MCPC</h1><p>ChatGPT is requesting access to this project.</p><p><code>{{.Scope}}</code></p>{{if .Error}}<p class="error">{{.Error}}</p>{{end}}<form method="post">{{range $k,$vals := .Params}}{{range $vals}}<input type="hidden" name="{{$k}}" value="{{.}}">{{end}}{{end}}{{if .NeedsPassword}}<label>terra password<input type="password" name="password" required autofocus></label>{{else}}<input type="hidden" name="csrf_token" value="{{.CSRF}}">{{end}}<button type="submit">Allow</button></form></main></body></html>`))

func (a *Service) renderConsent(w http.ResponseWriter, r *http.Request, q url.Values, message string, needsPassword bool, csrf string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = consentPage.Execute(w, map[string]any{"Params": q, "Scope": normalizeScopes(q.Get("scope")), "Error": message, "NeedsPassword": needsPassword, "CSRF": csrf, "RequestURI": r.URL.RequestURI()})
}

func (a *Service) Token(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if r.Method != http.MethodPost {
		JSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "invalid_request"})
		return
	}
	if err := r.ParseForm(); err != nil {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	if !a.allowRate(tokenRateKey(r), 60, 5*time.Minute) {
		tooManyRequests(w, 5*time.Minute)
		return
	}
	switch r.FormValue("grant_type") {
	case "authorization_code":
		a.exchangeCode(w, r)
	case "refresh_token":
		a.refreshToken(w, r)
	default:
		JSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

func (a *Service) exchangeCode(w http.ResponseWriter, r *http.Request) {
	raw := r.FormValue("code")
	if raw == "" {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	var clientID, redirectURI, resource, scope, challenge, expires, used string
	err := a.Store.DB().QueryRow(`SELECT client_id,redirect_uri,resource,scope,code_challenge,expires_at,used_at FROM oauth_codes WHERE code_hash=?`, store.HashSecret(raw)).Scan(&clientID, &redirectURI, &resource, &scope, &challenge, &expires, &used)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		} else {
			markOAuthDiagnostic(r, "database_error")
			JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		}
		return
	}
	if used != "" || !future(expires) || clientID != r.FormValue("client_id") || redirectURI != r.FormValue("redirect_uri") || !verifyPKCE(r.FormValue("code_verifier"), challenge) {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if resource != r.FormValue("resource") && r.FormValue("resource") != "" {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	result, updateErr := a.Store.DB().Exec(`UPDATE oauth_codes SET used_at=? WHERE code_hash=? AND used_at=''`, time.Now().UTC().Format(time.RFC3339Nano), store.HashSecret(raw))
	if updateErr != nil {
		markOAuthDiagnostic(r, "database_error")
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	affected, err := result.RowsAffected()
	if err != nil {
		markOAuthDiagnostic(r, "database_error")
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	if affected != 1 {
		// A concurrent exchange may have consumed this one-time code between
		// the validation query and the conditional update.
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	a.issueTokens(w, clientID, resource, scope, r)
}

func verifyPKCE(verifier, challenge string) bool {
	if verifier == "" || challenge == "" {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func future(raw string) bool {
	t, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil && t.After(time.Now().UTC())
}

func (a *Service) issueTokens(w http.ResponseWriter, clientID, resource, scope string, requests ...*http.Request) {
	noStore(w)
	access, err := randomToken(32)
	if err != nil {
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	refresh, err := randomToken(48)
	if err != nil {
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	now := time.Now().UTC()
	_, err = a.Store.DB().Exec(`INSERT INTO oauth_tokens(token_hash,token_type,client_id,resource,scope,expires_at,refresh_hash,refresh_expires_at) VALUES(?,?,?,?,?,?,?,?)`, store.HashSecret(access), "Bearer", clientID, resource, scope, now.Add(15*time.Minute).Format(time.RFC3339Nano), store.HashSecret(refresh), now.Add(30*24*time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		if len(requests) > 0 {
			markOAuthDiagnostic(requests[0], "database_error")
		}
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	JSON(w, http.StatusOK, map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": 900, "refresh_token": refresh, "scope": scope})
}

func (a *Service) refreshToken(w http.ResponseWriter, r *http.Request) {
	raw := r.FormValue("refresh_token")
	refreshHash := store.HashSecret(raw)
	var tokenHash, clientID, resource, scope, expires, refreshExpires, graceUntil, revoked string
	err := a.Store.DB().QueryRow(`SELECT token_hash,client_id,resource,scope,expires_at,refresh_expires_at,refresh_grace_until,revoked_at FROM oauth_tokens WHERE refresh_hash=?`, refreshHash).Scan(&tokenHash, &clientID, &resource, &scope, &expires, &refreshExpires, &graceUntil, &revoked)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		} else {
			markOAuthDiagnostic(r, "database_error")
			JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		}
		return
	}
	if !future(refreshExpires) || (r.FormValue("client_id") != "" && r.FormValue("client_id") != clientID) {
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if revoked != "" {
		if !future(graceUntil) {
			JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		// A retry of the just-rotated token is safe for a short window. This
		// covers concurrent refreshes and a lost response without making the
		// refresh token permanently reusable.
		a.issueTokens(w, clientID, resource, scope, r)
		return
	}
	now := time.Now().UTC()
	result, updateErr := a.Store.DB().Exec(`UPDATE oauth_tokens SET revoked_at=?,refresh_grace_until=? WHERE token_hash=? AND revoked_at=''`, now.Format(time.RFC3339Nano), now.Add(refreshTokenGracePeriod).Format(time.RFC3339Nano), tokenHash)
	if updateErr != nil {
		markOAuthDiagnostic(r, "database_error")
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	affected, err := result.RowsAffected()
	if err != nil {
		markOAuthDiagnostic(r, "database_error")
		JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	if affected != 1 {
		// Another request may have won the conditional rotation race. Re-read
		// the row and honor the same short retry grace if it did.
		active, graceErr := a.refreshGraceActive(refreshHash, clientID)
		if graceErr != nil {
			markOAuthDiagnostic(r, "database_error")
			JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
		if active {
			a.issueTokens(w, clientID, resource, scope, r)
			return
		}
		JSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	a.issueTokens(w, clientID, resource, scope, r)
}

func (a *Service) refreshGraceActive(refreshHash, expectedClientID string) (bool, error) {
	var clientID, refreshExpires, graceUntil, revoked string
	err := a.Store.DB().QueryRow(`SELECT client_id,refresh_expires_at,refresh_grace_until,revoked_at FROM oauth_tokens WHERE refresh_hash=?`, refreshHash).Scan(&clientID, &refreshExpires, &graceUntil, &revoked)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return clientID == expectedClientID && revoked != "" && future(refreshExpires) && future(graceUntil), nil
}

func tokenRateKey(r *http.Request) string {
	clientID := strings.TrimSpace(r.FormValue("client_id"))
	refresh := strings.TrimSpace(r.FormValue("refresh_token"))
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
	if !a.allowRate(remoteKey(r, "revoke"), 60, 5*time.Minute) {
		tooManyRequests(w, 5*time.Minute)
		return
	}
	raw := r.FormValue("token")
	if raw != "" {
		if _, err := a.Store.DB().Exec(`UPDATE oauth_tokens SET revoked_at=?,refresh_grace_until='' WHERE token_hash=? OR refresh_hash=?`, time.Now().UTC().Format(time.RFC3339Nano), store.HashSecret(raw), store.HashSecret(raw)); err != nil {
			markOAuthDiagnostic(r, "database_error")
			JSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// RevokeResourceTokens immediately invalidates every access/refresh token and
// authorization code issued for a project resource.
func (a *Service) RevokeResourceTokens(resource string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := a.Store.DB().Exec(`UPDATE oauth_tokens SET revoked_at=CASE WHEN revoked_at='' THEN ? ELSE revoked_at END,refresh_grace_until='' WHERE resource=?`, now, resource); err != nil {
		return err
	}
	_, err := a.Store.DB().Exec(`UPDATE oauth_codes SET used_at=? WHERE resource=? AND used_at=''`, now, resource)
	return err
}

func (a *Service) AuthenticateBearer(r *http.Request, resource string, required string) (*Claims, error) {
	header := r.Header.Get("Authorization")
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return nil, errors.New("missing bearer token")
	}
	raw := parts[1]
	if raw == "" {
		return nil, errors.New("missing bearer token")
	}
	var clientID, storedResource, scope, expires, revoked string
	err := a.Store.DB().QueryRow(`SELECT client_id,resource,scope,expires_at,revoked_at FROM oauth_tokens WHERE token_hash=?`, store.HashSecret(raw)).Scan(&clientID, &storedResource, &scope, &expires, &revoked)
	if err != nil || revoked != "" || !future(expires) || storedResource != resource {
		return nil, errors.New("invalid bearer token")
	}
	claims := &Claims{ClientID: clientID, Resource: storedResource, Scopes: make(map[string]bool)}
	for _, item := range strings.Fields(scope) {
		claims.Scopes[item] = true
	}
	claims.Expires, _ = time.Parse(time.RFC3339Nano, expires)
	if required != "" && !claims.Scopes[required] {
		return nil, fmt.Errorf("missing scope %s", required)
	}
	return claims, nil
}
