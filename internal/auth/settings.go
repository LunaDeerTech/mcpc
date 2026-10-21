package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/LunaDeerTech/mcpc/internal/store"
)

var ErrInvalidOAuthSettings = errors.New("白名单配置无效")

const maxOAuthAllowlistEntries = 100

// OAuthSettings returns a snapshot independent of the client metadata cache.
// Readers never contend for SQLite's sole connection on MCP requests.
func (a *Service) OAuthSettings(ctx context.Context) (store.OAuthSettings, error) {
	if err := ctx.Err(); err != nil {
		return store.OAuthSettings{}, err
	}
	a.oauthSettingsMu.RLock()
	defer a.oauthSettingsMu.RUnlock()
	return store.OAuthSettings{AllowedHosts: append([]string{}, a.oauthSettings.AllowedHosts...)}, nil
}

func (a *Service) UpdateOAuthSettings(ctx context.Context, settings store.OAuthSettings) (store.OAuthSettings, error) {
	normalized, err := normalizeOAuthSettings(settings)
	if err != nil {
		return store.OAuthSettings{}, err
	}
	// Serialize persistence and publication so concurrent saves cannot publish
	// their in-memory snapshots in a different order from database writes.
	a.oauthSettingsSaveMu.Lock()
	defer a.oauthSettingsSaveMu.Unlock()
	if err := a.Store.SetOAuthSettings(ctx, normalized); err != nil {
		return store.OAuthSettings{}, err
	}
	a.oauthSettingsMu.Lock()
	a.oauthSettings = store.OAuthSettings{AllowedHosts: append([]string{}, normalized.AllowedHosts...)}
	a.oauthSettingsMu.Unlock()
	return normalized, nil
}

func normalizeOAuthSettings(settings store.OAuthSettings) (store.OAuthSettings, error) {
	if len(settings.AllowedHosts) > maxOAuthAllowlistEntries {
		return store.OAuthSettings{}, fmt.Errorf("%w：最多允许 %d 条规则", ErrInvalidOAuthSettings, maxOAuthAllowlistEntries)
	}
	result := store.OAuthSettings{AllowedHosts: []string{}}
	seen := make(map[string]bool)
	for _, raw := range settings.AllowedHosts {
		host, err := normalizeHostPattern(raw)
		if err != nil {
			return store.OAuthSettings{}, fmt.Errorf("%w：%q 不是有效的域名、IP 或子域通配规则，请勿填写协议、端口或路径", ErrInvalidOAuthSettings, raw)
		}
		if !seen[host] {
			result.AllowedHosts = append(result.AllowedHosts, host)
			seen[host] = true
		}
	}
	return result, nil
}

// Host patterns are exact DNS names/IP addresses or a leading wildcard for
// subdomains. A wildcard never includes the parent domain itself.
func normalizeHostPattern(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(raw))
	if host == "" || len(host) > 253 {
		return "", ErrInvalidOAuthSettings
	}
	wildcard := strings.HasPrefix(host, "*.")
	name := strings.TrimPrefix(host, "*.")
	if ip, err := netip.ParseAddr(name); err == nil {
		if wildcard || ip.Zone() != "" {
			return "", ErrInvalidOAuthSettings
		}
		return ip.String(), nil
	}
	if wildcard && !strings.Contains(name, ".") {
		return "", ErrInvalidOAuthSettings
	}
	for _, label := range strings.Split(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrInvalidOAuthSettings
		}
		for _, ch := range label {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
				return "", ErrInvalidOAuthSettings
			}
		}
	}
	return host, nil
}

func hostMatchesPattern(host, pattern string) bool {
	if strings.HasPrefix(pattern, "*.") {
		return strings.HasSuffix(host, pattern[1:]) && host != pattern[2:]
	}
	return host == pattern
}

func loopbackCallbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// validRedirects checks URI syntax and transport requirements only. Policy is
// checked separately at registration and for the actual authorization callback.
func validRedirects(redirects []string) bool {
	for _, raw := range redirects {
		if _, err := parseRedirect(raw); err != nil {
			return false
		}
	}
	return true
}

func parseRedirect(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(raw, "#") || u.Opaque != "" {
		return nil, ErrInvalidOAuthSettings
	}
	host, err := normalizeHostPattern(u.Hostname())
	if err != nil || strings.Contains(host, "*") || strings.HasSuffix(u.Host, ":") || !validOriginPort(u.Port()) {
		return nil, ErrInvalidOAuthSettings
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopbackCallbackHost(host)) {
		return nil, ErrInvalidOAuthSettings
	}
	return u, nil
}

func redirectAllowed(raw string, hosts []string) bool {
	u, err := parseRedirect(raw)
	if err != nil {
		return false
	}
	host, _ := normalizeHostPattern(u.Hostname())
	for _, pattern := range hosts {
		if hostMatchesPattern(host, pattern) {
			return true
		}
	}
	return false
}

func (a *Service) checkRedirectPolicy(ctx context.Context, redirects []string) error {
	settings, err := a.OAuthSettings(ctx)
	if err != nil {
		return databaseOAuthError(ctx, err)
	}
	for _, redirect := range redirects {
		if !redirectAllowed(redirect, settings.AllowedHosts) {
			return newOAuthError(http.StatusBadRequest, "invalid_request", "redirect_uri_not_allowed", "callback host is not allowed")
		}
	}
	return nil
}

func validOriginPort(port string) bool {
	if port == "" {
		return true
	}
	number, err := strconv.Atoi(port)
	return err == nil && number > 0 && number <= 65535
}

// CORSOriginAllowed applies the same host and transport rules as callbacks,
// while requiring a serialized origin without a path, query, or fragment.
func CORSOriginAllowed(origin string, allowedHosts []string) bool {
	u, err := parseRedirect(origin)
	return err == nil && u.Path == "" && u.RawQuery == "" && !u.ForceQuery && redirectAllowed(origin, allowedHosts)
}
