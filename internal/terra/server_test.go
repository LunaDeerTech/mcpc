package terra

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestEmbeddedFrontendAndOverview(t *testing.T) {
	web := fstest.MapFS{
		"index.html":    &fstest.MapFile{Data: []byte("<!doctype html><div id=app>MCPC SPA</div>")},
		"assets/app.js": &fstest.MapFile{Data: []byte("console.log('ok')")},
	}
	server, err := New(Config{PublicURL: "http://127.0.0.1:18180", AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db"), Web: web})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	project, err := server.store.CreateProject("workspace")
	if err != nil {
		t.Fatal(err)
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected session cookie, got %d", len(cookies))
	}
	emptyMounts := httptest.NewRecorder()
	emptyMountsReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/mounts", nil)
	emptyMountsReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(emptyMounts, emptyMountsReq)
	if emptyMounts.Code != http.StatusOK || strings.TrimSpace(emptyMounts.Body.String()) != "[]" {
		t.Fatalf("empty project mounts should be an empty JSON array: %d %s", emptyMounts.Code, emptyMounts.Body.String())
	}
	var loginPayload struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &loginPayload); err != nil || loginPayload.CSRF == "" {
		t.Fatal("missing session csrf")
	}

	deep := httptest.NewRecorder()
	deepReq := httptest.NewRequest(http.MethodGet, "/projects/"+project.ID, nil)
	deepReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(deep, deepReq)
	if deep.Code != http.StatusOK || !strings.Contains(deep.Body.String(), "MCPC SPA") {
		t.Fatalf("deep link fallback: %d %s", deep.Code, deep.Body.String())
	}

	asset := httptest.NewRecorder()
	assetReq := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	assetReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(asset, assetReq)
	if asset.Code != http.StatusOK || !strings.HasPrefix(asset.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(asset.Body.String(), "console.log") {
		t.Fatalf("asset serving: %d %s %q", asset.Code, asset.Header().Get("Content-Type"), asset.Body.String())
	}
	missingAsset := httptest.NewRecorder()
	missingAssetReq := httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil)
	missingAssetReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(missingAsset, missingAssetReq)
	if missingAsset.Code != http.StatusNotFound {
		t.Fatalf("missing asset should be a 404, got %d", missingAsset.Code)
	}

	overview := httptest.NewRecorder()
	overviewReq := httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil)
	overviewReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(overview, overviewReq)
	if overview.Code != http.StatusOK {
		t.Fatalf("overview: %d %s", overview.Code, overview.Body.String())
	}
	if !strings.Contains(overview.Body.String(), project.ID) {
		t.Fatalf("overview missing project: %s", overview.Body.String())
	}

	// fs.ValidPath fallback must not expose a path outside the embedded tree.
	outside := httptest.NewRecorder()
	outReq := httptest.NewRequest(http.MethodGet, "/../secret", nil)
	outReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(outside, outReq)
	if outside.Code != http.StatusOK || !strings.Contains(outside.Body.String(), "MCPC SPA") {
		t.Fatalf("unsafe deep link should resolve to SPA: %d", outside.Code)
	}
	var _ fs.FS = web
}

func TestAuditAPIFiltersAndPaginates(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	first, err := server.store.CreateProject("Audit API First")
	if err != nil {
		t.Fatal(err)
	}
	second, err := server.store.CreateProject("Audit API Second")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []store.AuditRecord{
		{ProjectID: first.ID, Tool: "list_mounts", Method: "tools/call", Category: "business", Outcome: "ok"},
		{ProjectID: first.ID, Method: "initialize", Category: "handshake", Outcome: "ok"},
		{ProjectID: second.ID, Tool: "read_file", Method: "tools/call", Category: "business", Outcome: "error", Code: "LUNA_OFFLINE"},
	} {
		if err := server.store.RecordMCPEvent(event); err != nil {
			t.Fatal(err)
		}
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK || len(login.Result().Cookies()) != 1 {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	cookie := login.Result().Cookies()[0]
	request := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	filtered := request("/api/v1/audit?project_id=" + url.QueryEscape(first.ID) + "&category=business&page=1&page_size=1")
	if filtered.Code != http.StatusOK {
		t.Fatalf("filtered audit API: %d %s", filtered.Code, filtered.Body.String())
	}
	var page store.AuditPage
	if err := json.Unmarshal(filtered.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Page != 1 || page.PageSize != 1 || page.HasNext || page.Items[0].ProjectName != first.Name {
		t.Fatalf("filtered audit page mismatch: %#v", page)
	}

	empty := request("/api/v1/audit?project_id=does-not-exist")
	if empty.Code != http.StatusOK || !strings.Contains(empty.Body.String(), `"items":[]`) {
		t.Fatalf("empty audit result must serialize items as []: %d %s", empty.Code, empty.Body.String())
	}
	invalid := request("/api/v1/audit?category=not-a-category")
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid category should be rejected: %d %s", invalid.Code, invalid.Body.String())
	}
	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/audit", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("audit API should require a session: %d %s", unauthorized.Code, unauthorized.Body.String())
	}
}

func TestResourceSummariesNormalizeAddressesAndZeroTimes(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Web:           web,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("Workspace")
	if err != nil {
		t.Fatal(err)
	}
	luna, err := server.store.CreateLuna("Offline Luna")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.AddMount(project.ID, luna.Luna.ID, "/tmp", true, false, false, false); err != nil {
		t.Fatal(err)
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login did not return a session cookie")
	}

	request := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookies[0])
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	lunasResponse := request("/api/v1/lunas")
	if lunasResponse.Code != http.StatusOK {
		t.Fatalf("list lunas: %d %s", lunasResponse.Code, lunasResponse.Body.String())
	}
	var lunas []map[string]any
	if err := json.Unmarshal(lunasResponse.Body.Bytes(), &lunas); err != nil {
		t.Fatal(err)
	}
	if len(lunas) != 1 {
		t.Fatalf("expected one luna, got %d", len(lunas))
	}
	if _, present := lunas[0]["last_seen"]; present {
		t.Fatalf("zero last_seen must be omitted, response: %s", lunasResponse.Body.String())
	}
	if got, want := lunas[0]["update_command"], "curl -fsSL http://127.0.0.1:18180/install.sh | sh"; got != want {
		t.Fatalf("unexpected Luna update command: got %v want %v", got, want)
	}

	projectsResponse := request("/api/v1/projects")
	if projectsResponse.Code != http.StatusOK {
		t.Fatalf("list projects: %d %s", projectsResponse.Code, projectsResponse.Body.String())
	}
	var projects []struct {
		ID         string `json:"id"`
		MountCount int    `json:"mount_count"`
		MCPURL     string `json:"mcp_url"`
	}
	if err := json.Unmarshal(projectsResponse.Body.Bytes(), &projects); err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].ID != project.ID {
		t.Fatalf("unexpected project summary: %s", projectsResponse.Body.String())
	}
	if projects[0].MountCount != 1 {
		t.Fatalf("expected mount_count=1, got %d", projects[0].MountCount)
	}
	expectedURL := "http://127.0.0.1:18180/mcp/" + project.ID
	if projects[0].MCPURL != expectedURL {
		t.Fatalf("expected canonical MCP URL %q, got %q", expectedURL, projects[0].MCPURL)
	}
}

