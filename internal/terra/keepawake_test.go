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
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestLunaKeepAwakeAdminPolicyAndEnrollment(t *testing.T) {
	s, err := New(Config{PublicURL: "https://terra.example", AdminPassword: "secret", DataPath: filepath.Join(t.TempDir(), "power.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.store.CreateLuna("Sleeping desktop")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/lunas/" + enrollment.Luna.ID + "/keep-awake"
	var cookie *http.Cookie
	var csrf string
	request := func(method, path, body string, authenticated, withCSRF bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if authenticated {
			r.AddCookie(cookie)
		}
		if withCSRF {
			r.Header.Set(auth.CSRFHeader, csrf)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request(http.MethodPatch, path, `{"mode":"off"}`, false, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated update: %d %s", w.Code, w.Body.String())
	}
	login := request(http.MethodPost, "/api/v1/session", `{"password":"secret"}`, false, false)
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || login.Code != http.StatusOK || len(login.Result().Cookies()) != 1 || session.CSRF == "" {
		t.Fatalf("login: %d %s", login.Code, login.Body.String())
	}
	cookie, csrf = login.Result().Cookies()[0], session.CSRF
	if w := request(http.MethodPatch, path, `{"mode":"off"}`, true, false); w.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF: %d %s", w.Code, w.Body.String())
	}
	for _, body := range []string{`{}`, `{"mode":"wrong"}`, `{"mode":"OFF"}`, `{"mode":""}`, `{"mode":true}`, `{broken`} {
		if w := request(http.MethodPatch, path, body, true, true); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid body %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	if w := request(http.MethodPatch, "/api/v1/lunas/missing/keep-awake", `{"mode":"off"}`, true, true); w.Code != http.StatusNotFound {
		t.Fatalf("missing Luna: %d %s", w.Code, w.Body.String())
	}
	luna, err := s.store.GetLuna(enrollment.Luna.ID)
	if err != nil || luna.KeepAwakeMode != "display" || luna.KeepAwakeRevision != 1 {
		t.Fatalf("rejected requests changed policy: %+v, %v", luna, err)
	}
	for _, revision := range []int64{2, 3} {
		w := request(http.MethodPatch, path, `{"mode":"off"}`, true, true)
		var view KeepAwakeView
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != http.StatusOK || view.Mode != "off" || view.Revision != revision || view.Capable || view.Status != nil {
			t.Fatalf("offline update must report saved policy without an applied status: %d %s", w.Code, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("power policy response must not be cached")
		}
	}
	list := request(http.MethodGet, "/api/v1/lunas", "", true, false)
	var lunas []struct {
		KeepAwake KeepAwakeView `json:"keep_awake"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &lunas); err != nil || list.Code != http.StatusOK || len(lunas) != 1 || lunas[0].KeepAwake.Mode != "off" || lunas[0].KeepAwake.Revision != 3 || lunas[0].KeepAwake.Status != nil {
		t.Fatalf("list policy: %d %s", list.Code, list.Body.String())
	}
	overview := request(http.MethodGet, "/api/v1/overview", "", true, false)
	var dashboard struct {
		Lunas []struct {
			KeepAwake KeepAwakeView `json:"keep_awake"`
		} `json:"recent_lunas"`
	}
	if err := json.Unmarshal(overview.Body.Bytes(), &dashboard); err != nil || overview.Code != http.StatusOK || len(dashboard.Lunas) != 1 || dashboard.Lunas[0].KeepAwake.Mode != "off" || dashboard.Lunas[0].KeepAwake.Revision != 3 {
		t.Fatalf("overview policy: %d %s", overview.Code, overview.Body.String())
	}
	rotated := request(http.MethodPost, "/api/v1/lunas/"+enrollment.Luna.ID+"/rotate-token", "", true, true)
	var rotation struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rotated.Body.Bytes(), &rotation); err != nil || rotated.Code != http.StatusOK || rotation.Token == "" {
		t.Fatalf("rotate: %d %s", rotated.Code, rotated.Body.String())
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]string{"token": rotation.Token, "public_key": base64.RawURLEncoding.EncodeToString(public), "version": "test", "os": "windows", "arch": "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	registered := request(http.MethodPost, "/agent/v1/enroll", string(body), false, false)
	var registration struct {
		KeepAwake protocol.KeepAwakeSettings `json:"keep_awake"`
	}
	if err := json.Unmarshal(registered.Body.Bytes(), &registration); err != nil || registered.Code != http.StatusOK || registration.KeepAwake.Mode != "off" || registration.KeepAwake.Revision != 3 {
		t.Fatalf("enrollment must return Terra policy to avoid starting with the wrong mode: %d %s", registered.Code, registered.Body.String())
	}
	if err := s.store.RevokeLuna(enrollment.Luna.ID); err != nil {
		t.Fatal(err)
	}
	if w := request(http.MethodPatch, path, `{"mode":"display"}`, true, true); w.Code != http.StatusConflict {
		t.Fatalf("revoked Luna: %d %s", w.Code, w.Body.String())
	}
	luna, err = s.store.GetLuna(enrollment.Luna.ID)
	if err != nil || luna.KeepAwakeMode != "off" || luna.KeepAwakeRevision != 3 {
		t.Fatalf("revoked request changed saved policy: %+v, %v", luna, err)
	}
}
