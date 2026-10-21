package terra

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/store"
)

func settingsSession(t *testing.T, server *Server) (*http.Cookie, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(recorder, req)
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &session) != nil || session.CSRF == "" || len(recorder.Result().Cookies()) != 1 {
		t.Fatalf("session: %d %s", recorder.Code, recorder.Body.String())
	}
	return recorder.Result().Cookies()[0], session.CSRF
}

func TestOAuthSettingsAPIAndSharedPolicy(t *testing.T) {
	cfg := Config{
		PublicURL: "https://terra.example", AdminPassword: "secret",
		DataPath: filepath.Join(t.TempDir(), "mcpc.db"),
		Web:      fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("<div id=app>Settings SPA</div>")}},
	}
	server, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	cookie, csrf := settingsSession(t, server)
	request := func(method, path, body, origin string, session, withCSRF bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if session {
			req.AddCookie(cookie)
		}
		if withCSRF {
			req.Header.Set(auth.CSRFHeader, csrf)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			req.Header.Set("Access-Control-Request-Headers", "Content-Type, Authorization")
		}
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, req)
		return recorder
	}
	settingsPath := "/api/v1/settings/oauth"
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		response := request(method, settingsPath, `{"allowed_hosts":[]}`, "", false, true)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s: %d %s", method, response.Code, response.Body.String())
		}
	}
	if response := request(http.MethodPut, settingsPath, `{"allowed_hosts":[]}`, "", true, false); response.Code != http.StatusForbidden {
		t.Fatalf("write without CSRF: %d %s", response.Code, response.Body.String())
	}
	if response := request(http.MethodGet, "/settings", "", "", false, false); response.Code != http.StatusFound {
		t.Fatalf("settings page without session: %d", response.Code)
	}
	if response := request(http.MethodGet, "/settings", "", "", true, false); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Settings SPA") {
		t.Fatalf("settings deep link: %d %s", response.Code, response.Body.String())
	}
	initial := request(http.MethodGet, settingsPath, "", "", true, false)
	var defaults store.OAuthSettings
	if initial.Code != http.StatusOK || initial.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(initial.Body.Bytes(), &defaults) != nil || len(defaults.AllowedHosts) != 7 {
		t.Fatalf("initial settings: %d %s", initial.Code, initial.Body.String())
	}
	registration := `{"client_name":"Third-party client","redirect_uris":["https://client.example/callback"]}`
	if response := request(http.MethodPost, "/oauth/register", registration, "", false, false); response.Code != http.StatusBadRequest {
		t.Fatalf("unlisted callback: %d %s", response.Code, response.Body.String())
	}
	metadataPath := "/.well-known/oauth-authorization-server"
	if response := request(http.MethodGet, metadataPath, "", "https://client.example", false, false); response.Code != http.StatusOK || response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unlisted CORS origin: %d %s", response.Code, response.Body.String())
	}
	payload := `{"allowed_hosts":["client.example","*.trusted.example","localhost","127.0.0.1","::1"]}`
	updated := request(http.MethodPut, settingsPath, payload, "", true, true)
	if updated.Code != http.StatusOK || updated.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("save settings: %d %s", updated.Code, updated.Body.String())
	}
	if response := request(http.MethodPost, "/oauth/register", registration, "", false, false); response.Code != http.StatusCreated {
		t.Fatalf("allowed callback after save: %d %s", response.Code, response.Body.String())
	}
	for _, origin := range []string{"https://client.example", "https://app.trusted.example:8443", "http://localhost:5173", "http://127.0.0.1:8765", "http://[::1]:8765"} {
		response := request(http.MethodOptions, "/oauth/register", "", origin, false, false)
		if response.Code != http.StatusNoContent || response.Header().Get("Access-Control-Allow-Origin") != origin || response.Header().Get("Access-Control-Allow-Credentials") != "" {
			t.Fatalf("allowed origin %s: %d headers=%v", origin, response.Code, response.Header())
		}
	}
	for _, origin := range []string{"https://chatgpt.com", "https://trusted.example", "https://eviltrusted.example", "https://client.example.evil.test", "http://client.example", "https://client.example/path"} {
		response := request(http.MethodGet, metadataPath, "", origin, false, false)
		if response.Code != http.StatusOK || response.Header().Get("Access-Control-Allow-Origin") != "" || !strings.Contains(response.Header().Get("Vary"), "Origin") {
			t.Fatalf("disallowed origin %s: %d headers=%v", origin, response.Code, response.Header())
		}
	}
	if response := request(http.MethodGet, settingsPath, "", "https://client.example", true, false); response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("admin settings must not be exposed by public CORS middleware")
	}
	if response := request(http.MethodPut, settingsPath, `{"allowed_hosts":[]}`, "", true, true); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"allowed_hosts":[]`) {
		t.Fatalf("save empty allowlist: %d %s", response.Code, response.Body.String())
	}
	if response := request(http.MethodPost, "/oauth/register", registration, "", false, false); response.Code != http.StatusBadRequest {
		t.Fatalf("removed callback: %d %s", response.Code, response.Body.String())
	}
	if response := request(http.MethodGet, metadataPath, "", "https://client.example", false, false); response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("removed origin retained CORS access")
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	server, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	reloaded := request(http.MethodGet, settingsPath, "", "", true, false)
	var settings store.OAuthSettings
	if reloaded.Code != http.StatusOK || json.Unmarshal(reloaded.Body.Bytes(), &settings) != nil || settings.AllowedHosts == nil || len(settings.AllowedHosts) != 0 {
		t.Fatalf("empty settings must survive restart: %d %s", reloaded.Code, reloaded.Body.String())
	}
}

func TestOAuthSettingsRejectsInvalidUpdates(t *testing.T) {
	server, err := New(Config{PublicURL: "https://terra.example", AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	cookie, csrf := settingsSession(t, server)
	before, err := server.auth.OAuthSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{}`, `null`, `{"allowed_hosts":null}`, `{"allowed_hosts":"example.com"}`,
		`{"allowed_hosts":[],"unexpected":true}`, `{"allowed_hosts":[]} {}`,
		`{"allowed_hosts":["*"]}`, `{"allowed_hosts":["https://example.com"]}`,
		`{"allowed_hosts":["example.com/callback"]}`, `{"allowed_hosts":["example.com:443"]}`,
		`{"allowed_hosts":["*example.com"]}`, `{"allowed_hosts":["example.com","bad host"]}`,
	} {
		t.Run(body, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/oauth", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(auth.CSRFHeader, csrf)
			req.AddCookie(cookie)
			recorder := httptest.NewRecorder()
			server.Handler().ServeHTTP(recorder, req)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("invalid update: %d %s", recorder.Code, recorder.Body.String())
			}
			after, err := server.auth.OAuthSettings(t.Context())
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("invalid update changed policy: %#v, err=%v", after, err)
			}
		})
	}
}
