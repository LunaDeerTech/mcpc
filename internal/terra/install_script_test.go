package terra

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallScriptLifecycleOutputAndSafety(t *testing.T) {
	data, err := embeddedInstallScript.ReadFile("assets/install.sh")
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	home := filepath.Join(root, "home")
	binDir := filepath.Join(root, "fake-bin")
	installDir := filepath.Join(home, ".local", "bin")
	configDir := filepath.Join(home, ".config", "mcpc-luna")
	artifactPath := filepath.Join(root, "artifact")
	manifestPath := filepath.Join(root, "SHA256SUMS")
	serviceLog := filepath.Join(root, "systemctl.log")
	installerPath := filepath.Join(root, "install.sh")

	for _, dir := range []string{home, binDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(installerPath, data, 0o755); err != nil {
		t.Fatal(err)
	}

	writeExecutable := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable("uname", `#!/bin/sh
case "$1" in
  -s) echo Linux ;;
  -m) echo x86_64 ;;
  *) exit 1 ;;
esac
`)
	writeExecutable("curl", `#!/bin/sh
out=""
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift 2 ;;
    -*) shift ;;
    *) url=$1; shift ;;
  esac
done
case "$url" in
  */manifest) cp "$TEST_MANIFEST" "$out" ;;
  *) cp "$TEST_ARTIFACT" "$out" ;;
esac
`)
	writeExecutable("systemctl", `#!/bin/sh
printf '%s\n' "$*" >> "$TEST_SYSTEMCTL_LOG"
if [ "${TEST_SYSTEMCTL_FAIL_DAEMON:-0}" = "1" ] && [ "$*" = "--user daemon-reload" ]; then
  echo "raw dbus failure" >&2
  exit 1
fi
exit 0
`)

	writeArtifact := func(version string) {
		t.Helper()
		content := `#!/bin/sh
case "${1:-}" in
  version)
    echo "mcpc-luna VERSION"
    ;;
  enroll)
    shift
    config=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --config) config=$2; shift 2 ;;
        *) shift ;;
      esac
    done
    mkdir -p "$(dirname "$config")"
    printf '{"luna_id":"test-luna"}\n' > "$config"
    echo "enrolled Luna Test Luna (test-luna), config saved to $config"
    ;;
  *) exit 0 ;;
esac
`
		content = strings.ReplaceAll(content, "VERSION", version)
		if err := os.WriteFile(artifactPath, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(content))
		manifest := hex.EncodeToString(sum[:]) + "  mcpc-luna-linux-amd64\n"
		if err := os.WriteFile(manifestPath, []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	failDaemonReload := false
	runInstaller := func(args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{installerPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"HOME="+home,
			"MCPC_TERRA_URL=https://terra.test",
			"MCPC_LUNA_INSTALL_DIR="+installDir,
			"MCPC_LUNA_CONFIG_DIR="+configDir,
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TEST_ARTIFACT="+artifactPath,
			"TEST_MANIFEST="+manifestPath,
			"TEST_SYSTEMCTL_LOG="+serviceLog,
		)
		if failDaemonReload {
			cmd.Env = append(cmd.Env, "TEST_SYSTEMCTL_FAIL_DAEMON=1")
		}
		output, err := cmd.CombinedOutput()
		return string(output), err
	}

	writeArtifact("0.4.0")
	const token = "installer-secret-token"
	firstOutput, err := runInstaller("--token", token)
	if err != nil {
		t.Fatalf("first install failed: %v\n%s", err, firstOutput)
	}
	for _, required := range []string{
		"MCPC Luna Installer",
		"[1/6] Checking system",
		"[2/6] Downloading Luna",
		"Download complete",
		"[3/6] Verifying download",
		"SHA-256 checksum verified",
		"[4/6] Configuring Luna",
		"Registering Luna with Terra...",
		"[5/6] Installing service",
		"mcpc-luna.service is running",
		"[6/6] Installation complete",
		"Version: mcpc-luna 0.4.0",
		"Service: mcpc-luna.service (running)",
	} {
		if !strings.Contains(firstOutput, required) {
			t.Fatalf("first install output is missing %q:\n%s", required, firstOutput)
		}
	}
	if strings.Contains(firstOutput, token) {
		t.Fatalf("installer output leaked the enrollment token: %s", firstOutput)
	}

	writeArtifact("0.5.0")
	upgradeOutput, err := runInstaller()
	if err != nil {
		t.Fatalf("upgrade failed: %v\n%s", err, upgradeOutput)
	}
	for _, required := range []string{
		"Upgrade: mcpc-luna 0.4.0 -> mcpc-luna 0.5.0",
		"Existing configuration found",
		"Keeping existing Luna identity",
		"Version: mcpc-luna 0.5.0",
	} {
		if !strings.Contains(upgradeOutput, required) {
			t.Fatalf("upgrade output is missing %q:\n%s", required, upgradeOutput)
		}
	}
	if strings.Contains(upgradeOutput, "Registering Luna with Terra") {
		t.Fatalf("upgrade without a token must not re-enroll Luna: %s", upgradeOutput)
	}

	serviceCalls, err := os.ReadFile(serviceLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"--user daemon-reload",
		"--user enable mcpc-luna.service",
		"--user restart mcpc-luna.service",
		"--user is-active --quiet mcpc-luna.service",
	} {
		if !strings.Contains(string(serviceCalls), required) {
			t.Fatalf("systemctl call log is missing %q:\n%s", required, serviceCalls)
		}
	}

	writeArtifact("0.6.0")
	failDaemonReload = true
	serviceFailureOutput, err := runInstaller()
	failDaemonReload = false
	if err == nil {
		t.Fatalf("systemd user-manager failure unexpectedly succeeded:\n%s", serviceFailureOutput)
	}
	for _, required := range []string{
		"Unable to restart the Luna service.",
		"The systemd user manager is not available.",
		"Luna binary has been installed successfully:",
		"Run manually with:",
	} {
		if !strings.Contains(serviceFailureOutput, required) {
			t.Fatalf("systemd failure output is missing %q:\n%s", required, serviceFailureOutput)
		}
	}
	if strings.Contains(serviceFailureOutput, "raw dbus failure") {
		t.Fatalf("installer exposed the raw systemctl error instead of its actionable message:\n%s", serviceFailureOutput)
	}

	installedPath := filepath.Join(installDir, "mcpc-luna")
	beforeMismatch, err := os.ReadFile(installedPath)
	if err != nil {
		t.Fatal(err)
	}
	writeArtifact("0.7.0")
	if err := os.WriteFile(manifestPath, []byte(strings.Repeat("0", 64)+"  mcpc-luna-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mismatchOutput, err := runInstaller()
	if err == nil {
		t.Fatalf("checksum mismatch unexpectedly succeeded:\n%s", mismatchOutput)
	}
	if !strings.Contains(mismatchOutput, "Luna artifact checksum mismatch") || !strings.Contains(mismatchOutput, "existing Luna installation was not replaced") {
		t.Fatalf("checksum failure was not explained clearly:\n%s", mismatchOutput)
	}
	afterMismatch, err := os.ReadFile(installedPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterMismatch) != string(beforeMismatch) {
		t.Fatal("checksum failure replaced the existing Luna binary")
	}

	for _, dir := range []string{installDir, configDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".tmp.") {
				t.Fatalf("installer left temporary file behind after failure: %s", filepath.Join(dir, entry.Name()))
			}
		}
	}
}
