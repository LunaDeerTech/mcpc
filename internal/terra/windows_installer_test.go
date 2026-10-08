//go:build windows

package terra

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/luna"
)

func TestWindowsInstallerEnrollUpgradeRotateAndRejectBadChecksum(t *testing.T) {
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
	build := exec.Command("go", "build", "-o", artifact, "./cmd/mcpc-luna")
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(binary)
	manifest := filepath.Join(artifacts, "SHA256SUMS")
	if err := os.WriteFile(manifest, []byte(hex.EncodeToString(hash[:])+"  "+artifactName+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := New(Config{PublicURL: "http://localhost", AdminPassword: "test", DataPath: filepath.Join(dir, "mcpc.db"), LunaArtifactsDir: artifacts})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	server.cfg.PublicURL = httpServer.URL
	enrollment, err := server.store.CreateLuna("Windows installer")
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "configuration with spaces", "config.json")
	installDir := filepath.Join(dir, "install with spaces")
	t.Cleanup(func() { _ = luna.Stop(config) })
	bootstrap := filepath.Join(dir, "console command.ps1")
	run := func(token string) (string, error) {
		t.Helper()
		// Execute the actual console command against the public installer route.
		// Reproduce a PowerShell 5.1 session with legacy TLS defaults and verify
		// that TLS 1.2 is enabled before the first request, then delegate to the
		// real cmdlet. HTTP keeps this independent of certificate trust settings.
		// Get-FileHash remains unavailable to retain the checksum regression.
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
` + windowsInstallCommand(httpServer.URL, token) + " -InstallDir " + powerShellQuote(installDir) + " -Config " + powerShellQuote(config) + `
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
	if err != nil || !status.Running {
		t.Fatalf("bad download interrupted Luna: %#v, %v", status, err)
	}
}
