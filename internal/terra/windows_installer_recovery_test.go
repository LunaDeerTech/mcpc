//go:build windows

package terra

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Inject a refused stop after the scheduler has suspended the watchdog. This
// exercises the failure path without changing ACLs or terminating an unrelated
// process. The normal installer E2E separately uses the actual Windows scheduler.
func TestWindowsInstallerRestoresWatchAfterDeniedStop(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "candidate.go")
	const candidate = `package main
import ("fmt"; "os")
func main() {
	switch os.Args[1] {
	case "version": fmt.Println("mcpc-luna candidate")
	case "status":
		_, err := os.Stat(os.Args[3]+".watch-paused")
		fmt.Printf("{\"running\":%t,\"pid\":42,\"version\":\"previous\"}\n", os.IsNotExist(err))
	case "stop":
		config := os.Args[3]
		if _, err := os.Stat(config+".watch-stopped"); err != nil { panic("watcher was still running") }
		if err := os.WriteFile(config+".watch-paused", nil, 0600); err != nil { panic(err) }
		fmt.Fprintln(os.Stderr, "access denied by fixture")
		os.Exit(1)
	default: panic("unexpected candidate command")
	}
}`
	if err := os.WriteFile(source, []byte(candidate), 0600); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(dir, "candidate.exe")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", artifact, source).CombinedOutput(); err != nil {
		t.Fatalf("build candidate: %v\n%s", err, out)
	}
	data, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/luna/manifest":
			fmt.Fprintf(w, "%x  mcpc-luna-windows-%s.exe\n", sha256.Sum256(data), runtime.GOARCH)
		case "/downloads/luna/windows/" + runtime.GOARCH:
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	installer, err := embeddedInstallScript.ReadFile("assets/install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	installScript := filepath.Join(dir, "installer.ps1")
	if err := os.WriteFile(installScript, []byte(strings.ReplaceAll(string(installer), "__MCPC_PUBLIC_URL__", powerShellQuote(server.URL))), 0600); err != nil {
		t.Fatal(err)
	}
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("initially-paused-%t", paused), func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "config.json")
			binary := filepath.Join(root, "mcpc-luna.exe")
			files := map[string]string{binary: "original binary", config: "original config", config + ".watch.ps1": "original watcher"}
			for path, content := range files {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if paused {
				if err := os.WriteFile(config+".watch-paused", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Only mock the scheduler commands. The actual installer downloads,
			// checksums, executes and handles the rejected candidate stop.
			script := "$ErrorActionPreference='Stop'\n$cfg=" + powerShellQuote(config) + "\n$bin=" + powerShellQuote(binary) + `
$task = [pscustomobject]@{ State='Running'; Principal=@{UserId=[Security.Principal.WindowsIdentity]::GetCurrent().User.Value}; Actions=@(@{Execute=(Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'); Arguments=('-NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy RemoteSigned -File "'+$cfg+'.watch.ps1" -Binary "'+$bin+'" -Config "'+$cfg+'"')}) }
function Get-ScheduledTask { $task }
function Stop-ScheduledTask { $task.State='Ready'; [IO.File]::WriteAllText("$cfg.watch-stopped", '') }
function Start-ScheduledTask { $task.State='Running'; [IO.File]::WriteAllText("$cfg.watch-restored", '') }
& ` + powerShellQuote(installScript) + " -InstallDir " + powerShellQuote(root) + " -Config " + powerShellQuote(config)
			ps := filepath.Join(root, "fixture.ps1")
			if err := os.WriteFile(ps, []byte(script), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", ps).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "access denied by fixture") || !strings.Contains(string(out), "Unable to stop existing Luna") {
				t.Fatalf("expected failed stop: %v\n%s", err, out)
			}
			for path, expected := range files {
				if got, err := os.ReadFile(path); err != nil || string(got) != expected {
					t.Errorf("original %s changed or missing: %v", filepath.Base(path), err)
				}
			}
			if _, err := os.Stat(config + ".watch-restored"); err != nil {
				t.Errorf("scheduled watchdog was not resumed: %v", err)
			}
			if _, err := os.Stat(config + ".watch-paused"); (err == nil) != paused {
				t.Errorf("expected pause marker present=%t: %v", paused, err)
			}
			if _, err := os.Stat(filepath.Join(root, "install.lock")); !os.IsNotExist(err) {
				t.Errorf("installer left a lock: %v", err)
			}
		})
	}
}
