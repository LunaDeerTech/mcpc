//go:build linux

package terra

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/luna"
)

// Run with MCPC_TEST_LUNA_UPDATE=1 go test ./internal/terra -run '^TestLunaPanelUpdateEndToEnd$'.
// Builds two native binaries and updates a real enrolled background process through the admin API.
func TestLunaPanelUpdateEndToEnd(t *testing.T) {
	if os.Getenv("MCPC_TEST_LUNA_UPDATE") != "1" {
		t.Skip("set MCPC_TEST_LUNA_UPDATE=1 to run the installer and process replacement test")
	}
	const oldVersion, targetVersion = "0.90.1", "0.90.2"
	root := t.TempDir()
	packages := filepath.Join(root, "packages")
	if err := os.Mkdir(packages, 0700); err != nil {
		t.Fatal(err)
	}
	artifactName := "mcpc-luna-linux-" + runtime.GOARCH
	artifact := filepath.Join(packages, artifactName)
	setManifest := func() {
		t.Helper()
		data, err := os.ReadFile(artifact)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(packages, "SHA256SUMS"), []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(data), artifactName)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(version string) {
		t.Helper()
		build := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-X main.version="+version, "-o", artifact+".next", "./cmd/mcpc-luna")
		build.Dir = "../.."
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build Luna %s: %v\n%s", version, err, out)
		}
		if err := os.Rename(artifact+".next", artifact); err != nil {
			t.Fatal(err)
		}
		setManifest()
	}
	publish(oldVersion)
	httpServer := httptest.NewUnstartedServer(nil)
	base := "http://" + httpServer.Listener.Addr().String()
	server, err := New(Config{DataPath: filepath.Join(root, "db"), PublicURL: base, AdminPassword: "secret", Version: targetVersion, LunaArtifactsDir: packages})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	var corruptDownload atomic.Bool
	httpServer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if corruptDownload.Load() && r.URL.Path == "/downloads/luna/linux/"+runtime.GOARCH {
			_, _ = io.WriteString(w, "incomplete transfer")
			return
		}
		server.Handler().ServeHTTP(w, r)
	})
	httpServer.Start()
	t.Cleanup(httpServer.Close)

	device, err := server.store.CreateLuna("Updater test")
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "HOME="+root, "XDG_CONFIG_HOME="+filepath.Join(root, ".config"), "XDG_RUNTIME_DIR="+root,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(root, "absent-bus"), "MCPC_TERRA_URL="+base,
		"MCPC_LUNA_INSTALL_DIR="+filepath.Join(root, ".local", "bin"), "MCPC_LUNA_CONFIG_DIR="+filepath.Join(root, ".config", "mcpc-luna"))
	bin := filepath.Join(root, ".local", "bin", "mcpc-luna")
	cfg := filepath.Join(root, ".config", "mcpc-luna", "config.json")
	// Keep the host's real user service manager out of both installers, even
	// when running this test from the user's active systemd session.
	if err := os.WriteFile(filepath.Join(root, "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	env = append(env, "PATH="+root+":"+os.Getenv("PATH"))
	t.Cleanup(func() {
		if _, err := os.Stat(cfg); err == nil {
			cmd := exec.Command(bin, "stop", "--config", cfg)
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("stop test Luna: %v\n%s", err, out)
			}
		}
	})
	resp, err := http.Get(base + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	install := exec.CommandContext(t.Context(), "sh", "-s", "--", "--token", device.Token)
	install.Env, install.Stdin = env, resp.Body
	output, err := install.CombinedOutput()
	resp.Body.Close()
	if err != nil {
		t.Fatalf("install first release: %v\n%s", err, output)
	}
	initial, err := luna.Load(cfg, oldVersion)
	if err != nil {
		t.Fatal(err)
	}
	publish(targetVersion)
	cookie, csrf := settingsSession(t, server)
	var view struct{ State, Message string }
	api := func(method string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+"/api/v1/lunas/"+device.Luna.ID+"/update", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(cookie)
		req.Header.Set(auth.CSRFHeader, csrf)
		resp, err := httpServer.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s update: %d %s", method, resp.StatusCode, raw)
		}
		view.State, view.Message = "", ""
		if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(state string) {
		t.Helper()
		for deadline := time.Now().Add(55 * time.Second); time.Now().Before(deadline); {
			api(http.MethodGet)
			if view.State == state {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("waiting for %s, last state %s (%s)", state, view.State, view.Message)
	}
	wait("ready")
	before, err := luna.Status(cfg, oldVersion)
	if err != nil || !before.Running || before.Version != oldVersion {
		t.Fatalf("old Luna: running=%t version=%q err=%v", before.Running, before.Version, err)
	}
	// The descriptor and published manifest remain valid on Terra, but Luna
	// receives different bytes. It must reject them before stopping the agent.
	corruptDownload.Store(true)
	api(http.MethodPost)
	wait("failed")
	unchanged, err := luna.Status(cfg, oldVersion)
	if err != nil || !unchanged.Running || unchanged.PID != before.PID {
		t.Fatalf("corrupt download interrupted old Luna: running=%t pid=%d err=%v", unchanged.Running, unchanged.PID, err)
	}
	corruptDownload.Store(false)
	// A package can pass the checksum and version probes yet fail at startup.
	// Verify the detached updater rolls it back and the previous agent reconnects.
	broken := "#!/bin/sh\n[ \"$1\" = version ] || exit 1\necho 'mcpc-luna " + targetVersion + "'\n"
	if err := os.WriteFile(artifact, []byte(broken), 0700); err != nil {
		t.Fatal(err)
	}
	setManifest()
	api(http.MethodPost)
	wait("failed")
	rolledBack, err := luna.Status(cfg, oldVersion)
	if err != nil || !rolledBack.Running || rolledBack.Version != oldVersion || rolledBack.PID == before.PID {
		t.Fatalf("previous Luna not restored: running=%t version=%q pid=%d error=%v", rolledBack.Running, rolledBack.Version, rolledBack.PID, err)
	}
	publish(targetVersion)
	api(http.MethodPost)
	wait("succeeded")
	newState, err := luna.Status(cfg, oldVersion)
	if err != nil || !newState.Running || newState.Version != targetVersion || newState.PID == rolledBack.PID {
		t.Fatalf("process replacement: running=%t version=%q pid=%d err=%v", newState.Running, newState.Version, newState.PID, err)
	}
	updated, err := luna.Load(cfg, targetVersion)
	if err != nil || updated.Config.PrivateKey != initial.Config.PrivateKey || updated.Config.LunaID != initial.Config.LunaID {
		t.Fatal("successful update did not preserve enrolled identity")
	}
	if hello, ok := server.broker.Status(device.Luna.ID); !ok || hello.Version != targetVersion {
		t.Fatal("updated Luna did not authenticate and reconnect with its new version")
	}
	onDisk, err := exec.Command(bin, "version").Output()
	if err != nil || strings.TrimSpace(string(onDisk)) != "mcpc-luna "+targetVersion {
		t.Fatalf("installed executable: %q (%v)", onDisk, err)
	}
}