func TestOAuthCSPAllowsOnlyValidatedCallbackOrigin(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Web:           web,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("OAuth workspace")
	if err != nil {
		t.Fatal(err)
	}
	redirect := "http://127.0.0.1:8765/callback"
	registration := httptest.NewRecorder()
	registrationReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"CSP test client","redirect_uris":["`+redirect+`"]}`))
	registrationReq.Header.Set("Content-Type", "application/json")
	server.Auth().RegisterClient(registration, registrationReq)
	if registration.Code != http.StatusCreated {
		t.Fatalf("register client: %d %s", registration.Code, registration.Body.String())
	}
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(registration.Body.Bytes(), &client); err != nil || client.ClientID == "" {
		t.Fatalf("missing registered client id: %s", registration.Body.String())
	}

	validQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {client.ClientID},
		"redirect_uri":          {redirect},
		"resource":              {server.Auth().ProjectResource(project.ID)},
		"scope":                 {"files.read"},
		"code_challenge":        {"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"},
		"code_challenge_method": {"S256"},
	}
	request := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	valid := request("/oauth/authorize?" + validQuery.Encode())
	if valid.Code != http.StatusOK {
		t.Fatalf("valid OAuth page: %d %s", valid.Code, valid.Body.String())
	}
	validPolicy := valid.Header().Get("Content-Security-Policy")
	if !strings.Contains(validPolicy, "form-action 'self' http://127.0.0.1:8765") {
		t.Fatalf("valid OAuth CSP must allow callback origin, got %q", validPolicy)
	}

	ordinary := request("/login")
	if ordinary.Code != http.StatusOK {
		t.Fatalf("ordinary page: %d %s", ordinary.Code, ordinary.Body.String())
	}
	ordinaryPolicy := ordinary.Header().Get("Content-Security-Policy")
	if ordinaryPolicy != "default-src 'self'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'; object-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:" {
		t.Fatalf("ordinary page CSP must remain same-origin, got %q", ordinaryPolicy)
	}

	invalidQuery := url.Values{}
	for key, values := range validQuery {
		invalidQuery[key] = append([]string(nil), values...)
	}
	invalidQuery.Set("redirect_uri", "https://evil.example/callback")
	invalid := request("/oauth/authorize?" + invalidQuery.Encode())
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid callback should be rejected: %d %s", invalid.Code, invalid.Body.String())
	}
	invalidPolicy := invalid.Header().Get("Content-Security-Policy")
	if strings.Contains(invalidPolicy, "evil.example") || strings.Contains(invalidPolicy, "8765") {
		t.Fatalf("invalid callback must not widen CSP, got %q", invalidPolicy)
	}
}

func TestChatGPTCORSForOAuthAndMCP(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	server, err := New(Config{
		PublicURL:     "https://terra.example",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Web:           web,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("CORS workspace")
	if err != nil {
		t.Fatal(err)
	}
	origin := "https://chatgpt.com"

	metadata := httptest.NewRecorder()
	metadataReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource/mcp/"+project.ID, nil)
	metadataReq.Header.Set("Origin", origin)
	server.Handler().ServeHTTP(metadata, metadataReq)
	if metadata.Code != http.StatusOK {
		t.Fatalf("metadata: %d %s", metadata.Code, metadata.Body.String())
	}
	if got := metadata.Header().Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("metadata CORS origin: got %q", got)
	}
	if !strings.Contains(metadata.Header().Get("Vary"), "Origin") {
		t.Fatalf("metadata must vary by origin: %q", metadata.Header().Get("Vary"))
	}

	preflight := httptest.NewRecorder()
	preflightReq := httptest.NewRequest(http.MethodOptions, "/oauth/register", nil)
	preflightReq.Header.Set("Origin", origin)
	preflightReq.Header.Set("Access-Control-Request-Method", http.MethodPost)
	preflightReq.Header.Set("Access-Control-Request-Headers", "content-type")
	server.Handler().ServeHTTP(preflight, preflightReq)
	if preflight.Code != http.StatusNoContent {
		t.Fatalf("OAuth preflight: %d %s", preflight.Code, preflight.Body.String())
	}
	if got := preflight.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "POST") {
		t.Fatalf("OAuth preflight methods: %q", got)
	}
	if got := preflight.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(strings.ToLower(got), "content-type") {
		t.Fatalf("OAuth preflight headers: %q", got)
	}

	mcp := httptest.NewRecorder()
	mcpReq := httptest.NewRequest(http.MethodGet, "/mcp/"+project.ID, nil)
	mcpReq.Header.Set("Origin", origin)
	server.Handler().ServeHTTP(mcp, mcpReq)
	if mcp.Code != http.StatusUnauthorized {
		t.Fatalf("MCP without token: %d %s", mcp.Code, mcp.Body.String())
	}
	if got := mcp.Header().Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("MCP CORS origin: got %q", got)
	}
	if got := mcp.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "WWW-Authenticate") {
		t.Fatalf("MCP exposed headers: %q", got)
	}

	invalidToken := httptest.NewRecorder()
	invalidTokenReq := httptest.NewRequest(http.MethodGet, "/mcp/"+project.ID, nil)
	invalidTokenReq.Header.Set("Origin", origin)
	invalidTokenReq.Header.Set("Authorization", "Bearer expired-token")
	server.Handler().ServeHTTP(invalidToken, invalidTokenReq)
	challenge := invalidToken.Header().Get("WWW-Authenticate")
	if invalidToken.Code != http.StatusUnauthorized || !strings.Contains(challenge, `error="invalid_token"`) || !strings.Contains(challenge, `error_description="The access token is invalid or expired"`) {
		t.Fatalf("invalid token challenge: %d %q", invalidToken.Code, challenge)
	}

	disallowed := httptest.NewRecorder()
	disallowedReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	disallowedReq.Header.Set("Origin", "https://evil.example")
	server.Handler().ServeHTTP(disallowed, disallowedReq)
	if disallowed.Code != http.StatusOK || disallowed.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disallowed origin must not receive CORS access: %d %q", disallowed.Code, disallowed.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestMCPBearerTokenManagementAndRoute(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("Bearer API project")
	if err != nil {
		t.Fatal(err)
	}
	otherProject, err := server.store.CreateProject("Other API project")
	if err != nil {
		t.Fatal(err)
	}

	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/mcp-token", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("token status without an admin session should be unauthorized: %d %s", unauthorized.Code, unauthorized.Body.String())
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK || len(login.Result().Cookies()) == 0 {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("missing session csrf: %s", login.Body.String())
	}
	cookie := login.Result().Cookies()[0]
	request := func(method, path, body string, csrf bool) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(cookie)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if csrf {
			req.Header.Set(auth.CSRFHeader, session.CSRF)
		}
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	inactive := request(http.MethodGet, "/api/v1/projects/"+project.ID+"/mcp-token", "", false)
	if inactive.Code != http.StatusOK || inactive.Header().Get("Cache-Control") != "no-store" || !strings.Contains(inactive.Body.String(), `"active":false`) {
		t.Fatalf("inactive bearer token status: %d cache=%q body=%s", inactive.Code, inactive.Header().Get("Cache-Control"), inactive.Body.String())
	}
	missingCSRF := request(http.MethodPost, "/api/v1/projects/"+project.ID+"/mcp-token", "", false)
	if missingCSRF.Code != http.StatusForbidden {
		t.Fatalf("bearer token issuance without CSRF should be forbidden: %d %s", missingCSRF.Code, missingCSRF.Body.String())
	}

	issued := request(http.MethodPost, "/api/v1/projects/"+project.ID+"/mcp-token", "", true)
	if issued.Code != http.StatusCreated || issued.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("issue bearer token: %d cache=%q body=%s", issued.Code, issued.Header().Get("Cache-Control"), issued.Body.String())
	}
	var first struct {
		Token     string    `json:"token"`
		MCPURL    string    `json:"mcp_url"`
		Scope     string    `json:"scope"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.Unmarshal(issued.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Token == "" || first.MCPURL != server.auth.ProjectResource(project.ID) || first.Scope != auth.ProjectMCPTokenScope() || first.CreatedAt.IsZero() {
		t.Fatalf("unexpected bearer token issue response: %#v", first)
	}
	if strings.Contains(issued.Body.String(), store.HashSecret(first.Token)) {
		t.Fatal("bearer token response must not expose the persisted hash")
	}

	active := request(http.MethodGet, "/api/v1/projects/"+project.ID+"/mcp-token", "", false)
	if active.Code != http.StatusOK || !strings.Contains(active.Body.String(), `"active":true`) || strings.Contains(active.Body.String(), first.Token) {
		t.Fatalf("active bearer token status must not reveal the token: %d %s", active.Code, active.Body.String())
	}

	initialize := func(projectID, token string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"test"}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp/"+projectID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}
	validMCP := initialize(project.ID, first.Token)
	if validMCP.Code != http.StatusOK || !strings.Contains(validMCP.Body.String(), `"serverInfo"`) {
		t.Fatalf("valid project bearer token should reach MCP initialize: %d %s", validMCP.Code, validMCP.Body.String())
	}
	listMounts := httptest.NewRecorder()
	listMountsBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_mounts","arguments":{}}}`
	listMountsReq := httptest.NewRequest(http.MethodPost, "/mcp/"+project.ID, strings.NewReader(listMountsBody))
	listMountsReq.Header.Set("Content-Type", "application/json")
	listMountsReq.Header.Set("Accept", "application/json, text/event-stream")
	listMountsReq.Header.Set("Authorization", "Bearer "+first.Token)
	server.Handler().ServeHTTP(listMounts, listMountsReq)
	if listMounts.Code != http.StatusOK || !strings.Contains(listMounts.Body.String(), `"project_id":"`+project.ID+`"`) || !strings.Contains(listMounts.Body.String(), `"mounts":[]`) {
		t.Fatalf("valid project bearer token should call list_mounts: %d %s", listMounts.Code, listMounts.Body.String())
	}
	wrongProject := initialize(otherProject.ID, first.Token)
	if wrongProject.Code != http.StatusUnauthorized {
		t.Fatalf("project bearer token must not cross project boundaries: %d %s", wrongProject.Code, wrongProject.Body.String())
	}

	rotated := request(http.MethodPost, "/api/v1/projects/"+project.ID+"/mcp-token", "", true)
	if rotated.Code != http.StatusCreated {
		t.Fatalf("rotate bearer token: %d %s", rotated.Code, rotated.Body.String())
	}
	var second struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rotated.Body.Bytes(), &second); err != nil || second.Token == "" || second.Token == first.Token {
		t.Fatalf("unexpected rotated bearer token response: %s", rotated.Body.String())
	}
	oldMCP := initialize(project.ID, first.Token)
	if oldMCP.Code != http.StatusUnauthorized {
		t.Fatalf("rotated bearer token should reject the old credential: %d %s", oldMCP.Code, oldMCP.Body.String())
	}
	newMCP := initialize(project.ID, second.Token)
	if newMCP.Code != http.StatusOK {
		t.Fatalf("rotated bearer token should authenticate: %d %s", newMCP.Code, newMCP.Body.String())
	}

	revoked := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/mcp-token", "", true)
	if revoked.Code != http.StatusOK || revoked.Header().Get("Cache-Control") != "no-store" || !strings.Contains(revoked.Body.String(), `"revoked":true`) {
		t.Fatalf("revoke bearer token: %d cache=%q body=%s", revoked.Code, revoked.Header().Get("Cache-Control"), revoked.Body.String())
	}
	if afterRevoke := initialize(project.ID, second.Token); afterRevoke.Code != http.StatusUnauthorized {
		t.Fatalf("revoked bearer token should be rejected: %d %s", afterRevoke.Code, afterRevoke.Body.String())
	}
	if idempotent := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/mcp-token", "", true); idempotent.Code != http.StatusOK {
		t.Fatalf("token revocation should be idempotent: %d %s", idempotent.Code, idempotent.Body.String())
	}
}

