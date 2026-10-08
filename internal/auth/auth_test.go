package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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

func TestProjectMCPBearerTokenLifecycleAndIsolation(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	project, err := db.CreateProject("Bearer project")
	if err != nil {
		t.Fatal(err)
	}
	otherProject, err := db.CreateProject("Other bearer project")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(db, "https://mcpc.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}

	firstRaw, _, err := svc.IssueMCPTokenContext(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(firstRaw, "mcpc_pat_") {
		t.Fatalf("unexpected project bearer token format: %q", firstRaw)
	}
	var persistedHash string
	if err := db.DB().QueryRow(`SELECT token_hash FROM mcp_tokens WHERE project_id=?`, project.ID).Scan(&persistedHash); err != nil {
		t.Fatal(err)
	}
	if persistedHash == firstRaw || persistedHash != store.HashSecret(firstRaw) {
		t.Fatalf("project bearer token was not stored as its SHA-256 hash: %q", persistedHash)
	}

	authenticate := func(raw, resource, query string) (*Claims, error) {
		req := httptest.NewRequest(http.MethodGet, "/mcp/"+project.ID+query, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		return svc.AuthenticateBearerContext(context.Background(), req, resource, "files.read")
	}
	claims, err := authenticate(firstRaw, svc.ProjectResource(project.ID), "")
	if err != nil {
		t.Fatalf("valid project bearer token rejected: %v", err)
	}
	if claims.ClientID != "mcp_token:"+project.ID || claims.Resource != svc.ProjectResource(project.ID) || claims.Expires != (time.Time{}) {
		t.Fatalf("unexpected project bearer claims: %#v", claims)
	}
	for _, scope := range strings.Fields(ProjectMCPTokenScope()) {
		if !claims.Scopes[scope] {
			t.Fatalf("project bearer token missing default scope %q: %#v", scope, claims.Scopes)
		}
	}
	if _, err := authenticate(firstRaw, svc.ProjectResource(otherProject.ID), ""); err == nil {
		t.Fatal("project bearer token must not authenticate against another project resource")
	}
	queryOnly := httptest.NewRequest(http.MethodGet, "/mcp/"+project.ID+"?access_token="+url.QueryEscape(firstRaw), nil)
	if _, err := svc.AuthenticateBearerContext(context.Background(), queryOnly, svc.ProjectResource(project.ID), "files.read"); err == nil {
		t.Fatal("query-string bearer tokens must not be accepted")
	}
	if _, err := authenticate(firstRaw, svc.ProjectResource(project.ID), ""); err != nil {
		t.Fatal(err)
	}

	secondRaw, _, err := svc.IssueMCPTokenContext(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if secondRaw == firstRaw {
		t.Fatal("rotation generated the same project bearer token")
	}
	if _, err := authenticate(firstRaw, svc.ProjectResource(project.ID), ""); err == nil {
		t.Fatal("rotating a project bearer token must invalidate the old token")
	}
	if _, err := authenticate(secondRaw, svc.ProjectResource(project.ID), ""); err != nil {
		t.Fatalf("rotated project bearer token rejected: %v", err)
	}

	if err := svc.RevokeMCPTokenContext(context.Background(), project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(secondRaw, svc.ProjectResource(project.ID), ""); err == nil {
		t.Fatal("revoking a project bearer token must invalidate it")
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

	clientID := chatGPTClientID
	redirectURI := chatGPTRedirectURI
	verifier := strings.Repeat("c", 43)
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

func TestChatGPTPreRegisteredCIMDDoesNotRequireOutboundFetch(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "https://mcpc.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}
	fetches := 0
	svc.cimdFetch = func(context.Context, string) (cimdFetchResult, error) {
		fetches++
		return cimdFetchResult{}, errors.New("chatgpt.com is unreachable")
	}
	metadata, err := svc.loadCIMD(context.Background(), chatGPTClientID)
	if err != nil {
		t.Fatalf("pre-registered ChatGPT client should load without network: %v", err)
	}
	if fetches != 0 || metadata.ClientName != "ChatGPT" || metadata.TokenEndpointAuthMethod != "none" || len(metadata.RedirectURIs) != 1 || metadata.RedirectURIs[0] != chatGPTRedirectURI {
		t.Fatalf("unexpected pre-registered ChatGPT metadata: fetches=%d metadata=%#v", fetches, metadata)
	}
	if _, ok := preRegisteredChatGPTMetadata("https://chatgpt.com/oauth/other-client.json"); ok {
		t.Fatal("arbitrary ChatGPT client metadata URL was pre-registered")
	}
}

func TestOAuthMetadataAndPublicClientRegistration(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "https://mcpc.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}
	metadata := svc.AuthorizationMetadata()
	if !containsValue(metadata["response_types_supported"].([]string), "code") || !containsValue(metadata["response_modes_supported"].([]string), "query") || !containsValue(metadata["grant_types_supported"].([]string), "refresh_token") || metadata["revocation_endpoint"] != "https://mcpc.example.com/oauth/revoke" {
		t.Fatalf("incomplete authorization metadata: %#v", metadata)
	}
	protected := svc.ProtectedResourceMetadata("project")
	if !containsValue(protected["bearer_methods_supported"].([]string), "header") {
		t.Fatalf("protected resource metadata must declare header bearer auth: %#v", protected)
	}

	registration := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"public client","redirect_uris":["http://localhost:8765/callback"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"scope":"files.read files.write","token_endpoint_auth_method":"none"}`))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	svc.RegisterClient(registration, request)
	if registration.Code != http.StatusCreated || registration.Header().Get("Cache-Control") != "no-store" || registration.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("public client registration response: %d %s cache=%q pragma=%q", registration.Code, registration.Body.String(), registration.Header().Get("Cache-Control"), registration.Header().Get("Pragma"))
	}
	var response clientMetadata
	if err := json.Unmarshal(registration.Body.Bytes(), &response); err != nil || response.ClientID == "" || response.ClientIDIssuedAt <= 0 || response.TokenEndpointAuthMethod != "none" || !containsValue(response.GrantTypes, "refresh_token") {
		t.Fatalf("registration response omitted public metadata: %s", registration.Body.String())
	}

	invalid := httptest.NewRecorder()
	invalidRequest := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["http://localhost:8765/callback"],"token_endpoint_auth_method":"client_secret_basic"}`))
	invalidRequest.Header.Set("Content-Type", "application/json")
	svc.RegisterClient(invalid, invalidRequest)
	if invalid.Code != http.StatusBadRequest || !strings.Contains(invalid.Body.String(), "invalid_client_metadata") {
		t.Fatalf("confidential client registration should be rejected: %d %s", invalid.Code, invalid.Body.String())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCIMDFetchValidationAndCache(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "https://mcpc.example.com", "secret")
	if err != nil {
		t.Fatal(err)
	}
	clientID := "https://cimd.test/client.json"
	redirectURI := "https://chatgpt.com/connector_platform/oauth/callback"
	body := `{"client_id":"` + clientID + `","client_name":"CIMD client","redirect_uris":["` + redirectURI + `"],"grant_types":["authorization_code"],"response_types":["code"],"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],"scope":"files.read"}`
	requests := 0
	svc.cimdHostValidator = func(context.Context, string) error { return nil }
	svc.cimdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"max-age=600"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	first, err := svc.loadCIMD(context.Background(), clientID)
	if err != nil || first.ClientName != "CIMD client" || first.TokenEndpointAuthMethod != "none" {
		t.Fatalf("CIMD fetch: %#v %v", first, err)
	}
	if _, err := svc.loadCIMD(context.Background(), clientID); err != nil || requests != 1 {
		t.Fatalf("CIMD metadata should be cached: requests=%d err=%v", requests, err)
	}

	badContentID := "https://cimd.test/bad-content.json"
	svc.cimdHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	_, err = svc.loadCIMD(context.Background(), badContentID)
	var oauthErr *oauthError
	if !errors.As(err, &oauthErr) || oauthErr.diagnostic != "client_metadata_content_type_invalid" {
		t.Fatalf("wrong CIMD content type should be diagnosed: %v", err)
	}

	timeoutID := "https://cimd.test/timeout.json"
	svc.cimdHTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})}
	_, err = svc.loadCIMD(context.Background(), timeoutID)
	if !errors.As(err, &oauthErr) || oauthErr.diagnostic != "client_metadata_fetch_timeout" {
		t.Fatalf("CIMD timeout should be diagnosed: %v", err)
	}

	redirectID := "https://cimd.test/redirect.json"
	svc.cimdHTTPClient = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": []string{"https://other.test/client.json"}}, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
		}),
		CheckRedirect: cimdRedirectPolicy,
	}
	_, err = svc.loadCIMD(context.Background(), redirectID)
	if !errors.As(err, &oauthErr) || oauthErr.diagnostic != "client_metadata_fetch_failed" {
		t.Fatalf("cross-origin CIMD redirect should fail safely: %v", err)
	}

	if err := validatePublicHost(context.Background(), "127.0.0.1"); err == nil {
		t.Fatal("CIMD SSRF validation accepted loopback address")
	}
	if err := validatePublicHost(context.Background(), "localhost"); err == nil {
		t.Fatal("CIMD SSRF validation accepted localhost")
	}
	if _, err := parseCIMDURL("http://cimd.test/client.json"); err == nil {
		t.Fatal("CIMD accepted non-HTTPS client metadata URL")
	}
}

