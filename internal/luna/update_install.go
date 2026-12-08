package luna

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/terra/assets"
)

const maxLunaUpdateBytes = 128 << 20

func updateArtifactURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid configured Terra update address")
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback())) {
		return "", errors.New("panel updates require HTTPS or a loopback HTTP Terra address")
	}
	return u.JoinPath("downloads", "luna", runtime.GOOS, runtime.GOARCH).String(), nil
}

type lunaUpdateLayout struct {
	source string
	config string
	binary string
	mode   string
}

// Used both for the advertised capability and at the point of installation.
func lunaUpdateEligibility(ctx context.Context, configPath, terraURL string) error {
	_, err := installedLunaUpdateLayout(ctx, configPath, terraURL)
	return err
}

func installedLunaUpdateLayout(ctx context.Context, configPath, terraURL string) (lunaUpdateLayout, error) {
	var layout lunaUpdateLayout
	source, err := updateArtifactURL(terraURL)
	if err != nil {
		return layout, err
	}
	config, err := normalizeConfigPath(configPath)
	if err != nil {
		return layout, err
	}
	binary, err := os.Executable()
	if err != nil {
		return layout, err
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return layout, err
	}
	name := "mcpc-luna"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if !strings.EqualFold(filepath.Base(binary), name) {
		return layout, errors.New("panel updates require Luna running from its installed mcpc-luna executable; use the manual installer")
	}
	if info, err := os.Stat(config); err != nil || !info.Mode().IsRegular() {
		return layout, errors.New("installed Luna configuration file is missing")
	}
	if raw, err := os.ReadFile(config); err != nil {
		return layout, err
	} else {
		var saved Config
		if err := json.Unmarshal(raw, &saved); err != nil || strings.TrimRight(saved.TerraURL, "/") != strings.TrimRight(terraURL, "/") {
			return layout, errors.New("panel update cannot preserve a temporary Terra URL override; use the manual installer")
		}
	}

	mode, err := lunaInstallerMode(ctx, config)
	if err != nil {
		return layout, err
	}
	return lunaUpdateLayout{source: source, config: config, binary: binary, mode: mode}, nil
}

// A remote request selects only a published digest and version. The source,
// destination and service identity all come from the local running installation.
func launchLunaUpdate(ctx context.Context, configPath, terraURL string, req protocol.LunaUpdateRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	layout, err := installedLunaUpdateLayout(ctx, configPath, terraURL)
	if err != nil {
		return err
	}
	config, binary := layout.config, layout.binary

	dir := filepath.Dir(config)
	lock := filepath.Join(dir, "install.lock")
	if err := os.Mkdir(lock, 0700); err != nil {
		return fmt.Errorf("cannot acquire Luna installer lock: %w", err)
	}
	owner := filepath.Join(lock, "owner")
	launched := false
	defer func() {
		if !launched {
			_ = os.Remove(owner)
			_ = os.Remove(lock)
		}
	}()
	if err := os.WriteFile(owner, []byte(req.ID), 0600); err != nil {
		return err
	}
	stage := filepath.Join(filepath.Dir(binary), ".mcpc-update-"+req.ID)
	if err := os.Mkdir(stage, 0700); err != nil {
		return fmt.Errorf("cannot stage update beside installed Luna: %w", err)
	}
	defer func() {
		if !launched {
			_ = os.RemoveAll(stage)
		}
	}()
	candidate := filepath.Join(stage, filepath.Base(binary))
	if err := fetchLunaUpdate(ctx, layout.source, candidate, req.SHA256); err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	version, err := exec.CommandContext(check, candidate, "version").Output()
	if err != nil || strings.TrimSpace(string(version)) != "mcpc-luna "+req.Version {
		return errors.New("verified Luna artifact did not report the requested version")
	}
	script, content := "install.sh", assets.UnixInstaller
	if runtime.GOOS == "windows" {
		script = "install.ps1"
		content = strings.ReplaceAll(assets.WindowsInstaller, "__MCPC_PUBLIC_URL__", "''")
	}
	script = filepath.Join(stage, script)
	if err := os.WriteFile(script, []byte(content), 0600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := startLunaInstaller(ctx, script, binary, config, layout.mode, req); err != nil {
		return fmt.Errorf("starting Luna updater: %w", err)
	}
	launched = true // installer now owns stage and lock
	return nil
}

func fetchLunaUpdate(ctx context.Context, source, path, want string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return err
	}
	response, err := terraHTTPClient.Do(request)
	if err != nil {
		return fmt.Errorf("download Luna update: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Luna artifact download returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > maxLunaUpdateBytes {
		return errors.New("Luna artifact exceeds size limit")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(response.Body, maxLunaUpdateBytes+1))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if size == 0 || size > maxLunaUpdateBytes || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), want) {
		return errors.New("Luna artifact size or SHA-256 did not match the panel update")
	}
	return nil
}

// The detached installer writes its failure atomically, even after the old
// agent has stopped. Report only the short diagnostic, never installer output.
func readLunaUpdateFailure(configPath string) *protocol.LunaUpdateFailure {
	config, err := normalizeConfigPath(configPath)
	if err != nil {
		return nil
	}
	f, err := os.Open(config + ".update-failure")
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil || len(data) > 1024 {
		return nil
	}
	id, msg, ok := strings.Cut(strings.TrimSpace(string(data)), "\n")
	if !ok || strings.TrimSpace(msg) == "" {
		return nil
	}
	report := &protocol.LunaUpdateFailure{ID: strings.TrimSpace(id), Message: strings.TrimSpace(msg)}
	if !report.Valid() {
		return nil
	}
	return report
}