func TestReadyzVersionAndOAuthAudit(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Version:       "test-version",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	ready := httptest.NewRecorder()
	server.Handler().ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK || !strings.Contains(ready.Body.String(), `"version":"test-version"`) {
		t.Fatalf("readyz should expose runtime version: %d %s", ready.Code, ready.Body.String())
	}

	token := httptest.NewRecorder()
	tokenReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("grant_type=unsupported&client_id=diagnostic-client"))
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	server.Handler().ServeHTTP(token, tokenReq)
	if token.Code != http.StatusBadRequest || token.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("OAuth error response: %d %s cache=%q", token.Code, token.Body.String(), token.Header().Get("Cache-Control"))
	}
	if err := server.flushAudit(context.Background()); err != nil {
		t.Fatal(err)
	}

	page, err := server.store.ListAuditEvents(store.AuditQuery{Category: "oauth", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("expected one OAuth audit event: %#v", page)
	}
	event := page.Items[0]
	if event.Endpoint != "/oauth/token" || event.Method != http.MethodPost || event.GrantType != "unsupported" || event.Code != "unsupported_grant_type" || event.HTTPStatus != http.StatusBadRequest || event.Outcome != "error" || event.RequestID == "" || event.ClientIDHash != store.HashSecret("diagnostic-client") || event.InputBytes == 0 || event.OutputBytes == 0 || event.DiagnosticCode != "unsupported_grant_type" {
		t.Fatalf("OAuth audit metadata mismatch: %#v", event)
	}
}