func TestOAuthTokenAndRevokeRejectSensitiveQueryParameters(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}
	token := httptest.NewRecorder()
	tokenRequest := httptest.NewRequest(http.MethodPost, "/oauth/token?grant_type=refresh_token", strings.NewReader("refresh_token=ignored"))
	tokenRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(token, tokenRequest)
	if token.Code != http.StatusBadRequest || token.Header().Get("Cache-Control") != "no-store" || !strings.Contains(token.Body.String(), `"invalid_request"`) {
		t.Fatalf("token query parameter should be rejected: %d %s", token.Code, token.Body.String())
	}
	clientSecret := httptest.NewRecorder()
	clientSecretRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("grant_type=unsupported&client_secret=secret"))
	clientSecretRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(clientSecret, clientSecretRequest)
	if clientSecret.Code != http.StatusUnauthorized || clientSecret.Header().Get("WWW-Authenticate") == "" || !strings.Contains(clientSecret.Body.String(), `"invalid_client"`) {
		t.Fatalf("unsupported client authentication should be rejected: %d %s", clientSecret.Code, clientSecret.Body.String())
	}
	revoke := httptest.NewRecorder()
	revokeRequest := httptest.NewRequest(http.MethodPost, "/oauth/revoke?token=ignored", strings.NewReader("token=body"))
	revokeRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Revoke(revoke, revokeRequest)
	if revoke.Code != http.StatusBadRequest || revoke.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("revoke query parameter should be rejected: %d %s", revoke.Code, revoke.Body.String())
	}
}

