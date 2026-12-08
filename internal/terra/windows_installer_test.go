//go:build windows

package terra

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/luna"
)

func TestWindowsInstallerEnrollUpgradeRotateAndRejectBadChecksum(t *testing.T) {
	const oldVersion, targetVersion = "0.6.0", "0.90.2"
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
		if baseline := os.Getenv("MCPC_TEST_WINDOWS_BASELINE_DIR"); version == oldVersion && baseline != "" {
			build.Dir = baseline
		}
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
	// Get-ScheduledTask -TaskName does not guarantee wildcard expansion.
	// Compare whole configuration paths after expanding Windows short names.
	watchTask := `Get-ScheduledTask -TaskPath '\' | Where-Object {
		$_.TaskName -like 'MCPC Luna *' -and $_.Actions.Count -eq 1 -and
		$_.Actions[0].Arguments -match ' -Config "([^"]+)"$' -and
		[IO.Path]::GetFullPath($Matches[1]) -eq [IO.Path]::GetFullPath(` + powerShellQuote(config) + `)
	}`
	runPS := func(script string) (string, error) {
		out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "$ErrorActionPreference='Stop'; "+script).CombinedOutput()
		return string(out), err
	}
	t.Cleanup(func() {
		_, err := runPS("foreach ($t in @(" + watchTask + ")) { Stop-ScheduledTask -InputObject $t; Unregister-ScheduledTask -InputObject $t -Confirm:$false }")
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
	output, err := run(enrollment.Token)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, output)
	}
	matches := regexp.MustCompile(`(?m)^Startup: Logon \(Task Scheduler: (MCPC Luna [^()\r\n]+)\)\r?$`).FindStringSubmatch(output)
	if len(matches) != 2 {
		t.Fatalf("no registered task name in installer output: %s", output)
	}
	checkTask := func(t *testing.T, mode string, pid int) {
		t.Helper()
		script := "$mode = " + powerShellQuote(mode) + "; $expectedTask = " + powerShellQuote(matches[1]) +
			"; $expectedConfig = [IO.Path]::GetFullPath(" + powerShellQuote(config) + ")" +
			"; $expectedBinary = [IO.Path]::GetFullPath(" + powerShellQuote(filepath.Join(installDir, "mcpc-luna.exe")) + ")" +
			"; $actual = @(" + watchTask + `); $registered = Get-ScheduledTask -TaskPath '\' -TaskName $expectedTask -ErrorAction SilentlyContinue
$trigger = @($registered.Triggers)[0]; $action = @($registered.Actions)[0]
$details = [ordered]@{expected=$expectedTask; matchingCount=$actual.Count; name=$registered.TaskName; state=[string]$registered.State; trigger=$trigger.CimClass.CimClassName; principal=$registered.Principal.UserId; logon=[string]$registered.Principal.LogonType; level=[string]$registered.Principal.RunLevel; execute=$action.Execute; arguments=$action.Arguments; config=$expectedConfig}
$diagnostic = $details | ConvertTo-Json -Compress
if (!$registered -or $actual.Count -ne 1 -or $actual[0].TaskName -ne $expectedTask -or $registered.State -ne 'Running' -or $registered.Principal.RunLevel -ne 'Limited') { throw "Unexpected scheduled task: $diagnostic" }
if ($action.Arguments -notmatch ' -File "([^"]+)" -Binary "([^"]+)" -Config "([^"]+)"$' -or [IO.Path]::GetFullPath($Matches[1]) -ne "$expectedConfig.watch.ps1" -or [IO.Path]::GetFullPath($Matches[2]) -ne $expectedBinary -or [IO.Path]::GetFullPath($Matches[3]) -ne $expectedConfig) { throw "Incorrect watcher action: $diagnostic" }
if ($mode -eq 'Boot') {
    if ($trigger.CimClass.CimClassName -ne 'MSFT_TaskBootTrigger' -or $registered.Principal.LogonType -ne 'S4U') { throw "Incorrect boot trigger: $diagnostic" }
} elseif ($trigger.CimClass.CimClassName -ne 'MSFT_TaskLogonTrigger' -or $registered.Principal.LogonType -ne 'Interactive') { throw "Incorrect login trigger: $diagnostic" }`
		if mode == "Boot" {
			script += fmt.Sprintf("\nif ((Get-Process -Id %d).SessionId -ne 0) { throw \"Expected session 0: $diagnostic\" }", pid)
		}
		if out, err := runPS(script); err != nil {
			t.Fatalf("validate %s task: %v\n%s", mode, err, out)
		}
	}
	checkTask(t, "Logon", 0)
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
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		// Read only the test device's lifecycle and updater diagnostics.
		// Enrollment configuration and raw environment variables are private.
		redact := strings.NewReplacer(enrollment.Token, "[redacted]", rotated.Token, "[redacted]",
			previous.Config.PrivateKey, "[redacted]", reenrolled.Config.PrivateKey, "[redacted]")
		query := regexp.MustCompile(`(?i)(signature|nonce|token)=[^&\s"]+`)
		cfgDir := filepath.Dir(config)
		state, err := luna.Status(config, "")
		t.Logf("Windows device online=%v running=%v PID=%d version=%q statusError=%v", server.broker.Online(enrollment.Luna.ID), state.Running, state.PID, state.Version, err)
		dbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		job, jobErr := server.store.LastLunaUpdate(dbCtx, enrollment.Luna.ID)
		cancel()
		t.Logf("Windows update job=%s target=%s state=%s error=%v", job.ID, job.Target, job.State, jobErr)
		task, err := runPS("$t = Get-ScheduledTask -TaskPath '\\' -TaskName " + powerShellQuote(matches[1]) + "; $info = Get-ScheduledTaskInfo -InputObject $t; [ordered]@{state=[string]$t.State; trigger=$t.Triggers[0].CimClass.CimClassName; principal=$t.Principal.UserId; mode=[string]$t.Principal.LogonType; lastResult=$info.LastTaskResult} | ConvertTo-Json -Compress")
		t.Logf("Windows task %s queryError=%v", strings.TrimSpace(task), err)
		stages, _ := filepath.Glob(filepath.Join(installDir, ".mcpc-update-*"))
		for _, dir := range append([]string{cfgDir, installDir, filepath.Join(cfgDir, "install.lock")}, stages...) {
			entries, err := os.ReadDir(dir)
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			t.Logf("Windows directory %s entries=%v error=%v", filepath.Base(dir), names, err)
		}
		for _, path := range []string{filepath.Join(cfgDir, "luna-update.log"), filepath.Join(cfgDir, "luna-watch.log"), filepath.Join(cfgDir, "luna.err"), filepath.Join(cfgDir, "luna.log"), config + ".update-failure"} {
			data, err := os.ReadFile(path)
			size := len(data)
			safe := query.ReplaceAllString(redact.Replace(string(data)), "$1=[redacted]")
			if len(safe) > 2400 {
				safe = safe[len(safe)-2400:]
			}
			t.Logf("Windows %s bytes=%d error=%v tail=%q", filepath.Base(path), size, err, safe)
		}
	})
	t.Run("headless boot registration", func(t *testing.T) {
		if os.Getenv("MCPC_TEST_WINDOWS_BOOT") != "1" {
			t.Skip("requires an elevated disposable Windows test account")
		}
		testWindowsHeadlessBoot(t, server, base, oldVersion)
	})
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

	// Repair the released client with the manual installer first. Panel
	// updates are performed by the script embedded in the running client,
	// so the next update must also exercise the newly installed updater.
	const repairedVersion = "0.90.1"
	publish(repairedVersion)
	if output, err := run(""); err != nil {
		t.Fatalf("manual upgrade from %s: %v\n%s", oldVersion, err, output)
	}
	waitForRepair := time.Now().Add(20 * time.Second)
	for {
		if hello, online := server.broker.Status(enrollment.Luna.ID); online && hello.Version == repairedVersion {
			break
		}
		if time.Now().After(waitForRepair) {
			t.Fatal("manually upgraded device did not reconnect with the repaired version")
		}
		time.Sleep(100 * time.Millisecond)
	}
	repaired, err := luna.Status(config, "")
	if err != nil || !repaired.Running || repaired.Version != repairedVersion {
		t.Fatalf("manual repair did not leave Luna running: %+v, %v", repaired, err)
	}
	assertWindowsLunaStaysOnline(t, server, enrollment.Luna.ID, config, repaired.PID)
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
	if view := update(http.MethodGet, http.StatusOK); !view.CanUpdate || view.CurrentVersion != repairedVersion || view.TargetVersion != targetVersion {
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
			t.Fatalf("panel upgrade: %+v", view)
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
	if err != nil || !newStatus.Running || newStatus.Version != targetVersion || newStatus.PID == repaired.PID {
		t.Fatalf("panel did not replace the running process: %+v, %v", newStatus, err)
	}
	after, err := luna.Load(config, targetVersion)
	if err != nil || after.Config.PrivateKey != reenrolled.Config.PrivateKey || after.Config.LunaID != reenrolled.Config.LunaID {
		t.Fatal("panel update failed to preserve device credentials")
	}

	assertWindowsLunaStaysOnline(t, server, enrollment.Luna.ID, config, newStatus.PID)
}