func TestOAuthAuditQueueDoesNotDelayResponseOnSQLiteLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mcpc.db")
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      dbPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	project, err := server.store.CreateProject("audit lock")
	if err != nil {
		t.Fatal(err)
	}
	locker, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	lockTx, err := locker.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockTx.Exec(`UPDATE projects SET name=name WHERE id=?`, project.ID); err != nil {
		lockTx.Rollback()
		t.Fatal(err)
	}

	started := time.Now()
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader("grant_type=unsupported&client_id=locked-client"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest || time.Since(started) > 500*time.Millisecond {
		lockTx.Rollback()
		t.Fatalf("OAuth response waited for audit SQLite lock: %d %s duration=%s", recorder.Code, recorder.Body.String(), time.Since(started))
	}
	if err := lockTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := server.flushAudit(context.Background()); err != nil {
		t.Fatal(err)
	}
	page, err := server.store.ListAuditEvents(store.AuditQuery{Category: "oauth", Page: 1, PageSize: 10})
	if err != nil || page.Total != 1 {
		t.Fatalf("OAuth audit event should persist after lock release: total=%d err=%v", page.Total, err)
	}
}

func TestLunaManagementAPI(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Web:           web,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	luna, err := server.store.CreateLuna("Desk")
	if err != nil {
		t.Fatal(err)
	}
	other, err := server.store.CreateLuna("Other")
	if err != nil {
		t.Fatal(err)
	}
	project, err := server.store.CreateProject("Workspace")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.AddMount(project.ID, luna.Luna.ID, "/tmp/work", true, false, false, false); err != nil {
		t.Fatal(err)
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("missing session csrf: %s", login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login did not return a session cookie")
	}

	request := func(method, path, body string, csrf bool) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.AddCookie(cookies[0])
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if csrf {
			req.Header.Set("X-CSRF-Token", session.CSRF)
		}
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	missingCSRF := request(http.MethodPatch, "/api/v1/lunas/"+luna.Luna.ID, `{"name":"Renamed"}`, false)
	if missingCSRF.Code != http.StatusForbidden {
		t.Fatalf("rename without csrf should be forbidden: %d %s", missingCSRF.Code, missingCSRF.Body.String())
	}
	rename := request(http.MethodPatch, "/api/v1/lunas/"+luna.Luna.ID, `{"name":"Renamed"}`, true)
	if rename.Code != http.StatusOK || !strings.Contains(rename.Body.String(), `"updated":true`) {
		t.Fatalf("rename Luna: %d %s", rename.Code, rename.Body.String())
	}
	if renamed, err := server.store.GetLuna(luna.Luna.ID); err != nil || renamed.Name != "Renamed" {
		t.Fatalf("renamed Luna not persisted: %v, %+v", err, renamed)
	}

	duplicate := request(http.MethodPatch, "/api/v1/lunas/"+other.Luna.ID, `{"name":"renamed"}`, true)
	if duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate Luna name should conflict: %d %s", duplicate.Code, duplicate.Body.String())
	}
	empty := request(http.MethodPatch, "/api/v1/lunas/"+other.Luna.ID, `{"name":"  "}`, true)
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("empty Luna name should be rejected: %d %s", empty.Code, empty.Body.String())
	}

	blocked := request(http.MethodDelete, "/api/v1/lunas/"+luna.Luna.ID, "", true)
	if blocked.Code != http.StatusConflict || !strings.Contains(blocked.Body.String(), "project mounts") {
		t.Fatalf("mounted Luna deletion should conflict: %d %s", blocked.Code, blocked.Body.String())
	}
	if _, err := server.store.GetLuna(luna.Luna.ID); err != nil {
		t.Fatalf("mounted Luna should remain after rejected deletion: %v", err)
	}

	deletable, err := server.store.CreateLuna("Disposable")
	if err != nil {
		t.Fatal(err)
	}
	deleted := request(http.MethodDelete, "/api/v1/lunas/"+deletable.Luna.ID, "", true)
	if deleted.Code != http.StatusOK || !strings.Contains(deleted.Body.String(), `"deleted":true`) {
		t.Fatalf("delete Luna: %d %s", deleted.Code, deleted.Body.String())
	}
	if _, err := server.store.GetLuna(deletable.Luna.ID); err == nil {
		t.Fatal("deleted Luna should not remain")
	}

	missing := request(http.MethodDelete, "/api/v1/lunas/missing", "", true)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing Luna deletion should be 404: %d %s", missing.Code, missing.Body.String())
	}
}

