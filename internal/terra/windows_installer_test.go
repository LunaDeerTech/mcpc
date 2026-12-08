//go:build windows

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
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/luna"
)

func TestWindowsInstallerEnrollUpgradeRotateAndRejectBadChecksum(t *testing.T) {
	const oldVersion, targetVersion = "0.90.1", "0.90.2"
	dir := t.TempDir()
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artifacts, 0o700); err != nil {
		t.Fatal(err)
	}
	arch := strings.ToLower(os.Getenv("PROCESSOR_ARCHITECTURE"))
	if arch != "arm64" {
		arch = "amd64"
	}
	artifactName := "mcpc-luna-windows-" + arch + ".exe"
	artifact := filepath.Join(artifacts, artifactName)
	manifest := filepath.Join(artifacts, "SHA256SUMS")
	publish := func(version string) {
		t.Helper()
		build := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-X main.version="+version, "-o", artifact, "./cmd/mcpc-luna")
		build.Dir = filepath.Join("..", "..")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build Luna %s: %v\n%s", version, err, output)
		}
		binary, err := os.ReadFile(artifact)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manifest, []byte(fmt.Sprintf("%x  %s\n", sha256.Sum256(binary), artifactName)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	publish(oldVersion)
	httpServer := httptest.NewUnstartedServer(nil)
	base := "http://" + httpServer.Listener.Addr().String()
	server, err := New(Config{PublicURL: base, Version: targetVersion, AdminPassword: "secret", DataPath: filepath.Join(dir, "mcpc.db"), LunaArtifactsDir: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	httpServer.Config.Handler = server.Handler()
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	enrollment, err := server.store.CreateLuna("Windows installer")
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "configuration with spaces", "config.json")
	installDir := filepath.Join(dir, "install with spaces")
	// Discover only the task belonging to this temporary config. The scheduler
	// must release the task before Go removes the fixture's directories.
	watchTask := `Get-ScheduledTask -TaskPath '\' -TaskName 'MCPC Luna *' -ErrorAction SilentlyContinue | Where-Object { $_.Actions.Arguments -and $_.Actions.Arguments.Contains(` + powerShellQuote(config+".watch.ps1") + `) }`
	runPS := func(script string) (string, error) {
		out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; "+script).CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() {
		_, err := runPS("$t = " + watchTask + "; if ($t) { Stop-ScheduledTask -InputObject $t; Unregister-ScheduledTask -InputObject $t -Confirm:$false }")
		if err != nil {
			t.Error("clean up fixture task:", err)
		}
		_ = luna.Stop(config)
	})
	bootstrap := filepath.Join(dir, "console command.ps1")
	run := func(token string, mode ...string) (string, error) {
		t.Helper()
		// Execute the actual console command against the public installer route.
		// Reproduce a PowerShell 5.1 session with legacy TLS defaults and verify
		// that TLS 1.2 is enabled before the first request, then delegate to the
		// real cmdlet. HTTP keeps this independent of certificate trust settings.
		// Get-FileHash remains unavailable to retain the checksum regression.
		modeArg := ""
		if len(mode) > 0 {
			modeArg = " -StartupMode " + powerShellQuote(mode[0])
		}
		script := `$ErrorActionPreference = 'Stop'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls
$script:InstallerRequested = $false
function Get-FileHash { throw 'Get-FileHash is unavailable in this host' }
function Invoke-RestMethod {
    param([string]$Uri)
    if (!([Net.ServicePointManager]::SecurityProtocol -band [Net.SecurityProtocolType]::Tls12)) {
        throw 'TLS 1.2 was not enabled before downloading the installer'
    }
    $script:InstallerRequested = $true
    Microsoft.PowerShell.Utility\Invoke-RestMethod -Uri $Uri -ErrorAction Stop
}
` + windowsInstallCommand(httpServer.URL, token) + " -InstallDir " + powerShellQuote(installDir) + " -Config " + powerShellQuote(config) + modeArg + `
if (!$script:InstallerRequested) { throw 'Console command did not download the installer' }
`
		if err := os.WriteFile(bootstrap, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", bootstrap}
		output, err := exec.Command("powershell.exe", args...).CombinedOutput()
		return string(output), err
	}
	if output, err := run(enrollment.Token); err != nil {
		t.Fatalf("install: %v\n%s", err, output)
	}
	if out, err := runPS("$t = @(" + watchTask + "); if ($t.Count -ne 1 -or $t[0].Triggers[0].CimClass.CimClassName -ne 'MSFT_TaskLogonTrigger' -or $t[0].Principal.RunLevel -ne 'Limited' -or $t[0].State -ne 'Running') { throw 'missing active per-user logon watcher' }"); err != nil {
		t.Fatalf("validate registered task: %v\n%s", err, out)
	}
	first, err := luna.Status(config, oldVersion)
	if err != nil || !first.Running {
		t.Fatalf("installed process not running: %+v %v", first, err)
	}
	proc, err := os.FindProcess(first.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err = proc.Kill(); err != nil {
		t.Fatal(err)
	}
	if err = proc.Release(); err != nil {
		t.Fatal(err)
	}
	limit := time.Now().Add(30 * time.Second)
	for {
		state, err := luna.Status(config, oldVersion)
		if err == nil && state.Running && state.PID != first.PID && server.broker.Online(enrollment.Luna.ID) {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("scheduled watchdog did not restore the terminated Luna process")
		}
		time.Sleep(100 * time.Millisecond)
	}
	initial, err := luna.Load(config, "test")
	if err != nil {
		t.Fatal(err)
	}
	if output, err := run(""); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, output)
	}
	updated, err := luna.Load(config, "test")
	// The policy cache can rewrite JSON field ordering after connection. An
	// upgrade must preserve the actual identity and settings, not formatting.
	if err != nil || initial.Config != updated.Config {
		t.Fatalf("upgrade changed device identity or settings: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !server.broker.Online(enrollment.Luna.ID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !server.broker.Online(enrollment.Luna.ID) {
		t.Fatal("installed Luna did not connect to Terra")
	}
	previous, err := luna.Load(config, "test")
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := server.store.RotateLunaToken(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	server.broker.Disconnect(enrollment.Luna.ID)
	if output, err := run(rotated.Token); err != nil {
		t.Fatalf("re-enroll with rotated token: %v\n%s", err, output)
	}
	reenrolled, err := luna.Load(config, "test")
	if err != nil {
		t.Fatal(err)
	}
	if reenrolled.Config.LunaID != enrollment.Luna.ID || reenrolled.Config.PrivateKey == previous.Config.PrivateKey {
		t.Fatal("rotated token did not replace the credentials for the same Luna")
	}
	deadline = time.Now().Add(5 * time.Second)
	for !server.broker.Online(enrollment.Luna.ID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !server.broker.Online(enrollment.Luna.ID) {
		t.Fatal("re-enrolled Luna did not reconnect to Terra")
	}
	if err := os.WriteFile(manifest, []byte(strings.Repeat("0", 64)+"  "+artifactName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := run(""); err == nil || !strings.Contains(output, "checksum mismatch") {
		t.Fatalf("bad checksum: %v\n%s", err, output)
	}
	status, err := luna.Status(config, "test")
	if err != nil || !status.Running || status.Version != oldVersion {
		t.Fatalf("bad download interrupted Luna: %#v, %v", status, err)
	}

	// Replace the public release and dispatch through the same endpoint used
	// by the panel; no local installer command is issued for this upgrade.
	publish(targetVersion)
	cookie, csrf := settingsSession(t, server)
	update := func(method string, wantStatus int) lunaUpdateView {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+"/api/v1/lunas/"+enrollment.Luna.ID+"/update", nil)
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
		if resp.StatusCode != wantStatus {
			response, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s update: %d %s", method, resp.StatusCode, response)
		}
		var view lunaUpdateView
		if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	if view := update(http.MethodGet, http.StatusOK); !view.CanUpdate || view.CurrentVersion != oldVersion || view.TargetVersion != targetVersion {
		t.Fatalf("panel readiness: %+v", view)
	}
	if view := update(http.MethodPost, http.StatusAccepted); view.State != "updating" {
		t.Fatalf("panel dispatch: %+v", view)
	}
	deadline = time.Now().Add(45 * time.Second)
	lock := filepath.Join(filepath.Dir(config), "install.lock")
	var view lunaUpdateView
	for {
		view = update(http.MethodGet, http.StatusOK)
		_, lockErr := os.Stat(lock)
		if view.State == "succeeded" && os.IsNotExist(lockErr) {
			break // The new agent authenticated and the detached installer exited its critical section.
		}
		if view.State == "failed" || time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(filepath.Dir(config), "luna-update.log"))
			t.Fatalf("panel upgrade: %+v\n%s", view, log)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if view.CurrentVersion != targetVersion {
		t.Fatalf("panel reports unexpected version: %+v", view)
	}
	if hello, online := server.broker.Status(enrollment.Luna.ID); !online || hello.Version != targetVersion {
		t.Fatal("updated agent did not authenticate as the original device")
	}
	newStatus, err := luna.Status(config, oldVersion)
	if err != nil || !newStatus.Running || newStatus.Version != targetVersion || newStatus.PID == status.PID {
		t.Fatalf("panel did not replace the running process: %+v, %v", newStatus, err)
	}
	after, err := luna.Load(config, targetVersion)
	if err != nil || after.Config.PrivateKey != reenrolled.Config.PrivateKey || after.Config.LunaID != reenrolled.Config.LunaID {
		t.Fatal("panel update failed to preserve device credentials")
	}
	t.Run("headless boot registration", func(t *testing.T) {
		if os.Getenv("MCPC_TEST_WINDOWS_BOOT") != "1" {
			t.Skip("requires an elevated disposable Windows test account")
		}
		probe, err := runPS("([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.EqualFold(strings.TrimSpace(probe), "True") {
			t.Fatal("MCPC_TEST_WINDOWS_BOOT=1 requires an already elevated test account for Boot registration")
		}
		if out, err := run("", "Boot"); err != nil {
			t.Fatalf("Boot install: %v\n%s", err, out)
		}
		bootState, err := luna.Status(config, targetVersion)
		if err != nil || !bootState.Running || bootState.PID == newStatus.PID {
			t.Fatalf("Boot mode PID: %+v %v", bootState, err)
		}
		identity, err := luna.Load(config, targetVersion)
		if err != nil || identity.Config.PrivateKey != after.Config.PrivateKey || identity.Config.LunaID != after.Config.LunaID {
			t.Fatal("Boot mode changed identity")
		}
		deadline := time.Now().Add(15 * time.Second)
		for !server.broker.Online(enrollment.Luna.ID) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !server.broker.Online(enrollment.Luna.ID) {
			t.Fatal("Boot task did not reconnect")
		}
		stateScript := "$t = @(" + watchTask + "); if ($t.Count -ne 1 -or $t[0].Triggers[0].CimClass.CimClassName -ne 'MSFT_TaskBootTrigger' -or $t[0].Principal.LogonType -ne 'S4U' -or $t[0].Principal.RunLevel -ne 'Limited' -or $t[0].State -ne 'Running') { throw 'missing boot task' }; if ((Get-Process -Id " + fmt.Sprint(bootState.PID) + ").SessionId -ne 0) { throw 'Luna was not started in a headless session' }"
		if out, err := runPS(stateScript); err != nil {
			t.Fatalf("Boot task: %v\n%s", err, out)
		}
		if out, err := run("", "Logon"); err != nil {
			t.Fatalf("restore logon: %v\n%s", err, out)
		}
	})
}
