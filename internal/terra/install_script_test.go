package terra

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInstallScriptLifecycleOutputAndSafety(t *testing.T) {
	data, err := embeddedInstallScript.ReadFile("assets/install.sh")
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdgConfig := filepath.Join(root, "xdg-config")
	binDir := filepath.Join(root, "fake-bin")
	installDir := filepath.Join(home, "Luna $5% \"bin\"")
	configDir := filepath.Join(xdgConfig, "mcpc-luna")
	artifactPath := filepath.Join(root, "artifact")
	manifestPath := filepath.Join(root, "SHA256SUMS")
	serviceLog := filepath.Join(root, "systemctl.log")
	statusCountFile := filepath.Join(root, "status-count")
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

	lingerMarker := filepath.Join(root, "linger")
	writeExecutable("loginctl", `#!/bin/sh
case "$1" in
  show-user)
    if test -f "$TEST_LINGER"; then echo yes; else echo no; fi ;;
  --no-ask-password)
    test "$2" = enable-linger && test "$3" = "$(id -u)" && test "$TEST_ALLOW_LINGER" = yes && touch "$TEST_LINGER" ;;
  *) exit 1 ;;
esac
`)
	allowLinger := "no"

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
  start)
    if [ "${TEST_START_FAIL:-0}" = "1" ]; then exit 1; fi
    ;;
  status)
    if [ "${TEST_START_FAIL:-0}" = "1" ]; then
      printf '{"running":false,"pid":0,"version":"VERSION"}\n'
    else
      count_file="${FAKE_STATUS_COUNT_FILE:-}"
      count=0
      if [ -n "$count_file" ] && [ -f "$count_file" ]; then count=$(cat "$count_file"); fi
      count=$((count + 1))
      if [ -n "$count_file" ]; then printf '%s\n' "$count" > "$count_file"; fi
      if [ "$count" -le "${TEST_STATUS_UNKNOWN_COUNT:-0}" ]; then
        printf '{"running":true,"pid":1,"version":""}\n'
      else
        printf '{"running":true,"pid":1,"version":"VERSION"}\n'
      fi
    fi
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
	statusUnknownCount := 0
	runInstaller := func(args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{installerPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"HOME="+home,
			"XDG_CONFIG_HOME="+xdgConfig,
			"MCPC_TERRA_URL=https://terra.test",
			"MCPC_LUNA_INSTALL_DIR="+installDir,
			"MCPC_LUNA_CONFIG_DIR="+configDir,
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TEST_ARTIFACT="+artifactPath,
			"TEST_MANIFEST="+manifestPath,
			"TEST_SYSTEMCTL_LOG="+serviceLog,
			"TEST_LINGER="+lingerMarker,
			"TEST_ALLOW_LINGER="+allowLinger,
			"FAKE_STATUS_COUNT_FILE="+statusCountFile,
			fmt.Sprintf("TEST_STATUS_UNKNOWN_COUNT=%d", statusUnknownCount),
		)
		if failDaemonReload {
			cmd.Env = append(cmd.Env, "TEST_SYSTEMCTL_FAIL_DAEMON=1", "TEST_START_FAIL=1")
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
		"enabled at user login. Pre-login startup could not be confirmed.",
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
	unit, err := os.ReadFile(filepath.Join(xdgConfig, "systemd", "user", "mcpc-luna.service"))
	if err != nil || !strings.Contains(string(unit), `Luna $5%% \"bin\"/mcpc-luna" run --config "`) {
		t.Fatalf("service command does not preserve special paths: %s, %v", unit, err)
	}
	allowLinger = "yes"
	upgradeOutput, err := runInstaller()
	if err != nil {
		t.Fatalf("upgrade failed: %v\n%s", err, upgradeOutput)
	}
	for _, required := range []string{
		"Upgrade: mcpc-luna 0.4.0 -> mcpc-luna 0.5.0",
		"enabled before login (systemd user lingering)",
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

	statusUnknownCount = 3
	if err := os.WriteFile(statusCountFile, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeArtifact("0.5.1")
	delayedOutput, err := runInstaller()
	if err != nil {
		t.Fatalf("systemd readiness race unexpectedly failed: %v\n%s", err, delayedOutput)
	}
	if !strings.Contains(delayedOutput, "Version: mcpc-luna 0.5.1") {
		t.Fatalf("delayed readiness output is missing the installed version:\n%s", delayedOutput)
	}
	statusUnknownCount = 0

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
		"The previous Luna installation was restored when possible.",
	} {
		if !strings.Contains(serviceFailureOutput, required) {
			t.Fatalf("systemd failure output is missing %q:\n%s", required, serviceFailureOutput)
		}
	}
	if strings.Contains(serviceFailureOutput, "Run manually with:") || strings.Contains(serviceFailureOutput, "Luna binary has been installed successfully:") {
		t.Fatalf("failed upgrade should not report an unverified binary as installed:\n%s", serviceFailureOutput)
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

func TestInstallScriptFallsBackWhenSystemdUserManagerIsUnavailable(t *testing.T) {
	data, err := embeddedInstallScript.ReadFile("assets/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdgConfig := filepath.Join(root, "xdg-config")
	binDir := filepath.Join(root, "fake-bin")
	installDir := filepath.Join(home, ".local", "bin")
	configDir := filepath.Join(xdgConfig, "mcpc-luna")
	artifactPath := filepath.Join(root, "artifact")
	manifestPath := filepath.Join(root, "SHA256SUMS")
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
	writeExecutable("uname", "#!/bin/sh\ncase \"$1\" in\n  -s) echo Linux ;;\n  -m) echo x86_64 ;;\n  *) exit 1 ;;\nesac\n")
	writeExecutable("curl", "#!/bin/sh\nout=\"\"\nurl=\"\"\nwhile [ \"$#\" -gt 0 ]; do\n  case \"$1\" in\n    -o) out=$2; shift 2 ;;\n    -*) shift ;;\n    *) url=$1; shift ;;\n  esac\ndone\ncase \"$url\" in\n  */manifest) cp \"$TEST_MANIFEST\" \"$out\" ;;\n  *) cp \"$TEST_ARTIFACT\" \"$out\" ;;\nesac\n")
	writeExecutable("systemctl", "#!/bin/sh\ncase \"$*\" in\n  \"--user show-environment\") [ \"${TEST_SYSTEMD_MANAGER:-0}\" = \"1\" ] || exit 1 ;;\n  \"--user daemon-reload\") [ \"${TEST_SYSTEMD_FAIL_DAEMON:-0}\" = \"1\" ] && exit 1 ;;\nesac\nexit 0\n")
	artifact := "#!/bin/sh\ncommand_name=\"$1\"\nconfig=\"$FAKE_CONFIG\"\ncase \"$command_name\" in\n  version) echo \"mcpc-luna 0.8.0\" ;;\n  enroll) mkdir -p \"$(dirname \"$config\")\"; printf '{\"luna_id\":\"fallback-luna\",\"terra_url\":\"https://terra.test\",\"private_key\":\"test\"}\\n' > \"$config\" ;;\n  start) printf '%s\\n' started > \"$config.started\" ;;\n  status) if [ -f \"$config.started\" ]; then printf '{\"running\":true,\"pid\":1,\"version\":\"0.8.0\"}\\n'; else printf '{\"running\":false,\"pid\":0,\"version\":\"0.8.0\"}\\n'; fi ;;\n  stop) rm -f \"$config.started\" ;;\nesac\n"
	if err := os.WriteFile(artifactPath, []byte(artifact), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(artifact))
	if err := os.WriteFile(manifestPath, []byte(hex.EncodeToString(sum[:])+"  mcpc-luna-linux-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	canonicalConfigDir, err := filepath.EvalSymlinks(configDir)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(root, "mcpc-luna-legacy")
	if err := os.WriteFile(legacyPath, []byte("#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile :; do sleep 0.1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacyProcess := exec.Command(legacyPath, "run", "--config", filepath.Join(canonicalConfigDir, "config.json"))
	if err := legacyProcess.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = legacyProcess.Process.Kill()
		_ = legacyProcess.Wait()
	})
	runInstaller := func(args []string, extraEnv ...string) (string, error) {
		cmd := exec.Command("sh", append([]string{installerPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"HOME="+home,
			"XDG_CONFIG_HOME="+xdgConfig,
			"MCPC_TERRA_URL=https://terra.test",
			"MCPC_LUNA_INSTALL_DIR="+installDir,
			"MCPC_LUNA_CONFIG_DIR="+configDir,
			"FAKE_CONFIG="+filepath.Join(configDir, "config.json"),
			"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TEST_ARTIFACT="+artifactPath,
			"TEST_MANIFEST="+manifestPath,
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
	output, err := runInstaller([]string{"--token", "fallback-token"})
	if err != nil {
		t.Fatalf("fallback install failed: %v\n%s", err, output)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- legacyProcess.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("legacy Luna process was not stopped by the installer")
	}
	if !strings.Contains(string(output), "Service mode: background") || !strings.Contains(string(output), "mcpc-luna background (running)") || !strings.Contains(string(output), "Boot startup: not configured.") {
		t.Fatalf("fallback mode was not reported:\n%s", output)
	}
	if _, err := os.Stat(filepath.Join(configDir, "config.json.started")); err != nil {
		t.Fatalf("background controller was not started: %v", err)
	}
	operationOutput, err := runInstaller(nil, "TEST_SYSTEMD_MANAGER=1", "TEST_SYSTEMD_FAIL_DAEMON=1")
	if err != nil {
		t.Fatalf("fallback after systemd operation failure failed: %v\n%s", err, operationOutput)
	}
	if !strings.Contains(operationOutput, "falling back to a managed background process") || !strings.Contains(operationOutput, "Service: mcpc-luna background (running)") {
		t.Fatalf("systemd operation fallback was not reported:\n%s", operationOutput)
	}
}