func TestMountMetadataManagementAPI(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Web:           web,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("Mount metadata API")
	if err != nil {
		t.Fatal(err)
	}
	luna, err := server.store.CreateLuna("API Desk")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := server.store.AddMountWithMetadata(project.ID, luna.Luna.ID, "/data/runtime", "runtime", "运行时测试目录", true, false, true, false)
	if err != nil {
		t.Fatal(err)
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login did not return a session cookie")
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("missing session csrf: %s", login.Body.String())
	}

	list := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/mounts", nil)
	listReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(list, listReq)
	if list.Code != http.StatusOK {
		t.Fatalf("list mounts: %d %s", list.Code, list.Body.String())
	}
	var mounts []struct {
		ID          string `json:"id"`
		LunaID      string `json:"luna_id"`
		LunaName    string `json:"luna_name"`
		Alias       string `json:"alias"`
		Description string `json:"description"`
		Path        string `json:"path"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &mounts); err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 1 || mounts[0].ID != mount.ID || mounts[0].LunaID != luna.Luna.ID || mounts[0].LunaName != "API Desk" || mounts[0].Alias != "runtime" || mounts[0].Description != "运行时测试目录" || mounts[0].Path != "/data/runtime" {
		t.Fatalf("management API lost mount identity or metadata: %#v", mounts)
	}

	patch := httptest.NewRecorder()
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/v1/projects/"+project.ID+"/mounts/"+mount.ID, strings.NewReader(`{"alias":"runtime-updated","description":"更新后的测试目录","read":true,"write":true,"execute":true,"http_fetch":false}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchReq.Header.Set("X-CSRF-Token", session.CSRF)
	patchReq.AddCookie(cookies[0])
	server.Handler().ServeHTTP(patch, patchReq)
	if patch.Code != http.StatusOK {
		t.Fatalf("update mount: %d %s", patch.Code, patch.Body.String())
	}
	updated, err := server.store.GetMount(mount.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Alias != "runtime-updated" || updated.Description != "更新后的测试目录" || updated.LunaID != luna.Luna.ID || updated.LunaName != "API Desk" || updated.Path != "/data/runtime" || !updated.CanWrite {
		t.Fatalf("updated mount lost identity or metadata: %#v", updated)
	}
}

func TestMCPListMountsIncludesMetadataAndDeviceIdentity(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("MCP mount metadata")
	if err != nil {
		t.Fatal(err)
	}
	firstLuna, err := server.store.CreateLuna("Runtime Desk")
	if err != nil {
		t.Fatal(err)
	}
	secondLuna, err := server.store.CreateLuna("Source Desk")
	if err != nil {
		t.Fatal(err)
	}
	first, err := server.store.AddMountWithMetadata(project.ID, firstLuna.Luna.ID, "/data/runtime", "workspace", "运行时构建和测试目录", true, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := server.store.AddMountWithMetadata(project.ID, secondLuna.Luna.ID, "/data/proj-src", "workspace", "源代码目录", true, true, false, false)
	if err != nil {
		t.Fatal(err)
	}

	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "test-mcpc", Version: "test"}, nil)
	claims := &auth.Claims{ClientID: "test-client", Resource: server.auth.ProjectResource(project.ID), Scopes: map[string]bool{"files.read": true}}
	addProjectTools(server, mcpServer, project.ID, claims)
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := mcpServer.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var listTool *mcp.Tool
	for _, tool := range tools.Tools {
		if tool.Name == "list_mounts" {
			listTool = tool
			break
		}
	}
	if listTool == nil || !strings.Contains(listTool.Description, "luna_name") || !strings.Contains(listTool.Description, "mount_id") {
		t.Fatalf("list_mounts tool does not explain device-aware selection: %#v", listTool)
	}
	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_mounts", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("list_mounts returned tool error: %#v", result)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Mounts []struct {
			MountID     string `json:"mount_id"`
			DisplayName string `json:"display_name"`
			Description string `json:"description"`
			LunaID      string `json:"luna_id"`
			LunaName    string `json:"luna_name"`
			Path        string `json:"path"`
		} `json:"mounts"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatalf("decode list_mounts structured output %s: %v", data, err)
	}
	if len(payload.Mounts) != 2 {
		t.Fatalf("expected two MCP mounts, got %s", data)
	}
	byPath := map[string]struct {
		mountID, displayName, description, lunaID, lunaName string
	}{}
	for _, mount := range payload.Mounts {
		byPath[mount.Path] = struct {
			mountID, displayName, description, lunaID, lunaName string
		}{mount.MountID, mount.DisplayName, mount.Description, mount.LunaID, mount.LunaName}
	}
	runtimeInfo, ok := byPath["/data/runtime"]
	if !ok || runtimeInfo.mountID != first.ID || runtimeInfo.displayName != "workspace" || runtimeInfo.description != "运行时构建和测试目录" || runtimeInfo.lunaID != firstLuna.Luna.ID || runtimeInfo.lunaName != "Runtime Desk" {
		t.Fatalf("runtime MCP mount lost metadata or device identity: %#v", runtimeInfo)
	}
	sourceInfo, ok := byPath["/data/proj-src"]
	if !ok || sourceInfo.mountID != second.ID || sourceInfo.displayName != "workspace" || sourceInfo.description != "源代码目录" || sourceInfo.lunaID != secondLuna.Luna.ID || sourceInfo.lunaName != "Source Desk" {
		t.Fatalf("source MCP mount lost metadata or device identity: %#v", sourceInfo)
	}
}

func TestMCPAuditMiddlewareRecordsProtocolCategories(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("MCP audit project")
	if err != nil {
		t.Fatal(err)
	}
	claims := &auth.Claims{ClientID: "audit-test", Resource: server.auth.ProjectResource(project.ID), Scopes: map[string]bool{"files.read": true}}
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "audit-test-server", Version: "test"}, nil)
	addProjectTools(server, mcpServer, project.ID, claims)
	mcp.AddTool(mcpServer, &mcp.Tool{Name: "audit_tool_error"}, func(context.Context, *mcp.CallToolRequest, any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "tool failed"}}}, nil, nil
	})
	mcpServer.AddResource(&mcp.Resource{Name: "audit-static", URI: "test://audit-static"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "static"}}}, nil
	})
	mcpServer.AddResourceTemplate(&mcp.ResourceTemplate{Name: "mounted-file", URITemplate: "mcpc://mount/{mount_id}/{relative_path}"}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "mounted"}}}, nil
	})
	mcpServer.AddReceivingMiddleware(server.auditMCPMiddleware(project.ID))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := mcpServer.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "audit-test-client", Version: "test"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	if _, err := clientSession.ListTools(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := clientSession.ListResources(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := clientSession.ListResourceTemplates(ctx, nil); err != nil {
		t.Fatal(err)
	}
	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_mounts", Arguments: map[string]any{}})
	if err != nil || result == nil || result.IsError {
		t.Fatalf("successful tool call was not successful: result=%#v err=%v", result, err)
	}
	errorResult, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "audit_tool_error", Arguments: map[string]any{"secret": "not persisted"}})
	if err != nil || errorResult == nil || !errorResult.IsError {
		t.Fatalf("tool error was not returned as a tool error: result=%#v err=%v", errorResult, err)
	}
	_, _ = clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "missing_tool", Arguments: map[string]any{}})
	if _, err := clientSession.ReadResource(ctx, &mcp.ReadResourceParams{URI: "mcpc://mount/test-mount/file.txt"}); err != nil {
		t.Fatal(err)
	}

	if err := server.flushAudit(ctx); err != nil {
		t.Fatal(err)
	}

	page, err := server.store.ListAuditEvents(store.AuditQuery{ProjectID: project.ID, Page: 1, PageSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 9 || len(page.Items) != 9 {
		t.Fatalf("expected one audit event per MCP request, got %d: %#v", page.Total, page.Items)
	}
	counts := map[string]int{}
	for _, event := range page.Items {
		counts[event.Method]++
	}
	wantCounts := map[string]int{
		"initialize":                1,
		"notifications/initialized": 1,
		"tools/list":                1,
		"resources/list":            1,
		"resources/templates/list":  1,
		"tools/call":                3,
		"resources/read":            1,
	}
	for method, want := range wantCounts {
		if counts[method] != want {
			t.Fatalf("unexpected audit count for %s: got %d want %d; all=%#v", method, counts[method], want, counts)
		}
	}
	var sawToolError, sawProtocolError, sawResource bool
	for _, event := range page.Items {
		if event.Method == "tools/call" && event.Tool == "audit_tool_error" {
			if event.Outcome != "error" || event.Code != "TOOL_ERROR" {
				t.Fatalf("tool error audit metadata is wrong: %#v", event)
			}
			sawToolError = true
		}
		if event.Method == "tools/call" && event.Tool == "missing_tool" {
			if event.Outcome != "error" {
				t.Fatalf("protocol error audit metadata is wrong: %#v", event)
			}
			sawProtocolError = true
		}
		if event.Method == "resources/read" {
			if event.Category != "business" || event.Tool != "mounted-file" || event.MountID != "test-mount" || event.InputSHA256 == "" || event.OutputSHA256 == "" {
				t.Fatalf("resource audit metadata is wrong: %#v", event)
			}
			sawResource = true
		}
	}
	if !sawToolError || !sawProtocolError || !sawResource {
		t.Fatalf("missing expected error/resource audit events: tool=%t protocol=%t resource=%t", sawToolError, sawProtocolError, sawResource)
	}
}

func TestMountIDRoutesCommandToItsLuna(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	enrollTestLuna := func(name string) (*store.Luna, ed25519.PrivateKey) {
		enrollment, err := server.store.CreateLuna(name)
		if err != nil {
			t.Fatal(err)
		}
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		luna, err := server.store.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "test", "linux", "amd64")
		if err != nil {
			t.Fatal(err)
		}
		return luna, private
	}
	firstLuna, firstPrivate := enrollTestLuna("First command Luna")
	secondLuna, secondPrivate := enrollTestLuna("Second command Luna")
	project, err := server.store.CreateProject("Command routing")
	if err != nil {
		t.Fatal(err)
	}
	firstMount, err := server.store.AddMountWithMetadata(project.ID, firstLuna.ID, "/data/runtime", "runtime", "runtime", true, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	secondMount, err := server.store.AddMountWithMetadata(project.ID, secondLuna.ID, "/data/proj-src", "source", "source", true, false, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if secondMount.ID == firstMount.ID || secondMount.LunaID == firstMount.LunaID {
		t.Fatalf("test mounts should target different Lunas: %#v %#v", firstMount, secondMount)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	firstConn := connectTestAgent(t, server, httpServer.URL, firstLuna.ID, firstPrivate)
	defer firstConn.Close(websocket.StatusNormalClosure, "test complete")
	secondConn := connectTestAgent(t, server, httpServer.URL, secondLuna.ID, secondPrivate)
	defer secondConn.Close(websocket.StatusNormalClosure, "test complete")

	claims := &auth.Claims{ClientID: "routing-test", Scopes: map[string]bool{"commands.execute": true}}
	type callResult struct {
		value any
		err   error
	}
	callDone := make(chan callResult, 1)
	go func() {
		value, err := server.call(context.Background(), claims, project.ID, firstMount.ID, "run_command", "commands.execute", protocol.RunCommandRequest{Command: "pwd", CWD: "tests"})
		callDone <- callResult{value: value, err: err}
	}()

	requestEnvelope, err := readTestEnvelope(firstConn, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if requestEnvelope.Type != protocol.TypeRequest || requestEnvelope.Operation != "run_command" {
		t.Fatalf("unexpected first Luna envelope: %#v", requestEnvelope)
	}
	var request protocol.Request
	if err := json.Unmarshal(requestEnvelope.Payload, &request); err != nil {
		t.Fatal(err)
	}
	if request.MountID != firstMount.ID || request.MountPath != firstMount.Path {
		t.Fatalf("mount identity was not preserved in dispatch: %#v", request)
	}
	if secondEnvelope, secondErr := readTestEnvelope(secondConn, 150*time.Millisecond); secondErr == nil {
		t.Fatalf("second Luna received a command for first mount: %#v", secondEnvelope)
	}
	responsePayload, err := json.Marshal(protocol.Response{OK: true, Payload: json.RawMessage(`{"exit_code":0}`)})
	if err != nil {
		t.Fatal(err)
	}
	responseEnvelope, err := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: requestEnvelope.RequestID, Operation: requestEnvelope.Operation, Payload: responsePayload})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstConn.Write(context.Background(), websocket.MessageText, responseEnvelope); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-callDone:
		if result.err != nil {
			t.Fatal(result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("command routing call did not complete")
	}
}

func TestAgentHelloRefreshesPersistedRuntimeMetadata(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	enrollment, err := server.store.CreateLuna("Versioned Luna")
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "0.2.6", "darwin", "amd64"); err != nil {
		t.Fatal(err)
	}

	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	conn := connectTestAgentWithHello(t, server, httpServer.URL, enrollment.Luna.ID, private, protocol.Hello{
		LunaID:  enrollment.Luna.ID,
		Name:    "Versioned Luna",
		Version: "0.3.0",
		OS:      "linux",
		Arch:    "arm64",
	})
	defer conn.Close(websocket.StatusNormalClosure, "test complete")

	persisted, err := server.store.GetLuna(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Version != "0.3.0" || persisted.OS != "linux" || persisted.Arch != "arm64" {
		t.Fatalf("runtime metadata was not refreshed from hello: %#v", persisted)
	}
	if persisted.LastSeen.IsZero() {
		t.Fatal("hello should refresh last_seen")
	}

	response := httptest.NewRecorder()
	server.listLunas(response, httptest.NewRequest(http.MethodGet, "/api/v1/lunas", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("list lunas: %d %s", response.Code, response.Body.String())
	}
	var lunas []struct {
		ID      string `json:"id"`
		Version string `json:"version"`
		OS      string `json:"os"`
		Arch    string `json:"arch"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &lunas); err != nil {
		t.Fatal(err)
	}
	if len(lunas) != 1 || lunas[0].ID != enrollment.Luna.ID || lunas[0].Version != "0.3.0" || lunas[0].OS != "linux" || lunas[0].Arch != "arm64" {
		t.Fatalf("Luna API did not expose refreshed runtime metadata: %s", response.Body.String())
	}
}

