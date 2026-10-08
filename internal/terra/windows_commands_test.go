package terra

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/store"
)

// Exercise the same authenticated endpoints used by all three console flows.
// Both update commands must be available even before a Luna reports its OS.
func TestWindowsCommandsAcrossLunaLifecycle(t *testing.T) {
	const publicURL = "https://terra.example.test"
	s, err := New(Config{PublicURL: publicURL, AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "commands.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	login := httptest.NewRecorder()
	loginRequest := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"secret"}`))
	loginRequest.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(login, loginRequest)
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || login.Code != http.StatusOK || session.CSRF == "" || len(login.Result().Cookies()) != 1 {
		t.Fatalf("login failed: %d %s", login.Code, login.Body.String())
	}
	cookie := login.Result().Cookies()[0]
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(auth.CSRFHeader, session.CSRF)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	type enrollmentResult struct {
		Luna           store.Luna `json:"luna"`
		Token          string     `json:"token"`
		Install        string     `json:"install_command"`
		WindowsInstall string     `json:"windows_install_command"`
	}
	created := request(http.MethodPost, "/api/v1/lunas", `{"name":"Windows desktop"}`)
	var enrollment enrollmentResult
	if err := json.Unmarshal(created.Body.Bytes(), &enrollment); err != nil || created.Code != http.StatusCreated || enrollment.Luna.ID == "" || enrollment.Token == "" {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	checkEnrollment := func(result enrollmentResult) {
		t.Helper()
		if result.Install != installCommand(publicURL, result.Token) || result.WindowsInstall != windowsInstallCommand(publicURL, result.Token) || !strings.Contains(result.WindowsInstall, "/install.ps1") || !strings.Contains(result.WindowsInstall, " -Token ") {
			t.Fatal("enrollment must include separate Unix and token-bearing PowerShell commands")
		}
	}
	checkEnrollment(enrollment)
	type commands struct {
		ID      string `json:"id"`
		Update  string `json:"update_command"`
		Unix    string `json:"unix_update_command"`
		Windows string `json:"windows_update_command"`
	}
	checkUpdates := func(os string) {
		t.Helper()
		list := request(http.MethodGet, "/api/v1/lunas", "")
		var items []commands
		if err := json.Unmarshal(list.Body.Bytes(), &items); err != nil || list.Code != http.StatusOK || len(items) != 1 {
			t.Fatalf("list: %d %s", list.Code, list.Body.String())
		}
		overview := request(http.MethodGet, "/api/v1/overview", "")
		var dashboard struct {
			Lunas []commands `json:"recent_lunas"`
		}
		if err := json.Unmarshal(overview.Body.Bytes(), &dashboard); err != nil || overview.Code != http.StatusOK || len(dashboard.Lunas) != 1 {
			t.Fatalf("overview: %d %s", overview.Code, overview.Body.String())
		}
		for _, item := range append(items, dashboard.Lunas...) {
			if item.ID != enrollment.Luna.ID || item.Unix != updateCommand(publicURL) || item.Windows != windowsInstallCommand(publicURL, "") || strings.Contains(item.Windows, "-Token") || item.Update != platformUpdateCommand(publicURL, os) {
				t.Fatalf("incorrect platform commands for %q: %+v", os, item)
			}
		}
	}
	checkUpdates("")
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "0.5.0", "windows", "amd64"); err != nil {
		t.Fatal(err)
	}
	checkUpdates("windows")
	rotated := request(http.MethodPost, "/api/v1/lunas/"+enrollment.Luna.ID+"/rotate-token", "")
	var rotation enrollmentResult
	if err := json.Unmarshal(rotated.Body.Bytes(), &rotation); err != nil || rotated.Code != http.StatusOK || rotation.Token == "" || rotation.Token == enrollment.Token {
		t.Fatalf("rotate: %d %s", rotated.Code, rotated.Body.String())
	}
	checkEnrollment(rotation)
	if created.Header().Get("Cache-Control") != "no-store" || rotated.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("enrollment commands must not be cached")
	}
}
