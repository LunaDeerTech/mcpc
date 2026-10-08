package luna

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/keepawake"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/coder/websocket"
)

type testPowerGuard struct {
	closed atomic.Int32
	done   chan struct{}
}

func (g *testPowerGuard) Close() error          { g.closed.Add(1); return nil }
func (g *testPowerGuard) Done() <-chan struct{} { return g.done }
func (g *testPowerGuard) Err() error            { return errors.New("power helper exited") }

func keepAwakeTestClient(t *testing.T, terraURL string, mode keepawake.Mode) *Client {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{ConfigPath: filepath.Join(t.TempDir(), "config.json"), Version: "test", Config: Config{
		LunaID: "luna-power", TerraURL: terraURL, PrivateKey: base64.RawURLEncoding.EncodeToString(private), KeepAwake: mode,
	}}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestKeepAwakeCacheValidationDoesNotOverwriteConfig(t *testing.T) {
	client := keepAwakeTestClient(t, "https://terra.example", keepawake.Off)
	before, err := os.ReadFile(client.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	client.Config.KeepAwake = "always"
	if err := client.Save(); err == nil {
		t.Fatal("invalid keep-awake preference was saved")
	}
	after, _ := os.ReadFile(client.ConfigPath)
	if string(after) != string(before) {
		t.Fatal("invalid preference changed the saved configuration")
	}
	data, _ := json.Marshal(client.Config)
	if err := os.WriteFile(client.ConfigPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(client.ConfigPath, "test"); err == nil {
		t.Fatal("invalid keep-awake preference was loaded")
	}
}

func TestEnrollPreservesCachedPolicyWithOlderServerAndValidatesBeforeToken(t *testing.T) {
	var requests atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(enrollmentResponse{LunaID: "luna-power", Name: "Desk", TerraURL: server.URL})
	}))
	defer server.Close()
	for _, mode := range []keepawake.Mode{keepawake.Off, keepawake.System, keepawake.Display, ""} {
		t.Run(string(mode), func(t *testing.T) {
			original := keepAwakeTestClient(t, server.URL, mode)
			rotated, err := Enroll(context.Background(), server.URL, "one-time-token", original.ConfigPath, "next")
			if err != nil {
				t.Fatal(err)
			}
			if rotated.Config.KeepAwake != mode || rotated.Config.LunaID != original.Config.LunaID || rotated.Config.PrivateKey == original.Config.PrivateKey {
				t.Fatal("rotation must replace credentials while preserving the power preference and device ID")
			}
			saved, err := Load(original.ConfigPath, "next")
			if err != nil || saved.Config.KeepAwake != mode {
				t.Fatalf("preference did not survive rotation: %v", err)
			}
		})
	}
	for _, invalid := range []string{`{"luna_id":"luna-power","terra_url":"https://terra.example","private_key":"old-key","keep_awake":"wrong"}`, `{"keep_awake":"off","keep_awake_revision":-1}`, `{broken`} {
		configPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(configPath, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		before := requests.Load()
		if _, err := Enroll(context.Background(), server.URL, "must-not-be-consumed", configPath, "test"); err == nil {
			t.Fatal("invalid local configuration should fail before enrollment")
		}
		if requests.Load() != before {
			t.Fatal("enrollment consumed a token before validating local preferences")
		}
	}
}

func TestRunKeepAwakeSurvivesReconnectAndReleasesOnCancellation(t *testing.T) {
	requests := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		http.Error(w, "Terra temporarily offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := keepAwakeTestClient(t, server.URL, keepawake.Display)
	guard := &testPowerGuard{done: make(chan struct{})}
	var acquired atomic.Int32
	client.acquireKeepAwake = func(mode keepawake.Mode) (io.Closer, error) {
		if mode != keepawake.Display {
			t.Errorf("acquired mode %q, want display", mode)
		}
		acquired.Add(1)
		return guard, nil
	}
	cancel, done := runKeepAwakeClient(t, client)
	for n := 0; n < 2; n++ {
		select {
		case <-requests:
		case <-time.After(5 * time.Second):
			t.Fatal("Luna did not retry the offline Terra")
		}
		state, err := Status(client.ConfigPath, "test")
		if err != nil || state.KeepAwake == nil || !state.KeepAwake.Active || state.KeepAwake.Mode != string(keepawake.Display) {
			t.Fatalf("assertion did not stay active while Terra was offline: %#v, %v", state, err)
		}
		encoded, _ := json.Marshal(state)
		if strings.Contains(string(encoded), client.Config.PrivateKey) || strings.Contains(string(encoded), "private_key") {
			t.Fatal("status exposed Luna credentials")
		}
	}
	if acquired.Load() != 1 || guard.closed.Load() != 0 {
		t.Fatal("reconnect replaced or released the process-scoped assertion")
	}
	cancel()
	<-done
	if guard.closed.Load() != 1 {
		t.Fatal("Luna exit did not release its assertion exactly once")
	}
	state, err := Status(client.ConfigPath, "test")
	if err != nil || state.Running || state.KeepAwake != nil {
		t.Fatalf("stopped Luna still has active assertion state: %#v, %v", state, err)
	}
}

func TestRunReportsKeepAwakeFailureWithoutStoppingLuna(t *testing.T) {
	for _, mode := range []keepawake.Mode{keepawake.Off, keepawake.Display} {
		t.Run(string(mode), func(t *testing.T) {
			requests := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case requests <- struct{}{}:
				default:
				}
				http.Error(w, "offline", http.StatusServiceUnavailable)
			}))
			defer server.Close()
			client := keepAwakeTestClient(t, server.URL, mode)
			var acquired atomic.Int32
			client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) {
				acquired.Add(1)
				return nil, errors.New("native power API unavailable")
			}
			runKeepAwakeClient(t, client)
			select {
			case <-requests:
			case <-time.After(3 * time.Second):
				t.Fatal("power policy blocked the Luna connection")
			}
			state, err := Status(client.ConfigPath, "test")
			if err != nil || state.KeepAwake == nil || state.KeepAwake.Active || state.KeepAwake.Mode != string(mode) {
				t.Fatalf("incorrect inactive state: %#v, %v", state, err)
			}
			if mode == keepawake.Off {
				if acquired.Load() != 0 || state.KeepAwake.Reason != "" {
					t.Fatal("off mode tried to acquire a power assertion")
				}
			} else if acquired.Load() != 1 || !strings.Contains(state.KeepAwake.Reason, "unavailable") {
				t.Fatal("native acquisition error was not reported")
			}
		})
	}
}