func TestRefreshScopeCanOnlyBeReduced(t *testing.T) {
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
	svc.issueTokens(initial, "client", "http://127.0.0.1:18180/mcp/project", "files.read files.write")
	var initialPayload struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(initial.Body.Bytes(), &initialPayload); err != nil || initialPayload.RefreshToken == "" {
		t.Fatalf("initial token response: %s", initial.Body.String())
	}
	narrowForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {initialPayload.RefreshToken}, "client_id": {"client"}, "scope": {"files.read"}}
	narrow := httptest.NewRecorder()
	narrowRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(narrowForm.Encode()))
	narrowRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(narrow, narrowRequest)
	if narrow.Code != http.StatusOK || !strings.Contains(narrow.Body.String(), `"scope":"files.read"`) {
		t.Fatalf("refresh scope reduction failed: %d %s", narrow.Code, narrow.Body.String())
	}
	overbroadForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {initialPayload.RefreshToken}, "client_id": {"client"}, "scope": {"commands.execute"}}
	overbroad := httptest.NewRecorder()
	overbroadRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(overbroadForm.Encode()))
	overbroadRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(overbroad, overbroadRequest)
	if overbroad.Code != http.StatusBadRequest || !strings.Contains(overbroad.Body.String(), `"invalid_scope"`) {
		t.Fatalf("refresh scope expansion should fail: %d %s", overbroad.Code, overbroad.Body.String())
	}
	mismatchedResourceForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {initialPayload.RefreshToken}, "client_id": {"client"}, "resource": {"http://127.0.0.1:18180/mcp/other"}}
	mismatchedResource := httptest.NewRecorder()
	mismatchedResourceRequest := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(mismatchedResourceForm.Encode()))
	mismatchedResourceRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Token(mismatchedResource, mismatchedResourceRequest)
	if mismatchedResource.Code != http.StatusBadRequest || !strings.Contains(mismatchedResource.Body.String(), `"invalid_grant"`) {
		t.Fatalf("refresh resource expansion should fail: %d %s", mismatchedResource.Code, mismatchedResource.Body.String())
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

func TestComputerScopeDiscoveryAndExistingCredentialIsolation(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "computer.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject("Computer scope")
	if err != nil {
		t.Fatal(err)
	}
	legacyScope := "files.read files.write commands.execute http.fetch tunnels.manage"
	legacyPAT := "mcpc_pat_legacy"
	if err := db.ReplaceMCPToken(context.Background(), project.ID, store.HashSecret(legacyPAT), legacyScope, time.Now()); err != nil {
		t.Fatal(err)
	}
	svc, err := New(db, "http://127.0.0.1:18180", "secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, metadata := range []map[string]any{svc.AuthorizationMetadata(), svc.ProtectedResourceMetadata(project.ID)} {
		found := false
		for _, scope := range metadata["scopes_supported"].([]string) {
			found = found || scope == "computer.use"
		}
		if !found {
			t.Fatal("computer.use must be discoverable")
		}
	}
	if !validScopeString("computer.use") {
		t.Fatal("computer.use must be accepted as an OAuth scope")
	}
	authenticate := func(raw, required string) (*Claims, error) {
		r := httptest.NewRequest(http.MethodPost, "/mcp/"+project.ID, nil)
		r.Header.Set("Authorization", "Bearer "+raw)
		return svc.AuthenticateBearerContext(context.Background(), r, svc.ProjectResource(project.ID), required)
	}
	claims, err := authenticate(legacyPAT, "files.read")
	if err != nil || claims.Scopes["computer.use"] {
		t.Fatalf("old project token scope changed: %#v, %v", claims, err)
	}
	if _, err := authenticate(legacyPAT, "computer.use"); err == nil {
		t.Fatal("old project token must not gain desktop access")
	}
	raw, _, err := svc.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(raw, "computer.use"); err != nil {
		t.Fatalf("new project token must include desktop scope: %v", err)
	}

	initial := httptest.NewRecorder()
	svc.issueTokens(initial, "client", svc.ProjectResource(project.ID), legacyScope)
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(initial.Body.Bytes(), &payload); err != nil || payload.RefreshToken == "" {
		t.Fatalf("initial OAuth response failed: %s", initial.Body.String())
	}
	if _, err := authenticate(payload.AccessToken, "computer.use"); err == nil {
		t.Fatal("old OAuth token must not gain desktop access")
	}
	refresh := func(scope string) *httptest.ResponseRecorder {
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {payload.RefreshToken}, "client_id": {"client"}}
		if scope != "" {
			form.Set("scope", scope)
		}
		r := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		svc.Token(w, r)
		return w
	}
	expanded := refresh(legacyScope + " computer.use")
	if expanded.Code != http.StatusBadRequest || !strings.Contains(expanded.Body.String(), "invalid_scope") {
		t.Fatalf("refresh expanded old OAuth scope: %d %s", expanded.Code, expanded.Body.String())
	}
	refreshed := refresh("")
	if err := json.Unmarshal(refreshed.Body.Bytes(), &payload); err != nil || refreshed.Code != http.StatusOK || payload.Scope != legacyScope {
		t.Fatalf("default refresh must preserve original scopes: %d %s", refreshed.Code, refreshed.Body.String())
	}
	if _, err := authenticate(payload.AccessToken, "computer.use"); err == nil {
		t.Fatal("refreshed old OAuth token must not gain desktop access")
	}
}
