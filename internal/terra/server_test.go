package terra

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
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