func TestRunReportsUnexpectedAssertionExit(t *testing.T) {
	client := keepAwakeTestClient(t, "http://127.0.0.1:1", keepawake.Display)
	guard := &testPowerGuard{done: make(chan struct{})}
	client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) { return guard, nil }
	runKeepAwakeClient(t, client)
	waitFor(t, 3*time.Second, func() bool {
		state, err := Status(client.ConfigPath, "test")
		return err == nil && state.KeepAwake != nil && state.KeepAwake.Active
	})
	close(guard.done)
	waitFor(t, 3*time.Second, func() bool {
		state, err := Status(client.ConfigPath, "test")
		return err == nil && state.Running && state.KeepAwake != nil && !state.KeepAwake.Active && state.KeepAwake.Reason == "power helper exited"
	})
}

func TestRunValidatesAndLocksBeforeAcquiringPowerAssertion(t *testing.T) {
	client := keepAwakeTestClient(t, "http://127.0.0.1:1", keepawake.Display)
	client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) {
		t.Error("power assertion acquired before validation/exclusive ownership")
		return nil, errors.New("unexpected acquire")
	}
	owner, err := acquireInstance(client.ConfigPath, "existing")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := client.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("duplicate process was not rejected: %v", err)
	}
	client.Config.PrivateKey = "invalid"
	if err := client.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("invalid credentials were not rejected: %v", err)
	}
}

func TestEnrollmentUsesTerraPowerPolicyBeforeFirstRun(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(enrollmentResponse{LunaID: "luna-power", Name: "Desk", TerraURL: server.URL,
			KeepAwake: &protocol.KeepAwakeSettings{Mode: "off", Revision: 3}})
	}))
	defer server.Close()
	client := keepAwakeTestClient(t, server.URL, keepawake.Display)
	client.Config.KeepAwakeRevision = 99
	if err := client.Save(); err != nil {
		t.Fatal(err)
	}
	enrolled, err := Enroll(context.Background(), server.URL, "token", client.ConfigPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	if enrolled.Config.KeepAwake != keepawake.Off || enrolled.Config.KeepAwakeRevision != 3 {
		t.Fatal("enrollment did not honor Terra policy over a higher revision local cache")
	}
}

type failingReleaseGuard struct{ closed atomic.Int32 }

func (g *failingReleaseGuard) Close() error {
	g.closed.Add(1)
	return errors.New("native assertion release failed")
}

