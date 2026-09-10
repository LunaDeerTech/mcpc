package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	cimdRequestTimeout = 2 * time.Second
	cimdMaxBodyBytes   = 64 << 10
	cimdDefaultTTL     = 5 * time.Minute
	cimdMaxTTL         = 10 * time.Minute
	cimdCacheEntries   = 256

	// ChatGPT's production public client is stable and its callback is fixed
	// for authorization servers that return RFC 9207 issuer identification.
	// Keep this exact client pre-registered so a Terra deployment that cannot
	// make outbound requests to chatgpt.com can still complete the standard
	// public-client + PKCE flow. Arbitrary ChatGPT URL prefixes are never
	// trusted by this path.
	chatGPTClientID    = "https://chatgpt.com/oauth/client.json"
	chatGPTRedirectURI = "https://chatgpt.com/connector_platform_oauth_redirect"
)

type cimdCacheEntry struct {
	metadata  clientMetadata
	expiresAt time.Time
}

type cimdFetchResult struct {
	metadata clientMetadata
	ttl      time.Duration
}

func (a *Service) loadCIMD(ctx context.Context, clientID string) (clientMetadata, error) {
	if _, err := parseCIMDURL(clientID); err != nil {
		return clientMetadata{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_url_invalid", "invalid client metadata")
	}
	if metadata, ok := preRegisteredChatGPTMetadata(clientID); ok {
		return metadata, nil
	}

	now := time.Now()
	a.clientMetadataMu.Lock()
	entry, ok := a.clientMetadataCache[clientID]
	if ok && entry.expiresAt.After(now) {
		a.clientMetadataMu.Unlock()
		return entry.metadata, nil
	}
	if ok {
		delete(a.clientMetadataCache, clientID)
	}
	a.clientMetadataMu.Unlock()

	fetch := a.cimdFetch
	if fetch == nil {
		fetch = a.fetchCIMDDocument
	}
	result, err := fetch(ctx, clientID)
	if err != nil {
		if _, ok := err.(*oauthError); ok {
			return clientMetadata{}, err
		}
		return clientMetadata{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_fetch_failed", "invalid client metadata")
	}
	if result.metadata.ClientID != clientID {
		return clientMetadata{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_client_id_mismatch", "invalid client metadata")
	}
	if err := normalizeCIMDMetadata(&result.metadata, true); err != nil {
		return clientMetadata{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_invalid", "invalid client metadata")
	}
	if result.ttl > 0 {
		if result.ttl > cimdMaxTTL {
			result.ttl = cimdMaxTTL
		}
		a.clientMetadataMu.Lock()
		a.evictExpiredCIMDLocked(now)
		if len(a.clientMetadataCache) >= cimdCacheEntries {
			// The cache is deliberately small. Removing the entry with the
			// earliest expiry keeps a burst of unique client IDs from growing
			// memory without making the cache a security boundary.
			var oldestID string
			var oldest time.Time
			for id, cached := range a.clientMetadataCache {
				if oldestID == "" || cached.expiresAt.Before(oldest) {
					oldestID, oldest = id, cached.expiresAt
				}
			}
			if oldestID != "" {
				delete(a.clientMetadataCache, oldestID)
			}
		}
		a.clientMetadataCache[clientID] = cimdCacheEntry{metadata: result.metadata, expiresAt: now.Add(result.ttl)}
		a.clientMetadataMu.Unlock()
	}
	return result.metadata, nil
}

func preRegisteredChatGPTMetadata(clientID string) (clientMetadata, bool) {
	if clientID != chatGPTClientID {
		return clientMetadata{}, false
	}
	return clientMetadata{
		ClientID:                          clientID,
		ClientName:                        "ChatGPT",
		RedirectURIs:                      []string{chatGPTRedirectURI},
		GrantTypes:                        []string{"authorization_code", "refresh_token"},
		ResponseTypes:                     []string{"code"},
		TokenEndpointAuthMethod:           "none",
		TokenEndpointAuthMethodsSupported: []string{"none", "private_key_jwt"},
	}, true
}

func (a *Service) evictExpiredCIMDLocked(now time.Time) {
	for id, entry := range a.clientMetadataCache {
		if !entry.expiresAt.After(now) {
			delete(a.clientMetadataCache, id)
		}
	}
}

func parseCIMDURL(clientID string) (*url.URL, error) {
	u, err := url.Parse(clientID)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.Fragment != "" || u.Hostname() == "" {
		return nil, errors.New("client metadata URL must be HTTPS")
	}
	return u, nil
}

func (a *Service) fetchCIMDDocument(parent context.Context, clientID string) (cimdFetchResult, error) {
	u, err := parseCIMDURL(clientID)
	if err != nil {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_url_invalid", "invalid client metadata")
	}
	ctx, cancel := context.WithTimeout(parent, cimdRequestTimeout)
	defer cancel()
	hostValidator := a.cimdHostValidator
	if hostValidator == nil {
		hostValidator = validatePublicHost
	}
	if err := hostValidator(ctx, u.Hostname()); err != nil {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_ssrf_blocked", "invalid client metadata")
	}

	client := a.cimdHTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: cimdRequestTimeout,
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           safeDialContext,
				TLSHandshakeTimeout:   cimdRequestTimeout,
				ResponseHeaderTimeout: cimdRequestTimeout,
				ExpectContinueTimeout: time.Second,
				IdleConnTimeout:       time.Minute,
			},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				target, parseErr := parseCIMDURL(req.URL.String())
				if parseErr != nil {
					return parseErr
				}
				if len(via) > 0 && !sameOrigin(via[0].URL, target) {
					return errors.New("cross-origin client metadata redirect")
				}
				return hostValidator(req.Context(), target.Hostname())
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_url_invalid", "invalid client metadata")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MCPC-OAuth-CIMD/1.0")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_fetch_timeout", "invalid client metadata")
		}
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_fetch_failed", "invalid client metadata")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_fetch_failed", "invalid client metadata")
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_content_type_invalid", "invalid client metadata")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cimdMaxBodyBytes+1))
	if err != nil {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_fetch_failed", "invalid client metadata")
	}
	if len(body) > cimdMaxBodyBytes {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_too_large", "invalid client metadata")
	}
	var metadata clientMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_invalid", "invalid client metadata")
	}
	if metadata.ClientID != clientID {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_client_id_mismatch", "invalid client metadata")
	}
	if err := normalizeCIMDMetadata(&metadata, true); err != nil {
		return cimdFetchResult{}, newOAuthError(http.StatusBadRequest, "invalid_client", "client_metadata_invalid", "invalid client metadata")
	}
	return cimdFetchResult{metadata: metadata, ttl: cimdCacheTTL(resp.Header)}, nil
}

