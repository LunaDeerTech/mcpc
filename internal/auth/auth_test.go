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
	"testing"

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
	tokenForm := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ClientID}, "redirect_uri": {"http://localhost:8765/callback"}, "code": {code.Query().Get("code")}, "code_verifier": {verifier}, "resource": {"https://mcpc.example.com/mcp/" + project.ID}}
	tokenReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokenForm.Encode()))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	token := httptest.NewRecorder()
	svc.Token(token, tokenReq)
	if token.Code != http.StatusOK {
		t.Fatalf("token: %d %s", token.Code, token.Body.String())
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
	if oldRefresh.Code != http.StatusBadRequest {
		t.Fatalf("refresh token should rotate, got %d %s", oldRefresh.Code, oldRefresh.Body.String())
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