func TestPowerPolicyReleaseFailureNeverClaimsNewAssertion(t *testing.T) {
	client := keepAwakeTestClient(t, "https://terra.example", keepawake.Display)
	guard := &failingReleaseGuard{}
	var acquired atomic.Int32
	client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) {
		acquired.Add(1)
		return guard, nil
	}
	instance, err := acquireInstance(client.ConfigPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	power := newKeepAwakeManager(context.Background(), client, instance, keepawake.Display)
	defer power.Close()
	for index, mode := range []string{"off", "system"} {
		if err := power.Apply(protocol.KeepAwakeSettings{Mode: mode, Revision: int64(index + 1)}); err != nil {
			t.Fatal(err)
		}
		state := power.Snapshot()
		if state.Mode != mode || state.Active || !strings.Contains(state.Reason, "release failed") {
			t.Fatalf("failed release reported misleading replacement state: %#v", state)
		}
	}
	if acquired.Load() != 1 || guard.closed.Load() != 2 {
		t.Fatal("new assertions were acquired without releasing the previous assertion")
	}
}

func TestPowerPolicyCacheFailureDoesNotUndoLiveSetting(t *testing.T) {
	client := keepAwakeTestClient(t, "https://terra.example", keepawake.Off)
	client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) { return &testPowerGuard{done: make(chan struct{})}, nil }
	instance, err := acquireInstance(client.ConfigPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	power := newKeepAwakeManager(context.Background(), client, instance, keepawake.Off)
	defer power.Close()
	originalPath, originalKey := client.ConfigPath, client.Config.PrivateKey
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	client.ConfigPath = filepath.Join(blocker, "config.json")
	if err := power.Apply(protocol.KeepAwakeSettings{Mode: "system", Revision: 2}); err != nil {
		t.Fatal(err)
	}
	state := power.Snapshot()
	if !state.Active || state.Mode != "system" || !strings.Contains(state.Reason, "could not cache") {
		t.Fatalf("cache failure either undid live policy or went unreported: %#v", state)
	}
	client.ConfigPath = originalPath
	if err := power.Apply(protocol.KeepAwakeSettings{Mode: "system", Revision: 3}); err != nil {
		t.Fatal(err)
	}
	state = power.Snapshot()
	if !state.Active || state.Reason != "" {
		t.Fatalf("recovered cache failure remained in status: %#v", state)
	}
	saved, err := Load(originalPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Config.KeepAwake != keepawake.System || saved.Config.KeepAwakeRevision != 3 || saved.Config.PrivateKey != originalKey {
		t.Fatal("recovered policy cache omitted latest settings or changed credentials")
	}
}

func TestPowerPolicyCachePreservesDiskConfigAndSymlinkLifecycle(t *testing.T) {
	client := keepAwakeTestClient(t, "https://persisted-terra.example", keepawake.Off)
	canonicalPath := client.ConfigPath
	data, err := os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatal(err)
	}
	var original map[string]any
	if err := json.Unmarshal(data, &original); err != nil {
		t.Fatal(err)
	}
	original["future_setting"] = map[string]any{"enabled": true, "retries": float64(7)}
	data, err = json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canonicalPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(t.TempDir(), "config-link.json")
	if err := os.Symlink(canonicalPath, aliasPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatal(err)
	}
	client.ConfigPath = aliasPath
	// These values exist only in this process. A server policy update may not
	// save a --terra override or overwrite later edits made on disk.
	client.Config.TerraURL = "https://runtime-override.example"
	client.Config.Name = "runtime-only name"
	client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) { return &testPowerGuard{done: make(chan struct{})}, nil }
	instance, err := acquireInstance(aliasPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	power := newKeepAwakeManager(context.Background(), client, instance, keepawake.Off)
	defer power.Close()
	if err := power.Apply(protocol.KeepAwakeSettings{Mode: "system", Revision: 5}); err != nil {
		t.Fatal(err)
	}
	if state := power.Snapshot(); !state.Active || state.Reason != "" {
		t.Fatalf("policy was not cached: %#v", state)
	}
	info, err := os.Lstat(aliasPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("policy cache replaced the config symlink: %v", err)
	}
	data, err = os.ReadFile(canonicalPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	original["keep_awake"], original["keep_awake_revision"] = "system", float64(5)
	if !reflect.DeepEqual(saved, original) {
		t.Fatal("cache changed fields other than keep_awake and keep_awake_revision")
	}
	for _, path := range []string{canonicalPath, aliasPath} {
		state, err := Status(path, "test")
		if err != nil || !state.Running || state.PID != os.Getpid() || state.ConfigPath != instance.state.ConfigPath {
			t.Fatalf("canonical/alias status changed after cache: %#v, %v", state, err)
		}
		if other, err := acquireInstance(path, "duplicate"); !errors.Is(err, ErrAlreadyRunning) {
			if other != nil {
				_ = other.Close()
			}
			t.Fatalf("canonical/alias bypassed instance lock: %v", err)
		}
		// Stop must still locate this exact process through either spelling.
		// Its existing self-stop guard keeps the test runner alive.
		if err := Stop(path); err == nil || !strings.Contains(err.Error(), "current Luna process") {
			t.Fatalf("stop lost the canonical/alias instance: %v", err)
		}
	}
}

func TestPowerPolicyCacheDoesNotReplaceReenrolledIdentityOrMissingConfig(t *testing.T) {
	for _, changedField := range []string{"luna_id", "private_key", "missing"} {
		t.Run(changedField, func(t *testing.T) {
			client := keepAwakeTestClient(t, "https://terra.example", keepawake.Off)
			client.acquireKeepAwake = func(keepawake.Mode) (io.Closer, error) { return &testPowerGuard{done: make(chan struct{})}, nil }
			instance, err := acquireInstance(client.ConfigPath, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer instance.Close()
			power := newKeepAwakeManager(context.Background(), client, instance, keepawake.Off)
			defer power.Close()
			var original []byte
			if changedField == "missing" {
				if err := os.Remove(client.ConfigPath); err != nil {
					t.Fatal(err)
				}
			} else {
				replacement := &Client{ConfigPath: client.ConfigPath, Config: client.Config}
				if changedField == "luna_id" {
					replacement.Config.LunaID = "another-device"
				} else {
					replacement.Config.PrivateKey = "rotated-private-key"
				}
				if err := replacement.Save(); err != nil {
					t.Fatal(err)
				}
				original, err = os.ReadFile(client.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := power.Apply(protocol.KeepAwakeSettings{Mode: "system", Revision: 2}); err != nil {
				t.Fatal(err)
			}
			state := power.Snapshot()
			if !state.Active || !strings.Contains(state.Reason, "could not cache") {
				t.Fatalf("failed cache was not reported independently of live state: %#v", state)
			}
			data, err := os.ReadFile(client.ConfigPath)
			if changedField == "missing" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("policy cache recreated a removed configuration")
				}
			} else if err != nil || string(data) != string(original) || !strings.Contains(state.Reason, "identity changed") {
				t.Fatal("policy cache altered credentials or policy belonging to a reenrolled identity")
			}
		})
	}
}

func TestTerraControlsLivePowerModesAndReconnectResetsRevisionOrdering(t *testing.T) {
	sessions := make(chan *powerTestSession, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/v1/challenge" {
			_ = json.NewEncoder(w).Encode(challengeResponse{Nonce: "power-test"})
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		session := &powerTestSession{conn: conn, received: make(chan protocol.Envelope, 64)}
		sessions <- session
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var envelope protocol.Envelope
			if json.Unmarshal(data, &envelope) == nil {
				session.received <- envelope
			}
		}
	}))
	defer server.Close()
	client := keepAwakeTestClient(t, server.URL, keepawake.Off)
	originalPrivateKey := client.Config.PrivateKey
	guards := make(chan *testPowerGuard, 8)
	client.acquireKeepAwake = func(mode keepawake.Mode) (io.Closer, error) {
		guard := &testPowerGuard{done: make(chan struct{})}
		guards <- guard
		return guard, nil
	}
	cancel, done := runKeepAwakeClient(t, client)
	session := nextPowerSession(t, sessions)
	hello := readPowerHello(t, session)
	if hello.KeepAwake == nil || hello.KeepAwake.Mode != "off" || hello.KeepAwake.Active || !containsPowerCapability(hello.Capabilities) {
		t.Fatalf("Hello omitted cached power status/capability: %#v", hello)
	}
	sendPowerPolicy(t, session, "display", 10)
	awaitPowerStatus(t, session, "display", 10, true)
	first := <-guards
	sendPowerPolicy(t, session, "system", 11)
	awaitPowerStatus(t, session, "system", 11, true)
	second := <-guards
	if first.closed.Load() != 1 {
		t.Fatal("changing mode did not release the previous assertion")
	}
	sendPowerPolicy(t, session, "off", 10)
	awaitPowerStatus(t, session, "system", 11, true)
	if second.closed.Load() != 0 {
		t.Fatal("an older revision rolled back the current assertion")
	}
	sendPowerPolicy(t, session, "invalid", 999)
	sendPowerPolicy(t, session, "off", 12)
	awaitPowerStatus(t, session, "off", 12, false)
	if second.closed.Load() != 1 {
		t.Fatal("off did not release the system assertion")
	}
	sendPowerPolicy(t, session, "display", 12)
	awaitPowerStatus(t, session, "off", 12, false)
	saved, err := Load(client.ConfigPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Config.KeepAwake != keepawake.Off || saved.Config.KeepAwakeRevision != 12 || saved.Config.PrivateKey != originalPrivateKey {
		t.Fatal("server policy cache changed credentials or missed the latest revision")
	}
	_ = session.conn.CloseNow()
	session = nextPowerSession(t, sessions)
	hello = readPowerHello(t, session)
	if hello.KeepAwake == nil || hello.KeepAwake.Mode != "off" || hello.KeepAwake.Revision != 12 {
		t.Fatalf("reconnect lost the last policy: %#v", hello.KeepAwake)
	}
	// A restored Terra database may have lower revisions; its first settings
	// on the new authenticated connection still override our offline cache.
	sendPowerPolicy(t, session, "display", 1)
	awaitPowerStatus(t, session, "display", 1, true)
	third := <-guards
	close(third.done)
	failed := awaitPowerStatus(t, session, "display", 1, false)
	if failed.Reason != "power helper exited" {
		t.Fatalf("helper failure was not immediately reported to Terra: %#v", failed)
	}
	sendPowerPolicy(t, session, "system", 2)
	awaitPowerStatus(t, session, "system", 2, true)
	fourth := <-guards
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Luna did not stop")
	}
	if fourth.closed.Load() != 1 {
		t.Fatal("Luna exit did not release the last live setting")
	}
	// An offline process restart uses the last policy delivered by Terra.
	restarted, err := Load(client.ConfigPath, "test")
	if err != nil {
		t.Fatal(err)
	}
	restarted.Config.TerraURL = "http://127.0.0.1:1"
	restartedMode := make(chan keepawake.Mode, 1)
	restarted.acquireKeepAwake = func(mode keepawake.Mode) (io.Closer, error) {
		restartedMode <- mode
		return &testPowerGuard{done: make(chan struct{})}, nil
	}
	runKeepAwakeClient(t, restarted)
	select {
	case mode := <-restartedMode:
		if mode != keepawake.System || restarted.Config.KeepAwakeRevision != 2 {
			t.Fatal("restart ignored cached Terra policy")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("offline restart did not acquire cached assertion")
	}
}