func TestInstallScriptRestartsExistingLinuxService(t *testing.T) {
	data, err := embeddedInstallScript.ReadFile("assets/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	for _, required := range []string{
		`downloaded_version=$("$tmp" version`,
		`systemctl --user enable mcpc-luna.service`,
		`systemctl --user restart mcpc-luna.service`,
		`systemctl --user is-active --quiet mcpc-luna.service`,
		`The systemd user manager is not available.`,
	} {
		if !strings.Contains(script, required) {
			t.Fatalf("installer is missing %q", required)
		}
	}
	if strings.Contains(script, `systemctl --user enable --now mcpc-luna.service`) {
		t.Fatal("installer must restart an already-running Luna instead of relying on enable --now")
	}
}

func connectTestAgent(t *testing.T, server *Server, baseURL, lunaID string, private ed25519.PrivateKey) *websocket.Conn {
	t.Helper()
	return connectTestAgentWithHello(t, server, baseURL, lunaID, private, protocol.Hello{LunaID: lunaID, Name: lunaID, Version: "test", OS: "linux", Arch: "amd64"})
}

func connectTestAgentWithHello(t *testing.T, server *Server, baseURL, lunaID string, private ed25519.PrivateKey, helloInfo protocol.Hello) *websocket.Conn {
	t.Helper()
	nonce, _, err := server.broker.IssueChallenge(lunaID)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + "/agent/v1/connect")
	if err != nil {
		t.Fatal(err)
	}
	u.Scheme = "ws"
	query := u.Query()
	query.Set("luna_id", lunaID)
	query.Set("nonce", nonce)
	query.Set("timestamp", timestamp)
	query.Set("signature", server.broker.SignMessage(private, nonce, timestamp, lunaID))
	u.RawQuery = query.Encode()
	conn, _, err := websocket.Dial(context.Background(), u.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if helloInfo.LunaID == "" {
		helloInfo.LunaID = lunaID
	}
	helloPayload, err := json.Marshal(helloInfo)
	if err != nil {
		conn.Close(websocket.StatusPolicyViolation, "invalid test hello")
		t.Fatal(err)
	}
	hello, err := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHello, Payload: helloPayload})
	if err != nil {
		conn.Close(websocket.StatusPolicyViolation, "invalid test envelope")
		t.Fatal(err)
	}
	if err := conn.Write(context.Background(), websocket.MessageText, hello); err != nil {
		conn.Close(websocket.StatusPolicyViolation, "hello failed")
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for !server.broker.Online(lunaID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !server.broker.Online(lunaID) {
		conn.Close(websocket.StatusPolicyViolation, "agent did not come online")
		t.Fatal("test Luna did not come online")
	}
	return conn
}

func readTestEnvelope(conn *websocket.Conn, timeout time.Duration) (protocol.Envelope, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		return protocol.Envelope{}, err
	}
	var envelope protocol.Envelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return protocol.Envelope{}, err
	}
	return envelope, nil
}

