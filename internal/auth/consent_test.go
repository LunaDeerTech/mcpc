package auth

import (
	"encoding/json"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func consentFixture(t *testing.T) (*Service, url.Values) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project, err := db.CreateProject("Verified project")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(db, "https://terra.example", "secret")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader(`{"client_name":"Verified client","redirect_uris":["http://localhost:8765/callback"],"token_endpoint_auth_method":"none"}`))
	req.Header.Set("Content-Type", "application/json")
	svc.RegisterClient(rec, req)
	var client struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &client); err != nil || client.ClientID == "" {
		t.Fatal(rec.Body.String())
	}
	return svc, url.Values{"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {"http://localhost:8765/callback"}, "resource": {svc.ProjectResource(project.ID)}, "scope": {"files.read commands.execute files.read"}, "code_challenge": {"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"}, "code_challenge_method": {"S256"}, "state": {"original-state"}}
}
func TestConsentDenyNeverIssuesCredentials(t *testing.T) {
	for _, signedIn := range []bool{false, true} {
		t.Run(map[bool]string{false: "anonymous", true: "session"}[signedIn], func(t *testing.T) {
			svc, q := consentFixture(t)
			q.Set("decision", "deny")
			req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(q.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if signedIn {
				login := httptest.NewRecorder()
				if err := svc.createSession(login); err != nil {
					t.Fatal(err)
				}
				req.AddCookie(login.Result().Cookies()[0])
				q.Set("csrf_token", svc.CSRFToken(req))
				req = httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(q.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(login.Result().Cookies()[0])
			}
			rec := httptest.NewRecorder()
			svc.Authorization(rec, req)
			if rec.Code != http.StatusFound {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			u, err := url.Parse(rec.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			if u.Host != "localhost:8765" || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "original-state" || u.Query().Get("code") != "" {
				t.Fatal(u)
			}
			for _, table := range []string{"oauth_codes", "oauth_tokens"} {
				var count int
				if err := svc.Store.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil || count != 0 {
					t.Fatalf("%s count=%d err=%v", table, count, err)
				}
			}
		})
	}
}
func TestConsentDenyRejectsUnregisteredRedirect(t *testing.T) {
	svc, q := consentFixture(t)
	q.Set("decision", "deny")
	q.Set("redirect_uri", "https://evil.example/callback")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(q.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Authorization(rec, req)
	if rec.Code != 400 || rec.Header().Get("Location") != "" {
		t.Fatal(rec.Code, rec.Header())
	}
}
func TestConsentDisplayAndErrorUseValidatedContext(t *testing.T) {
	svc, q := consentFixture(t)
	q.Set("client_name", "Spoofed client")
	q.Set("project_name", "Spoofed project")
	display, err := svc.AuthorizationDisplay(q)
	if err != nil {
		t.Fatal(err)
	}
	if display.ClientName != "Verified client" || display.ProjectName != "Verified project" || len(display.Scopes) != 2 {
		t.Fatalf("%+v", display)
	}
	q.Set("password", "wrong-password")
	q.Set("csrf_token", "secret-csrf")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(q.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	svc.Authorization(rec, req)
	location := rec.Header().Get("Location")
	if rec.Code != 303 || !strings.Contains(location, "error=invalid_password") || strings.Contains(location, "wrong-password") || strings.Contains(location, "secret-csrf") || strings.Contains(location, "Spoofed") {
		t.Fatal(rec.Code, location)
	}
}
func TestConsentDenySessionRequiresCSRF(t *testing.T) {
	svc, q := consentFixture(t)
	login := httptest.NewRecorder()
	if err := svc.createSession(login); err != nil {
		t.Fatal(err)
	}
	q.Set("decision", "deny")
	req := httptest.NewRequest("POST", "/oauth/authorize", strings.NewReader(q.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(login.Result().Cookies()[0])
	rec := httptest.NewRecorder()
	svc.Authorization(rec, req)
	if rec.Code != 303 || !strings.Contains(rec.Header().Get("Location"), "error=csrf_failed") {
		t.Fatal(rec.Code, rec.Header())
	}
}