type powerTestSession struct {
	conn     *websocket.Conn
	received chan protocol.Envelope
}

func nextPowerSession(t *testing.T, sessions <-chan *powerTestSession) *powerTestSession {
	t.Helper()
	select {
	case session := <-sessions:
		return session
	case <-time.After(5 * time.Second):
		t.Fatal("Luna did not connect")
	}
	return nil
}

func readPowerHello(t *testing.T, session *powerTestSession) protocol.Hello {
	t.Helper()
	select {
	case envelope := <-session.received:
		var hello protocol.Hello
		if envelope.Type != protocol.TypeHello || json.Unmarshal(envelope.Payload, &hello) != nil {
			t.Fatalf("first message was not a valid Hello: %#v", envelope)
		}
		return hello
	case <-time.After(3 * time.Second):
		t.Fatal("Luna did not send Hello")
	}
	return protocol.Hello{}
}

func containsPowerCapability(capabilities []string) bool {
	for _, capability := range capabilities {
		if capability == "keep_awake" {
			return true
		}
	}
	return false
}

func sendPowerPolicy(t *testing.T, session *powerTestSession, mode string, revision int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	envelope := protocol.Envelope{Version: protocol.Version, Type: protocol.TypeKeepAwakeSettings, Payload: mustJSON(protocol.KeepAwakeSettings{Mode: mode, Revision: revision})}
	if err := session.conn.Write(ctx, websocket.MessageText, mustJSON(envelope)); err != nil {
		t.Fatal(err)
	}
}

func awaitPowerStatus(t *testing.T, session *powerTestSession, mode string, revision int64, active bool) protocol.KeepAwakeStatus {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case envelope := <-session.received:
			if envelope.Type != protocol.TypeKeepAwakeStatus {
				continue
			}
			var state protocol.KeepAwakeStatus
			if err := json.Unmarshal(envelope.Payload, &state); err != nil {
				t.Fatal(err)
			}
			if state.Mode == mode && state.Revision == revision && state.Active == active {
				return state
			}
		case <-deadline.C:
			t.Fatalf("did not receive power status mode=%s revision=%d active=%v", mode, revision, active)
		}
	}
}

func runKeepAwakeClient(t *testing.T, client *Client) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := client.Run(ctx); err != nil {
			t.Errorf("run Luna: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Luna did not stop after cancellation")
		}
	})
	return cancel, done
}
