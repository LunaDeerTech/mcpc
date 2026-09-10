package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
)

func TestAuthorizationPKCEAndResourceBinding(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject("demo")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(db, "https://mcpc.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}
	register := httptest.NewRecorder()
	registerReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"test","redirect_uris":["http://localhost:8765/callback"],"token_endpoint_auth_method":"none"}`))
	registerReq.Header.Set("Content-Type", "application/json")
	svc.RegisterClient(register, registerReq)
	if register.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", register.Code, register.Body.String())
	}
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(register.Body.Bytes(), &client); err != nil {
		t.Fatal(err)
	}
	verifier := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {client.ClientID},
		"redirect_uri":          {"http://localhost:8765/callback"},
		"scope":                 {"files.read"},
		"resource":              {"https://mcpc.example.com/mcp/" + project.ID},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"state"},
	}
	get := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil)
	svc.Authorization(get, getReq)
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), "terra password") {
		t.Fatalf("consent page: %d %s", get.Code, get.Body.String())
	}
	post := httptest.NewRecorder()
	// Deliberately put OAuth parameters in the form body, as the rendered
	// consent page does, to verify the POST merge path.
	form := url.Values{}
	for key, values := range params {
		form[key] = values
	}
	form.Set("password", "secret")
	postReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Authorization(post, postReq)
	if post.Code != http.StatusFound {
		t.Fatalf("authorize: %d %s", post.Code, post.Body.String())
	}
	location := post.Header().Get("Location")
	if !strings.Contains(location, "code=") || !strings.Contains(location, "state=state") {
		t.Fatalf("missing code redirect: %s", location)
	}
	code, _ := url.Parse(location)
	if code.Query().Get("state") != "state" || code.Query().Get("iss") != svc.Issuer {
		t.Fatalf("OAuth callback must preserve state and iss: %s", location)
	}
	tokenForm := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ClientID}, "redirect_uri": {"http://localhost:8765/callback"}, "code": {code.Query().Get("code")}, "code_verifier": {verifier}, "resource": {"https://mcpc.example.com/mcp/" + project.ID}}
	tokenReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokenForm.Encode()))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	token := httptest.NewRecorder()
	svc.Token(token, tokenReq)
	if token.Code != http.StatusOK {
		t.Fatalf("token: %d %s", token.Code, token.Body.String())
	}
	if token.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token response must not be cached: %q", token.Header().Get("Cache-Control"))
	}
	var tokenPayload map[string]any
	data, _ := io.ReadAll(token.Body)
	if err := json.Unmarshal(data, &tokenPayload); err != nil || tokenPayload["access_token"] == nil {
		t.Fatalf("invalid token response: %s", data)
	}
	secondExchange := httptest.NewRecorder()
	secondReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokenForm.Encode()))
	secondReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(secondExchange, secondReq)
	if secondExchange.Code != http.StatusBadRequest {
		t.Fatalf("authorization code should be single-use, got %d %s", secondExchange.Code, secondExchange.Body.String())
	}
	refresh, ok := tokenPayload["refresh_token"].(string)
	if !ok || refresh == "" {
		t.Fatal("missing refresh token")
	}
	refreshForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client.ClientID}}
	refreshReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	refreshReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rotated := httptest.NewRecorder()
	svc.Token(rotated, refreshReq)
	if rotated.Code != http.StatusOK {
		t.Fatalf("refresh token exchange: %d %s", rotated.Code, rotated.Body.String())
	}
	oldRefresh := httptest.NewRecorder()
	oldRefreshReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	oldRefreshReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(oldRefresh, oldRefreshReq)
	if oldRefresh.Code != http.StatusOK {
		t.Fatalf("refresh token retry grace should succeed, got %d %s", oldRefresh.Code, oldRefresh.Body.String())
	}
	if _, err := db.DB().Exec(`UPDATE oauth_tokens SET refresh_grace_until=? WHERE refresh_hash=?`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), store.HashSecret(refresh)); err != nil {
		t.Fatal(err)
	}
	expiredGrace := httptest.NewRecorder()
	expiredGraceReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refreshForm.Encode()))
	expiredGraceReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(expiredGrace, expiredGraceReq)
	if expiredGrace.Code != http.StatusBadRequest || !strings.Contains(expiredGrace.Body.String(), `"invalid_grant"`) {
		t.Fatalf("expired refresh grace should fail with invalid_grant: %d %s", expiredGrace.Code, expiredGrace.Body.String())
	}
	if expiredGrace.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid_grant response must not be cached: %q", expiredGrace.Header().Get("Cache-Control"))
	}
}

func TestConcurrentRefreshRequestsBothSucceed(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}

	initial := httptest.NewRecorder()
	svc.issueTokens(initial, "client", "http://127.0.0.1:18180/mcp/project", "files.read")
	var payload struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(initial.Body.Bytes(), &payload); err != nil || payload.RefreshToken == "" {
		t.Fatalf("initial token response: %s", initial.Body.String())
	}

	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {payload.RefreshToken}, "client_id": {"client"}}
	recorders := []*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
	var wg sync.WaitGroup
	for i := range recorders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			svc.Token(recorders[i], req)
		}(i)
	}
	wg.Wait()
	for i, recorder := range recorders {
		if recorder.Code != http.StatusOK {
			t.Fatalf("concurrent refresh %d: %d %s", i, recorder.Code, recorder.Body.String())
		}
	}
}

func TestCIMDClientCallbackAndCodeExchange(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject("CIMD project")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(db, "https://mcpc.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}

	clientID := "https://chatgpt.com/backend-api/cimd-client"
	redirectURI := "https://chatgpt.com/connector_platform/oauth/callback"
	verifier := "cimd-verifier-abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {"files.read"},
		"resource":              {svc.ProjectResource(project.ID)},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"state":                 {"cimd-state"},
	}
	form := url.Values{}
	for key, values := range params {
		form[key] = values
	}
	form.Set("password", "secret")
	callback := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Authorization(callback, request)
	if callback.Code != http.StatusFound {
		t.Fatalf("CIMD authorization: %d %s", callback.Code, callback.Body.String())
	}
	location, err := url.Parse(callback.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if location.Query().Get("state") != "cimd-state" || location.Query().Get("iss") != svc.Issuer || location.Query().Get("code") == "" {
		t.Fatalf("CIMD callback lost OAuth parameters: %s", callback.Header().Get("Location"))
	}

	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code":          {location.Query().Get("code")},
		"code_verifier": {verifier},
		"resource":      {svc.ProjectResource(project.ID)},
	}
	token := httptest.NewRecorder()
	tokenRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokenForm.Encode()))
	tokenRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(token, tokenRequest)
	if token.Code != http.StatusOK {
		t.Fatalf("CIMD code exchange: %d %s", token.Code, token.Body.String())
	}
}

func TestRevokeImmediatelyDisablesRefreshGrace(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}

	initial := httptest.NewRecorder()
	svc.issueTokens(initial, "client", "http://127.0.0.1:18180/mcp/project", "files.read")
	var payload struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(initial.Body.Bytes(), &payload); err != nil || payload.RefreshToken == "" {
		t.Fatalf("initial token response: %s", initial.Body.String())
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {payload.RefreshToken}, "client_id": {"client"}}
	rotated := httptest.NewRecorder()
	rotatedReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	rotatedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(rotated, rotatedReq)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotate refresh token: %d %s", rotated.Code, rotated.Body.String())
	}

	revoke := httptest.NewRecorder()
	revokeReq := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{"token": {payload.RefreshToken}}.Encode()))
	revokeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Revoke(revoke, revokeReq)
	if revoke.Code != http.StatusOK || revoke.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("revoke: %d %s cache=%q", revoke.Code, revoke.Body.String(), revoke.Header().Get("Cache-Control"))
	}

	retry := httptest.NewRecorder()
	retryReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	retryReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(retry, retryReq)
	if retry.Code != http.StatusBadRequest || !strings.Contains(retry.Body.String(), `"invalid_grant"`) {
		t.Fatalf("revoked refresh token should fail immediately: %d %s", retry.Code, retry.Body.String())
	}
}

func TestTokenRateLimitUsesClientAndRefreshIdentity(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}

	formFor := func(clientID string) string {
		return url.Values{"grant_type": {"unsupported"}, "client_id": {clientID}}.Encode()
	}
	for i := 0; i < 60; i++ {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(formFor("client-a")))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		svc.Token(recorder, req)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("unexpected token rate warmup response %d: %d %s", i, recorder.Code, recorder.Body.String())
		}
	}
	blocked := httptest.NewRecorder()
	blockedReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(formFor("client-a")))
	blockedReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(blocked, blockedReq)
	if blocked.Code != http.StatusTooManyRequests || blocked.Header().Get("Retry-After") != "300" || blocked.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("token rate limit response: %d %s retry=%q cache=%q", blocked.Code, blocked.Body.String(), blocked.Header().Get("Retry-After"), blocked.Header().Get("Cache-Control"))
	}
	otherClient := httptest.NewRecorder()
	otherRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(formFor("client-b")))
	otherRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(otherClient, otherRequest)
	if otherClient.Code != http.StatusBadRequest {
		t.Fatalf("token limit should not be shared by client identity: %d %s", otherClient.Code, otherClient.Body.String())
	}
}

func TestPasswordOnlySessionAPI(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}

	unauth := httptest.NewRecorder()
	svc.Session(unauth, httptest.NewRequest(http.MethodGet, "/api/v1/session", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated session GET: %d %s", unauth.Code, unauth.Body.String())
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	svc.Session(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("session login: %d %s", login.Code, login.Body.String())
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("missing csrf token: %s", login.Body.String())
	}
	cookie := login.Result().Cookies()[0]

	check := httptest.NewRecorder()
	checkReq := httptest.NewRequest(http.MethodGet, "/api/v1/session", nil)
	checkReq.AddCookie(cookie)
	svc.Session(check, checkReq)
	if check.Code != http.StatusOK || !strings.Contains(check.Body.String(), session.CSRF) {
		t.Fatalf("session restore: %d %s", check.Code, check.Body.String())
	}

	badCSRF := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodDelete, "/api/v1/session", nil)
	badReq.AddCookie(cookie)
	svc.Session(badCSRF, badReq)
	if badCSRF.Code != http.StatusForbidden {
		t.Fatalf("delete without csrf: %d %s", badCSRF.Code, badCSRF.Body.String())
	}

	logout := httptest.NewRecorder()
	logoutReq := httptest.NewRequest(http.MethodDelete, "/api/v1/session", nil)
	logoutReq.AddCookie(cookie)
	logoutReq.Header.Set(CSRFHeader, session.CSRF)
	svc.Session(logout, logoutReq)
	if logout.Code != http.StatusNoContent {
		t.Fatalf("session logout: %d %s", logout.Code, logout.Body.String())
	}

	// The legacy form endpoint remains usable without an identity field. A
	// stale username is ignored rather than selecting another account.
	legacy := httptest.NewRecorder()
	legacyReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader("username=someone-else&password=secret"))
	legacyReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Login(legacy, legacyReq)
	if legacy.Code != http.StatusFound {
		t.Fatalf("password-only legacy login: %d %s", legacy.Code, legacy.Body.String())
	}
}

func TestLoginPageDoesNotExposeUsernameField(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	svc.Login(recorder, httptest.NewRequest(http.MethodGet, "/login", nil))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || strings.Contains(body, "name=\"username\"") || strings.Contains(body, "Username") {
		t.Fatalf("legacy login page should be password-only: %d %s", recorder.Code, body)
	}
}
