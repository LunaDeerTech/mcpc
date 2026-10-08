package terra

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// Exercise a real authenticated admin request, reverse connection, running
// Luna, policy cache, status acknowledgement, and reconnect together.
func TestKeepAwakeAdminPolicyRoundTripThroughLuna(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	publicURL := "http://" + listener.Addr().String()
	server, err := New(Config{PublicURL: publicURL, AdminPassword: "test-secret", DataPath: filepath.Join(t.TempDir(), "mcpc.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	httpServer := &http.Server{Handler: server.Handler()}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	login := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/session", strings.NewReader(`{"password":"test-secret"}`))
	r.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(login, r)
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || login.Code != http.StatusOK || len(login.Result().Cookies()) != 1 || session.CSRF == "" {
		t.Fatalf("admin login: %d %s", login.Code, login.Body.String())
	}
	cookie := login.Result().Cookies()[0]
	created, err := server.store.CreateLuna("Power policy round trip")
	if err != nil {
		t.Fatal(err)
	}
	// Saving off before first enrollment must avoid acquiring the default
	// display assertion even briefly before the reverse connection is ready.
	initial, err := server.store.SetLunaKeepAwake(created.Luna.ID, "off")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "luna.json")
	client, err := lunaclient.Enroll(context.Background(), publicURL, created.Token, configPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	if string(client.Config.KeepAwake) != "off" {
		t.Fatal("enrollment did not cache Terra's initial off policy")
	}
	identity := client.Config.PrivateKey
	run := func(client *lunaclient.Client) func() {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := client.Run(ctx); err != nil {
				t.Errorf("Luna stopped unexpectedly: %v", err)
			}
		}()
		stop := func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("Luna did not stop")
			}
		}
		t.Cleanup(stop)
		return stop
	}
	wait := func(description string, ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if ready() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal(description)
	}
	waitApplied := func(mode string, revision int64) {
		t.Helper()
		wait("Luna did not acknowledge the current Terra policy", func() bool {
			hello, online := server.broker.Status(created.Luna.ID)
			if !online || hello.KeepAwake == nil || hello.KeepAwake.Mode != mode || hello.KeepAwake.Revision != revision {
				return false
			}
			status := hello.KeepAwake
			if mode == "off" {
				return !status.Active && status.Reason == ""
			}
			// Unsupported/native failures must reach Terra as diagnostics,
			// not be misreported as an active assertion.
			return (status.Active && status.Supported && status.Reason == "") || (!status.Active && status.Reason != "")
		})
	}
	type savedPolicy struct {
		Mode     string                    `json:"mode"`
		Revision int64                     `json:"revision"`
		Status   *protocol.KeepAwakeStatus `json:"status"`
	}
	save := func(mode string) savedPolicy {
		t.Helper()
		request := httptest.NewRequest(http.MethodPatch, "/api/v1/lunas/"+created.Luna.ID+"/keep-awake", strings.NewReader(`{"mode":"`+mode+`"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(auth.CSRFHeader, session.CSRF)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		var saved savedPolicy
		if err := json.Unmarshal(response.Body.Bytes(), &saved); err != nil || response.Code != http.StatusOK || saved.Mode != mode || saved.Revision <= 0 {
			t.Fatalf("save policy: %d %s", response.Code, response.Body.String())
		}
		return saved
	}
	stop := run(client)
	waitApplied("off", initial.KeepAwakeRevision)
	system := save("system")
	waitApplied("system", system.Revision)
	off := save("off")
	waitApplied("off", off.Revision)
	if off.Revision <= system.Revision {
		t.Fatal("live policy changes must advance the revision")
	}
	cached, err := lunaclient.Load(configPath, "test")
	if err != nil || string(cached.Config.KeepAwake) != "off" || cached.Config.PrivateKey != identity {
		t.Fatal("live updates did not persist the policy cache while preserving credentials")
	}
	stop()
	wait("Luna did not go offline", func() bool { return !server.broker.Online(created.Luna.ID) })
	display := save("display")
	if display.Status != nil {
		t.Fatal("offline save must not claim an applied live status")
	}
	// The client still has off cached. Reconnecting must accept Terra's latest
	// display policy without any command or file edit on the device.
	reconnected, err := lunaclient.Load(configPath, "test")
	if err != nil || string(reconnected.Config.KeepAwake) != "off" {
		t.Fatal("offline settings should be synchronized through the connection")
	}
	run(reconnected)
	waitApplied("display", display.Revision)
	cached, err = lunaclient.Load(configPath, "test")
	if err != nil || string(cached.Config.KeepAwake) != "display" || cached.Config.PrivateKey != identity {
		t.Fatal("reconnect did not cache Terra's latest policy or changed credentials")
	}
}