func TestRotateLunaCredentialsDisconnectsActiveAgentAndHeartbeatAck(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
		Web:           web,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	enrollment, err := server.store.CreateLuna("Credential Desk")
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.store.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "1.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	conn := connectTestAgent(t, server, httpServer.URL, enrollment.Luna.ID, private)
	defer conn.CloseNow()

	heartbeat, err := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHeartbeat})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(context.Background(), websocket.MessageText, heartbeat); err != nil {
		t.Fatal(err)
	}
	ack, err := readTestEnvelope(conn, time.Second)
	if err != nil {
		t.Fatalf("read heartbeat ack: %v", err)
	}
	if ack.Type != protocol.TypeHeartbeatAck {
		t.Fatalf("expected heartbeat ack, got %#v", ack)
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("missing session csrf: %s", login.Body.String())
	}
	cookies := login.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login did not return a session cookie")
	}

	rotated := httptest.NewRecorder()
	rotateReq := httptest.NewRequest(http.MethodPost, "/api/v1/lunas/"+enrollment.Luna.ID+"/rotate-token", nil)
	rotateReq.AddCookie(cookies[0])
	rotateReq.Header.Set("X-CSRF-Token", session.CSRF)
	server.Handler().ServeHTTP(rotated, rotateReq)
	if rotated.Code != http.StatusOK {
		t.Fatalf("rotate credentials: %d %s", rotated.Code, rotated.Body.String())
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rotated.Body.Bytes(), &result); err != nil || result.Token == "" {
		t.Fatalf("rotation did not return enrollment token: %s", rotated.Body.String())
	}
	deadline := time.Now().Add(time.Second)
	for server.broker.Online(enrollment.Luna.ID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if server.broker.Online(enrollment.Luna.ID) {
		t.Fatal("credential rotation should disconnect the active Luna immediately")
	}
	if _, _, err := server.broker.IssueChallenge(enrollment.Luna.ID); err == nil {
		t.Fatal("old device credential should no longer be challengeable")
	}

	newPublic, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	reenrolled, err := server.store.EnrollLuna(result.Token, base64.RawURLEncoding.EncodeToString(newPublic), "1.0.1", "linux", "amd64")
	if err != nil {
		t.Fatalf("new enrollment token should restore device identity: %v", err)
	}
	if reenrolled.ID != enrollment.Luna.ID {
		t.Fatalf("credential rotation changed Luna ID: got %s want %s", reenrolled.ID, enrollment.Luna.ID)
	}
}