func cimdRedirectPolicy(req *http.Request, via []*http.Request) error {
	target, err := parseCIMDURL(req.URL.String())
	if err != nil {
		return err
	}
	if len(via) > 0 && !sameOrigin(via[0].URL, target) {
		return errors.New("cross-origin client metadata redirect")
	}
	return validatePublicHost(req.Context(), target.Hostname())
}

func cimdCacheTTL(header http.Header) time.Duration {
	cacheControl := strings.ToLower(header.Get("Cache-Control"))
	if strings.Contains(cacheControl, "no-store") || strings.Contains(cacheControl, "no-cache") || strings.EqualFold(header.Get("Pragma"), "no-cache") {
		return 0
	}
	for _, directive := range strings.Split(cacheControl, ",") {
		parts := strings.SplitN(strings.TrimSpace(directive), "=", 2)
		if len(parts) == 2 && parts[0] == "max-age" {
			seconds, err := strconv.ParseInt(strings.Trim(parts[1], " \""), 10, 64)
			if err == nil && seconds > 0 {
				ttl := time.Duration(seconds) * time.Second
				if ttl > cimdMaxTTL {
					ttl = cimdMaxTTL
				}
				return ttl
			}
			return 0
		}
	}
	return cimdDefaultTTL
}

func sameOrigin(left, right *url.URL) bool {
	return strings.EqualFold(left.Scheme, right.Scheme) && strings.EqualFold(left.Host, right.Host)
}

func validatePublicHost(ctx context.Context, host string) error {
	normalizedHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if normalizedHost == "" {
		return errors.New("empty host")
	}
	if normalizedHost == "localhost" || strings.HasSuffix(normalizedHost, ".localhost") {
		return errors.New("localhost is not allowed")
	}
	if ip := net.ParseIP(normalizedHost); ip != nil {
		if !isPublicIP(ip) {
			return errors.New("private or reserved address")
		}
		return nil
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, normalizedHost)
	if err != nil || len(addresses) == 0 {
		if err == nil {
			err = errors.New("host did not resolve")
		}
		return err
	}
	for _, address := range addresses {
		if !isPublicIP(address.IP) {
			return errors.New("private or reserved address")
		}
	}
	return nil
}

func safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{}
	var lastErr error
	for _, address := range addresses {
		if !isPublicIP(address.IP) {
			lastErr = errors.New("private or reserved address")
			continue
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(address.IP.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("unable to connect to %s", host)
	}
	return nil, lastErr
}

var blockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func isPublicIP(raw net.IP) bool {
	address, err := netip.ParseAddr(raw.String())
	if err != nil {
		return false
	}
	address = address.Unmap()
	if !address.IsValid() || !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedIPPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}
