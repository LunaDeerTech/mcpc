package terra

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
)

func TestRemoteUpdateRequiresAdminSessionAndCSRF(t *testing.T) {
	s, err := New(Config{PublicURL: "http://localhost", AdminPassword: "test", DataPath: filepath.Join(t.TempDir(), "update.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	enroll, err := s.store.CreateLuna("offline")
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/lunas/" + enroll.Luna.ID + "/update"
	var cookie *http.Cookie
	var csrf string
	call := func(method, path, body string, session, token bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if session {
			r.AddCookie(cookie)
		}
		if token {
			r.Header.Set(auth.CSRFHeader, csrf)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, method := range []string{"GET", "POST"} {
		if w := call(method, path, "", false, false); w.Code != 401 {
			t.Fatalf("%s without session: %d", method, w.Code)
		}
	}
	login := call("POST", "/api/v1/session", `{"password":"test"}`, false, false)
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.CSRF == "" {
		t.Fatalf("login: %s", login.Body.String())
	}
	csrf, cookie = session.CSRF, login.Result().Cookies()[0]
	if w := call("POST", path, "{}", true, false); w.Code != 403 {
		t.Fatalf("POST without CSRF: %d", w.Code)
	}
	if w := call("POST", path, "{}", true, true); w.Code != 409 {
		t.Fatalf("offline device: %d %s", w.Code, w.Body.String())
	}
	w := call("GET", path, "", true, false)
	var view lunaUpdateView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != 200 || view.State != "unavailable" || view.CanUpdate || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("offline status: %d %s", w.Code, w.Body.String())
	}
	if w := call("GET", "/api/v1/lunas/no-such-luna/update", "", true, false); w.Code != 404 {
		t.Fatalf("missing device: %d", w.Code)
	}
	u, err := s.store.LastLunaUpdate(t.Context(), enroll.Luna.ID)
	if err != nil || u.ID != "" {
		t.Fatalf("unexpected scheduled request: %+v %v", u, err)
	}
	// An interrupted Terra process may leave a durable pending job. Unknown
	// delivery is explicit, and viewing it never retries the operation.
	if err := s.store.UpdateLunaRuntime(enroll.Luna.ID, "0.1.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	ok, err := s.store.TryStartLunaUpdate(t.Context(), enroll.Luna.ID, "0.1.0", "", "timeout", s.cfg.Version)
	if err != nil || !ok {
		t.Fatalf("prepare pending job: %v, %v", ok, err)
	}
	if _, err := s.store.DB().Exec(`UPDATE luna_updates SET started_at=? WHERE luna_id=?`, time.Now().Add(-11*time.Minute).Unix(), enroll.Luna.ID); err != nil {
		t.Fatal(err)
	}
	w = call("GET", path, "", true, false)
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != 200 || view.State != "unconfirmed" || view.CanUpdate || !strings.Contains(view.Message, "结果未知") {
		t.Fatalf("expected explicit unconfirmed state: %d %s", w.Code, w.Body.String())
	}
}

func TestLunaUpdateAvailability(t *testing.T) {
	s := &Server{cfg: Config{Version: "2.0.0", LunaArtifactsDir: t.TempDir()}}
	t.Run("unmanaged device", func(t *testing.T) {
		const reason = "foreground process"
		h := protocol.Hello{Version: "1.0.0", OS: "linux", Arch: "amd64", Capabilities: []string{protocol.LunaUpdateCapability}, UpdateUnavailableReason: reason}
		v := s.updateView(&store.Luna{}, store.LunaUpdate{}, h, true)
		if v.CanUpdate || v.State != "unavailable" || !strings.Contains(v.Message, reason) {
			t.Fatalf("manual-only installation advertised as remotely updatable: %+v", v)
		}
	})
	for _, tc := range []struct {
		name, current string
		capable       bool
		state         string
	}{
		{"older agent", "1.0.0", false, "unavailable"},
		{"unversioned", "dev", true, "unavailable"},
		{"ahead", "2.1.0", true, "unavailable"},
		{"current", "2.0.0", true, "current"},
		{"missing checksum or binary", "1.0.0", true, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := protocol.Hello{Version: tc.current, OS: "linux", Arch: "amd64"}
			if tc.capable {
				h.Capabilities = []string{protocol.LunaUpdateCapability}
			}
			v := s.updateView(&store.Luna{Version: "stale"}, store.LunaUpdate{}, h, true)
			if v.CurrentVersion != tc.current || v.State != tc.state || v.CanUpdate || v.Message == "" {
				t.Fatalf("view: %+v", v)
			}
		})
	}
}