func TestLunaReconnectsAfterTerraRestart(t *testing.T) {
	web := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>MCPC SPA</div>")}}
	dataPath := filepath.Join(t.TempDir(), "mcpc.db")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	publicURL := "http://" + addr

	newTerra := func() *Server {
		server, err := New(Config{
			PublicURL:     publicURL,
			AdminPassword: "secret",
			DataPath:      dataPath,
			Web:           web,
		})
		if err != nil {
			t.Fatal(err)
		}
		return server
	}

	first := newTerra()
	httpFirst := &http.Server{Handler: first.Handler()}
	go func() { _ = httpFirst.Serve(listener) }()

	enrollment, err := first.store.CreateLuna("Reconnect Desk")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "luna-config.json")
	client, err := lunaclient.Enroll(context.Background(), publicURL, enrollment.Token, configPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()

	waitOnline := func(server *Server, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if server.broker.Online(enrollment.Luna.ID) {
				return true
			}
			select {
			case err := <-runDone:
				t.Fatalf("Luna client stopped unexpectedly: %v", err)
			default:
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	if !waitOnline(first, 3*time.Second) {
		t.Fatal("Luna did not connect to initial Terra")
	}

	if err := httpFirst.Close(); err != nil {
		t.Fatal(err)
	}
	first.Close()
	listener, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("reopen Terra listener: %v", err)
	}
	second := newTerra()
	defer second.Close()
	httpSecond := &http.Server{Handler: second.Handler()}
	defer httpSecond.Close()
	go func() { _ = httpSecond.Serve(listener) }()

	started := time.Now()
	if !waitOnline(second, 5*time.Second) {
		t.Fatal("Luna did not reconnect after Terra restart")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("Luna reconnected too slowly after stable connection: %v", elapsed)
	}
}

func TestProjectTunnelPaginationAndDeletionAPI(t *testing.T) {
	server, err := New(Config{
		PublicURL:     "http://127.0.0.1:18180",
		AdminPassword: "secret",
		DataPath:      filepath.Join(t.TempDir(), "mcpc.db"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	project, err := server.store.CreateProject("Tunnel API project")
	if err != nil {
		t.Fatal(err)
	}
	otherProject, err := server.store.CreateProject("Other tunnel project")
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := server.store.CreateLuna("Tunnel API Luna")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := server.store.AddMountWithMetadata(project.ID, enrollment.Luna.ID, "/tmp/tunnel-api", "tunnel", "", true, false, false, false, true)
	if err != nil {
		t.Fatal(err)
	}

	tunnels := make([]*store.Tunnel, 0, 6)
	for i := 0; i < 6; i++ {
		expiresAt := time.Now().UTC().Add(time.Hour)
		if i == 0 {
			expiresAt = time.Now().UTC().Add(-time.Minute)
		}
		tunnel, err := server.store.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "process", 5000+i, expiresAt)
		if err != nil {
			t.Fatal(err)
		}
		createdAt := time.Date(2026, time.January, 2, 0, i, 0, 0, time.UTC)
		if _, err := server.store.DB().Exec(`UPDATE tunnels SET created_at=? WHERE id=?`, createdAt.Format(time.RFC3339Nano), tunnel.ID); err != nil {
			t.Fatal(err)
		}
		tunnels = append(tunnels, tunnel)
	}
	if err := server.store.CloseTunnel(tunnels[1].ID); err != nil {
		t.Fatal(err)
	}

	login := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, loginReq)
	if login.Code != http.StatusOK || len(login.Result().Cookies()) == 0 {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("missing session csrf: %s", login.Body.String())
	}
	cookie := login.Result().Cookies()[0]
	request := func(method, path string, csrf bool) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.AddCookie(cookie)
		if csrf {
			req.Header.Set(auth.CSRFHeader, session.CSRF)
		}
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}

	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+project.ID+"/tunnels?page=1", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("tunnel list without session should be unauthorized: %d %s", unauthorized.Code, unauthorized.Body.String())
	}
	invalidPage := request(http.MethodGet, "/api/v1/projects/"+project.ID+"/tunnels?page=0", false)
	if invalidPage.Code != http.StatusBadRequest {
		t.Fatalf("invalid tunnel page should be rejected: %d %s", invalidPage.Code, invalidPage.Body.String())
	}

	pageOne := request(http.MethodGet, "/api/v1/projects/"+project.ID+"/tunnels?page=1", false)
	if pageOne.Code != http.StatusOK {
		t.Fatalf("first tunnel page: %d %s", pageOne.Code, pageOne.Body.String())
	}
	var firstPage struct {
		Items    []json.RawMessage `json:"items"`
		Page     int               `json:"page"`
		PageSize int               `json:"page_size"`
		Total    int               `json:"total"`
		HasNext  bool              `json:"has_next"`
	}
	if err := json.Unmarshal(pageOne.Body.Bytes(), &firstPage); err != nil {
		t.Fatal(err)
	}
	if firstPage.Page != 1 || firstPage.PageSize != store.TunnelPageSize || firstPage.Total != 6 || len(firstPage.Items) != 5 || !firstPage.HasNext {
		t.Fatalf("unexpected first tunnel page: %#v", firstPage)
	}

	pageTwo := request(http.MethodGet, "/api/v1/projects/"+project.ID+"/tunnels?page=2", false)
	if pageTwo.Code != http.StatusOK {
		t.Fatalf("second tunnel page: %d %s", pageTwo.Code, pageTwo.Body.String())
	}
	var secondPage struct {
		Items   []json.RawMessage `json:"items"`
		Total   int               `json:"total"`
		HasNext bool              `json:"has_next"`
	}
	if err := json.Unmarshal(pageTwo.Body.Bytes(), &secondPage); err != nil {
		t.Fatal(err)
	}
	if secondPage.Total != 6 || len(secondPage.Items) != 1 || secondPage.HasNext {
		t.Fatalf("unexpected second tunnel page: %#v", secondPage)
	}

	pageThree := request(http.MethodGet, "/api/v1/projects/"+project.ID+"/tunnels?page=3", false)
	if pageThree.Code != http.StatusOK {
		t.Fatalf("out-of-range tunnel page: %d %s", pageThree.Code, pageThree.Body.String())
	}
	var emptyPage struct {
		Items   []json.RawMessage `json:"items"`
		HasNext bool              `json:"has_next"`
	}
	if err := json.Unmarshal(pageThree.Body.Bytes(), &emptyPage); err != nil {
		t.Fatal(err)
	}
	if emptyPage.Items == nil || len(emptyPage.Items) != 0 || emptyPage.HasNext {
		t.Fatalf("out-of-range tunnel page should return an empty array: %#v", emptyPage)
	}

	missingCSRF := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/tunnels/"+tunnels[2].ID+"/delete", false)
	if missingCSRF.Code != http.StatusForbidden {
		t.Fatalf("tunnel deletion without csrf should be forbidden: %d %s", missingCSRF.Code, missingCSRF.Body.String())
	}
	activeBlocked := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/tunnels/"+tunnels[2].ID+"/delete", true)
	if activeBlocked.Code != http.StatusConflict {
		t.Fatalf("active tunnel deletion should conflict: %d %s", activeBlocked.Code, activeBlocked.Body.String())
	}

	closed := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/tunnels/"+tunnels[2].ID, true)
	if closed.Code != http.StatusOK || !strings.Contains(closed.Body.String(), `"closed":true`) {
		t.Fatalf("closing active tunnel: %d %s", closed.Code, closed.Body.String())
	}
	deletedClosed := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/tunnels/"+tunnels[2].ID+"/delete", true)
	if deletedClosed.Code != http.StatusOK || !strings.Contains(deletedClosed.Body.String(), `"deleted":true`) {
		t.Fatalf("deleting closed tunnel: %d %s", deletedClosed.Code, deletedClosed.Body.String())
	}

	deletedExpired := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/tunnels/"+tunnels[0].ID+"/delete", true)
	if deletedExpired.Code != http.StatusOK || !strings.Contains(deletedExpired.Body.String(), `"deleted":true`) {
		t.Fatalf("deleting expired tunnel: %d %s", deletedExpired.Code, deletedExpired.Body.String())
	}

	postTunnel, err := server.store.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "post", 6000, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := server.store.CloseTunnel(postTunnel.ID); err != nil {
		t.Fatal(err)
	}
	deletedWithPost := request(http.MethodPost, "/api/v1/projects/"+project.ID+"/tunnels/"+postTunnel.ID+"/delete", true)
	if deletedWithPost.Code != http.StatusOK || !strings.Contains(deletedWithPost.Body.String(), `"deleted":true`) {
		t.Fatalf("deleting closed tunnel through POST compatibility route: %d %s", deletedWithPost.Code, deletedWithPost.Body.String())
	}

	wrongProject := request(http.MethodDelete, "/api/v1/projects/"+otherProject.ID+"/tunnels/"+tunnels[1].ID+"/delete", true)
	if wrongProject.Code != http.StatusNotFound {
		t.Fatalf("cross-project tunnel deletion should be not found: %d %s", wrongProject.Code, wrongProject.Body.String())
	}
	missing := request(http.MethodDelete, "/api/v1/projects/"+project.ID+"/tunnels/"+tunnels[2].ID+"/delete", true)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("deleted tunnel should not be deletable again: %d %s", missing.Code, missing.Body.String())
	}
}