func assertWindowsLunaStaysOnline(t *testing.T, server *Server, deviceID, config string, expectedPID int) {
	t.Helper()
	// A first hello can succeed even if the replacement process or its connection
	// dies shortly after the installer returns. Observe live heartbeats beyond
	// the broker's 40-second inactivity timeout.
	device, err := server.store.GetLuna(deviceID)
	if err != nil {
		t.Fatal(err)
	}
	previousSeen := device.LastSeen
	heartbeats := 0
	for until := time.Now().Add(50 * time.Second); time.Now().Before(until); {
		time.Sleep(time.Second)
		if !server.broker.Online(deviceID) {
			t.Fatal("replacement Luna went offline after the installer returned")
		}
		device, err = server.store.GetLuna(deviceID)
		if err != nil {
			t.Fatal(err)
		}
		if device.LastSeen.After(previousSeen) {
			heartbeats++
			previousSeen = device.LastSeen
		}
	}
	stable, err := luna.Status(config, "")
	if err != nil || !stable.Running || stable.PID != expectedPID || heartbeats < 3 {
		t.Fatalf("post-update stability: pid=%d want=%d running=%t heartbeats=%d err=%v", stable.PID, expectedPID, stable.Running, heartbeats, err)
	}
	t.Logf("replacement PID %d remained online for 50s with %d heartbeats", stable.PID, heartbeats)
}

