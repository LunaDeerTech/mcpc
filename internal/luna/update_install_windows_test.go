//go:build windows

package luna

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestWindowsInstallerHandoffFailure(t *testing.T) {
	const id = "18b3ad52-e65e-45cc-a1bd-b91f50ed841b"
	req := protocol.LunaUpdateRequest{ID: id, Version: "2.0.0", SHA256: strings.Repeat("0", 64)}
	for _, scenario := range []string{"early exit", "existing receipt", "new owner", "backup", "different identity", "different executable"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			write := func(path, contents string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			stage := filepath.Join(dir, ".mcpc-update-"+id)
			lock := filepath.Join(dir, "install.lock")
			for _, folder := range []string{stage, lock} {
				if err := os.Mkdir(folder, 0700); err != nil {
					t.Fatal(err)
				}
			}
			owner := filepath.Join(lock, "owner")
			write(owner, id)
			binary := filepath.Join(dir, "mcpc-luna.exe")
			config := filepath.Join(dir, "config.json")
			write(binary, "installed binary")
			const cfg = `{"luna_id":"fixture","private_key":"test","terra_url":"https://terra.test"}`
			write(config, cfg)
			write(filepath.Join(stage, "mcpc-luna.exe"), "staged candidate")
			script := filepath.Join(stage, "install.ps1")
			write(script, "exit 37\r\n")
			if scenario == "early exit" {
				// Real detached powershell.exe exits before its installer can record
				// a receipt, stop the parent, or release the installation lock.
				if err := startLunaInstaller(t.Context(), script, binary, config, "background", req); err != nil {
					t.Fatal(err)
				}
				deadline := time.Now().Add(30 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(lock); os.IsNotExist(err) {
						break
					}
					time.Sleep(40 * time.Millisecond)
				}
			} else {
				initial, err := windowsFileIdentity(binary)
				if err != nil {
					t.Fatal(err)
				}
				original, err := Load(config, req.Version)
				if err != nil {
					t.Fatal(err)
				}
				switch scenario {
				case "new owner":
					write(owner, "another installer")
				case "backup":
					write(filepath.Join(stage, "previous.exe"), "keep this recovery copy")
				case "different identity":
					write(config, strings.Replace(cfg, "fixture", "other", 1))
				case "different executable":
					if err := os.Rename(binary, binary+".old"); err != nil {
						t.Fatal(err)
					}
					write(binary, "different installed binary")
				case "existing receipt":
					write(config+".update-failure", id+"\nSpecific installer diagnostic.\n")
				}
				if err := failedWindowsHandoff(binary, config, req, initial, original.Config, 37); err != nil {
					t.Fatal(err)
				}
			}
			report := readLunaUpdateFailure(config)
			if scenario == "new owner" {
				if report != nil {
					t.Fatalf("changed another installer's receipt: %+v", report)
				}
			} else if report == nil || report.ID != id {
				t.Fatalf("no matching failure receipt: %+v", report)
			} else if scenario == "existing receipt" {
				if report.Message != "Specific installer diagnostic." {
					t.Fatal(report.Message)
				}
			} else if !strings.Contains(report.Message, "code 37") {
				t.Fatalf("exit code not reported: %q", report.Message)
			}
			if scenario == "early exit" || scenario == "existing receipt" {
				if _, err := os.Stat(stage); !os.IsNotExist(err) {
					t.Fatalf("stage remains: %v", err)
				}
				if err := os.Mkdir(lock, 0700); err != nil {
					t.Fatalf("next installer could not claim lock: %v", err)
				}
			} else {
				for _, path := range []string{owner, script, filepath.Join(stage, "mcpc-luna.exe")} {
					if _, err := os.Stat(path); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "backup" {
					if contents, err := os.ReadFile(filepath.Join(stage, "previous.exe")); err != nil || string(contents) != "keep this recovery copy" {
						t.Fatal("recovery copy lost")
					}
				}
			}
		})
	}
}
