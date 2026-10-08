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
	script, err := embeddedInstallScript.ReadFile("assets/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	installer := filepath.Join(dir, "install.ps1")
	installerScript := strings.ReplaceAll(string(script), "__MCPC_PUBLIC_URL__", powerShellQuote(httpServer.URL))
	// Reproduce hosts where Get-FileHash is unavailable (for example Windows
	// PowerShell inheriting PowerShell 7's module path). The installer must
	// still verify checksums before replacing or stopping the running binary.
	installerScript = strings.Replace(installerScript, "$ErrorActionPreference = 'Stop'", "$ErrorActionPreference = 'Stop'\nfunction Get-FileHash { throw 'Get-FileHash is unavailable in this host' }", 1)
	if err := os.WriteFile(installer, []byte(installerScript), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(token string) (string, error) {
		args := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", installer, "-InstallDir", installDir, "-Config", config}
		if token != "" {
			args = append(args, "-Token", token)
		}
		output, err := exec.Command("powershell.exe", args...).CombinedOutput()
		return string(output), err
	}
	if output, err := run(enrollment.Token); err != nil {
		t.Fatalf("install: %v\n%s", err, output)
	}
	initial, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if output, err := run(""); err != nil {
		t.Fatalf("upgrade: %v\n%s", err, output)
	}
	updated, err := os.ReadFile(config)
	if err != nil || string(initial) != string(updated) {
		t.Fatalf("upgrade changed device identity: %v", err)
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
