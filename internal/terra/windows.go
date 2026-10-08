package terra

import (
	"net/http"
	"strings"
)

func powerShellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func (s *Server) installPowerShellScript(w http.ResponseWriter, _ *http.Request) {
	data, err := embeddedInstallScript.ReadFile("assets/install.ps1")
	if err != nil {
		http.Error(w, "installer unavailable", http.StatusInternalServerError)
		return
	}
	script := strings.ReplaceAll(string(data), "__MCPC_PUBLIC_URL__", powerShellQuote(s.cfg.PublicURL))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(script))
}

func windowsInstallCommand(publicURL, token string) string {
	// Windows PowerShell 5.1 can default to older TLS versions. Enable TLS 1.2
	// before fetching the installer; the installer's own setting is too late
	// for this first request.
	command := "[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12; & ([scriptblock]::Create((Invoke-RestMethod " + powerShellQuote(strings.TrimRight(publicURL, "/")+"/install.ps1") + ")))"
	if token != "" {
		command += " -Token " + powerShellQuote(token)
	}
	return command
}

func platformUpdateCommand(publicURL, goos string) string {
	if goos == "windows" {
		return windowsInstallCommand(publicURL, "")
	}
	return updateCommand(publicURL)
}
