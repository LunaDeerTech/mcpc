//go:build darwin

package terra

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/google/uuid"
)

func TestMacOSInstallerLaunchAgent(t *testing.T) {
	if os.Getenv("MCPC_TEST_MACOS_LAUNCHD") != "1" {
		t.Skip("requires an interactive macOS test account with a launchd GUI domain")
	}
	home := t.TempDir()
	install := filepath.Join(home, "bin & tools")
	configDir := filepath.Join(home, "config & files")
	config := filepath.Join(configDir, "config.json")
	artifacts := filepath.Join(home, "artifacts")
	if err := os.Mkdir(artifacts, 0700); err != nil {
		t.Fatal(err)
	}
	name := "mcpc-luna-darwin-" + runtime.GOARCH
	artifact := filepath.Join(artifacts, name)
	build := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-X main.version=0.90.1", "-o", artifact, "./cmd/mcpc-luna")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	binary, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifacts, "SHA256SUMS"), []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(binary), name)), 0600); err != nil {
		t.Fatal(err)
	}
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	server, err := New(Config{DataPath: filepath.Join(home, "db"), AdminPassword: "test", Version: "0.90.1", PublicURL: base, LunaArtifactsDir: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	web.Config.Handler = server.Handler()
	web.Start()
	defer web.Close()
	dev, err := server.store.CreateLuna("launchd integration test")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(base + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("installer: %d %v", resp.StatusCode, err)
	}
	// Only the launchd label is changed, so this test never replaces an existing user's service.
	label := "com.lunadeertech.mcpc-test." + uuid.NewString()
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	script := strings.ReplaceAll(string(raw), "com.lunadeertech.mcpc-luna", label)
	launch := func(args ...string) (string, error) {
		out, err := exec.Command("launchctl", args...).CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() { _, _ = launch("bootout", domain+"/"+label); _ = luna.Stop(config) })
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-s", "--", "--token", dev.Token)
	cmd.Env = append(os.Environ(), "HOME="+home, "MCPC_LUNA_CONFIG_DIR="+configDir, "MCPC_LUNA_INSTALL_DIR="+install)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	wait := func(running bool, oldPID int) int {
		t.Helper()
		deadline := time.Now().Add(35 * time.Second)
		for time.Now().Before(deadline) {
			state, err := luna.Status(config, "test")
			if err == nil && state.Running == running && server.broker.Online(dev.Luna.ID) == running && (!running || state.PID != oldPID) {
				return state.PID
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for running=%v", running)
		return 0
	}
	pid := wait(true, 0)
	original, err := luna.Load(config, "test")
	if err != nil {
		t.Fatal(err)
	}
	instance, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := instance.Kill(); err != nil {
		t.Fatal(err)
	}
	recovered := wait(true, pid)
	if out, err := launch("bootout", domain+"/"+label); err != nil {
		t.Fatalf("bootout: %s: %v", out, err)
	}
	wait(false, 0)
	plist := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	if out, err := launch("bootstrap", domain, plist); err != nil {
		t.Fatalf("bootstrap: %s: %v", out, err)
	}
	wait(true, recovered)
	after, err := luna.Load(config, "test")
	if err != nil || after.Config.LunaID != original.Config.LunaID || after.Config.PrivateKey != original.Config.PrivateKey {
		t.Fatal("device identity changed across launchd restart")
	}
	t.Run("headless LaunchDaemon", func(t *testing.T) {
		if os.Getenv("MCPC_TEST_MACOS_BOOT") != "1" {
			t.Skip("requires an explicitly selected disposable macOS machine")
		}
		if exec.Command("sudo", "-n", "true").Run() != nil {
			t.Fatal("MCPC_TEST_MACOS_BOOT=1 requires passwordless sudo for disposable account registration")
		}
		admin := func(args ...string) string {
			t.Helper()
			out, err := exec.CommandContext(t.Context(), "sudo", append([]string{"-n", "--"}, args...)...).CombinedOutput()
			if err != nil {
				t.Fatalf("admin %s: %v: %s", args[0], err, out)
			}
			return strings.TrimSpace(string(out))
		}
		account := "mcpctest" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		slot := 600
		for ; slot < 2500; slot++ {
			if exec.Command("id", "-nu", strconv.Itoa(slot)).Run() != nil {
				break
			}
		}
		if slot >= 2500 {
			t.Fatal("No unused UID for disposable LaunchDaemon account")
		}
		record := "/Users/" + account
		testHome, err := os.MkdirTemp("/private/tmp", "mcpc-boot-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// The system account is never used outside its own test directory.
			out, err := exec.Command("sudo", "-n", "chown", "-R", strconv.Itoa(os.Getuid()), testHome).CombinedOutput()
			if err != nil {
				t.Errorf("home cleanup permissions: %v %s", err, out)
			}
			if err := os.RemoveAll(testHome); err != nil {
				t.Error(err)
			}
		})
		admin("dscl", ".", "-create", record)
		t.Cleanup(func() {
			if out, err := exec.Command("sudo", "-n", "dscl", ".", "-delete", record).CombinedOutput(); err != nil {
				t.Errorf("remove disposable account: %v: %s", err, out)
			}
		})
		for _, kv := range [][2]string{{"UniqueID", strconv.Itoa(slot)}, {"PrimaryGroupID", "20"}, {"NFSHomeDirectory", testHome}, {"UserShell", "/usr/bin/false"}, {"RealName", "MCPC headless test"}, {"IsHidden", "1"}} {
			admin("dscl", ".", "-create", record, kv[0], kv[1])
		}
		bootBin := filepath.Join(testHome, "mcpc-luna")
		if err = os.WriteFile(bootBin, binary, 0700); err != nil {
			t.Fatal(err)
		}
		admin("chown", "-R", account+":staff", testHome)
		bootConfig := filepath.Join(testHome, "config.json")
		bootDev, err := server.store.CreateLuna("headless launchd test")
		if err != nil {
			t.Fatal(err)
		}
		admin("sudo", "-H", "-u", account, "--", bootBin, "enroll", "--config", bootConfig, "--terra", base, "--token", bootDev.Token)
		helper, err := filepath.Abs("../../scripts/macos-luna-boot.sh")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			out, err := exec.Command("sudo", "-n", "sh", helper, "disable", account).CombinedOutput()
			if err != nil {
				t.Errorf("disable headless job: %v: %s", err, out)
			}
		})
		admin("sh", helper, "enable", account, bootBin, bootConfig)
		job := "system/com.lunadeertech.mcpc-luna.boot." + strconv.Itoa(slot)
		out, err := launch("print", job)
		if err != nil || !strings.Contains(out, "pid = ") {
			t.Fatalf("system domain job: %s %v", out, err)
		}
		if err := exec.Command("launchctl", "print", "gui/"+strconv.Itoa(slot)).Run(); err == nil {
			t.Fatal("unexpected GUI login for headless test user")
		}
		deadline := time.Now().Add(15 * time.Second)
		for !server.broker.Online(bootDev.Luna.ID) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !server.broker.Online(bootDev.Luna.ID) {
			t.Fatal("headless Luna did not authenticate")
		}
		if processes := admin("pgrep", "-U", strconv.Itoa(slot), "-x", "mcpc-luna"); processes == "" {
			t.Fatal("expected an unprivileged Luna process")
		}
	})
}
