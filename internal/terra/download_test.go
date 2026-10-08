package terra

import (
	"github.com/go-chi/chi/v5"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsLunaDownloads(t *testing.T) {
	dir := t.TempDir()
	server := &Server{cfg: Config{LunaArtifactsDir: dir}}
	// Exercise the public route so parameter validation is included.
	for _, arch := range []string{"amd64", "arm64"} {
		name := "mcpc-luna-windows-" + arch + ".exe"
		if err := os.WriteFile(filepath.Join(dir, name), []byte("windows binary"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	router := chi.NewRouter()
	router.Get("/downloads/luna/{os}/{arch}", server.downloadLuna)
	for _, target := range []string{"windows/amd64", "windows/arm64", "windows/386", "plan9/amd64"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/downloads/luna/"+target, nil))
		if target == "windows/amd64" || target == "windows/arm64" {
			if response.Code != http.StatusOK || response.Body.String() != "windows binary" || response.Header().Get("Content-Disposition") != `attachment; filename="mcpc-luna.exe"` {
				t.Fatalf("download %s: %d %s", target, response.Code, response.Body.String())
			}
		} else if response.Code != http.StatusNotFound {
			t.Fatalf("unsupported target %s: %d", target, response.Code)
		}
	}
}

func TestPowerShellInstallerURLQuoting(t *testing.T) {
	server := &Server{cfg: Config{PublicURL: "https://terra.test/a'b"}}
	response := httptest.NewRecorder()
	server.installPowerShellScript(response, httptest.NewRequest(http.MethodGet, "/install.ps1", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "[string]$Terra = 'https://terra.test/a''b'") || strings.Contains(response.Body.String(), "__MCPC_PUBLIC_URL__") {
		t.Fatalf("PowerShell script response: %d", response.Code)
	}
	command := windowsInstallCommand(server.cfg.PublicURL, "token'value")
	if !strings.Contains(command, "a''b/install.ps1") || !strings.HasSuffix(command, "-Token 'token''value'") {
		t.Fatalf("unsafe command: %s", command)
	}
	if platformUpdateCommand("https://terra.test", "windows") != windowsInstallCommand("https://terra.test", "") {
		t.Fatal("Windows update did not use PowerShell")
	}
}

func TestPowerShellInstallerEnablesTLSBeforeDownload(t *testing.T) {
	const bootstrap = "[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12; "
	for _, token := range []string{"", "enrollment-token"} {
		command := windowsInstallCommand("https://terra.test/", token)
		if !strings.HasPrefix(command, bootstrap+"& ([scriptblock]::Create((Invoke-RestMethod 'https://terra.test/install.ps1')))") {
			t.Fatalf("installer must enable TLS 1.2 before its initial request: %s", command)
		}
	}
}