// Install for a fresh local account through a batch logon. The desktop runner
// remains logged in as a different user throughout this test.
func testWindowsHeadlessBoot(t *testing.T, server *Server, base, version string) {
	t.Helper()
	seed := make([]byte, 6)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	account := fmt.Sprintf("mcpct%x", seed)
	dir, err := os.MkdirTemp(os.Getenv("ProgramData"), "mcpc-boot-test-")
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := server.store.CreateLuna("Windows pre-login account")
	if err != nil {
		t.Fatal(err)
	}
	run := func(step string, extra ...string) (string, error) {
		args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", filepath.Join("testdata", "headless_windows.ps1"), "-Step", step, "-Root", dir, "-Account", account}
		cmd := exec.Command("powershell.exe", append(args, extra...)...)
		if step == "Install" {
			cmd.Env = append(os.Environ(), "MCPC_BOOT_TEST_TOKEN="+enrollment.Token)
		}
		out, err := cmd.CombinedOutput()
		return strings.ReplaceAll(string(out), enrollment.Token, "[redacted]"), err
	}
	t.Cleanup(func() {
		if out, err := run("Cleanup"); err != nil {
			t.Errorf("clean up disposable account: %v\n%s", err, out)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if out, err := run("Install", "-Terra", base); err != nil {
		t.Fatalf("boot installation from batch session: %v\n%s", err, out)
	}
	cfg := filepath.Join(dir, "device", "config.json")
	wait := func(previousPID int) int {
		t.Helper()
		until := time.Now().Add(35 * time.Second)
		for {
			status, err := luna.Status(cfg, version)
			hello, online := server.broker.Status(enrollment.Luna.ID)
			if err == nil && status.Running && status.PID != previousPID && online && hello.Version == version {
				return status.PID
			}
			if time.Now().After(until) {
				t.Fatalf("expected authenticated headless device: status=%+v error=%v online=%v", status, err, online)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	pid := wait(0)
	inspect := func(pid int) {
		t.Helper()
		out, err := run("Inspect", "-LunaPid", fmt.Sprint(pid))
		if err != nil {
			t.Fatalf("inspect S4U session: %v\n%s", err, out)
		}
		t.Log(strings.TrimSpace(out))
	}
	inspect(pid)
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Release()
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	inspect(wait(pid))
}
