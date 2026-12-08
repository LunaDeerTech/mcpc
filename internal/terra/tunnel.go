package terra

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/agent"
	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultTunnelTTL = time.Hour
	maxTunnelTTL     = 24 * time.Hour
)

type createTunnelArgs struct {
	MountID          string `json:"mount_id" jsonschema:"stable mount UUID"`
	ProcessID        string `json:"process_id" jsonschema:"managed process UUID"`
	ExpiresInSeconds int    `json:"expires_in_seconds,omitempty" jsonschema:"optional lifetime in seconds; default 3600, maximum 86400"`
}

type closeTunnelArgs struct {
	TunnelID string `json:"tunnel_id" jsonschema:"tunnel UUID returned by create_tunnel"`
}

type listTunnelArgs struct {
	MountID string `json:"mount_id,omitempty" jsonschema:"optional stable mount UUID filter"`
}

func tunnelAnnotations(readOnly, destructive bool) *mcp.ToolAnnotations {
	open := true
	return &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: &destructive, OpenWorldHint: &open}
}

func (s *Server) createTunnel(ctx context.Context, claims *auth.Claims, projectID string, in createTunnelArgs) (any, error) {
	if claims == nil || !claims.Scopes["tunnels.manage"] {
		return nil, codedError{"PERMISSION_DENIED", "OAuth token does not grant tunnels.manage"}
	}
	if in.ExpiresInSeconds < 0 || in.ExpiresInSeconds > int(maxTunnelTTL/time.Second) {
		return nil, codedError{"INVALID_REQUEST", "expires_in_seconds must be between 1 and 86400 when setting a lifetime"}
	}
	mount, err := s.store.GetMountContext(ctx, in.MountID)
	if err != nil || mount.ProjectID != projectID || !mount.CanTunnel {
		return nil, codedError{"PERMISSION_DENIED", "mount tunnel permission is disabled"}
	}
	hello, online := s.broker.Status(mount.LunaID)
	if !online {
		return nil, codedError{"LUNA_OFFLINE", "Luna is offline"}
	}
	if !slices.Contains(hello.Capabilities, "tunnel_proxy") {
		return nil, codedError{"LUNA_UPGRADE_REQUIRED", "connected Luna does not support tunnel_proxy"}
	}
	out, err := s.call(ctx, claims, projectID, mount.ID, "resolve_tunnel_target", "tunnels.manage", protocol.ProcessOutputRequest{ProcessID: in.ProcessID})
	if err != nil {
		return nil, err
	}
	value, ok := out.(map[string]any)
	if !ok {
		return nil, codedError{"OPERATION_FAILED", "invalid tunnel target response"}
	}
	portFloat, ok := value["port"].(float64)
	if !ok || portFloat <= 0 || portFloat > 65535 {
		return nil, codedError{"OPERATION_FAILED", "invalid managed process port"}
	}
	ttl := defaultTunnelTTL
	if in.ExpiresInSeconds != 0 {
		ttl = time.Duration(in.ExpiresInSeconds) * time.Second
	}
	t, err := s.store.CreateTunnelContext(ctx, projectID, mount.ID, mount.LunaID, in.ProcessID, int(portFloat), time.Now().UTC().Add(ttl))
	if err != nil {
		return nil, err
	}
	return s.tunnelView(t), nil
}

func (s *Server) listTunnels(ctx context.Context, claims *auth.Claims, projectID string, in listTunnelArgs) (any, error) {
	if claims == nil || !claims.Scopes["tunnels.manage"] {
		return nil, codedError{"PERMISSION_DENIED", "OAuth token does not grant tunnels.manage"}
	}
	items, err := s.store.ListTunnelsContext(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for i := range items {
		if in.MountID != "" && items[i].MountID != in.MountID {
			continue
		}
		out = append(out, s.tunnelView(&items[i]))
	}
	return map[string]any{"project_id": projectID, "tunnels": out}, nil
}

func (s *Server) closeTunnel(ctx context.Context, claims *auth.Claims, projectID, tunnelID string) (any, error) {
	if claims == nil || !claims.Scopes["tunnels.manage"] {
		return nil, codedError{"PERMISSION_DENIED", "OAuth token does not grant tunnels.manage"}
	}
	t, err := s.store.GetTunnelContext(ctx, tunnelID)
	if err != nil || t.ProjectID != projectID {
		return nil, codedError{"NOT_FOUND", "tunnel not found"}
	}
	if err := s.store.CloseTunnelContext(ctx, tunnelID); err != nil {
		return nil, err
	}
	return map[string]any{"tunnel_id": tunnelID, "closed": true}, nil
}

func (s *Server) tunnelView(t *store.Tunnel) map[string]any {
	active := t.Active(time.Now().UTC())
	status := "closed"
	if active {
		status = "offline"
		if s.broker.Online(t.LunaID) {
			status = "active"
		}
	} else if t.ClosedAt == nil && !t.ExpiresAt.After(time.Now().UTC()) {
		status = "expired"
	}
	return map[string]any{
		"tunnel_id":        t.ID,
		"url":              s.cfg.PublicURL + "/tunnel/" + t.Secret + "/",
		"project_id":       t.ProjectID,
		"mount_id":         t.MountID,
		"luna_id":          t.LunaID,
		"process_id":       t.ProcessID,
		"port":             t.TargetPort,
		"created_at":       t.CreatedAt,
		"expires_at":       t.ExpiresAt,
		"closed_at":        t.ClosedAt,
		"last_accessed_at": t.LastAccessedAt,
		"request_count":    t.RequestCount,
		"status":           status,
	}
}

func (s *Server) agentTunnelStream(w http.ResponseWriter, r *http.Request) {
	if err := s.broker.ServeTunnelStream(w, r); err != nil {
		if !errors.Is(err, agent.ErrUnauthorized) {
			auth.JSON(w, http.StatusBadGateway, map[string]string{"error": "tunnel_stream_failed"})
			return
		}
		auth.JSON(w, http.StatusUnauthorized, map[string]string{"error": "tunnel_stream_denied"})
	}
}

func stripTerraCookie(header string) string {
	if header == "" {
		return ""
	}
	parts := strings.Split(header, ";")
	out := parts[:0]
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || strings.HasPrefix(part, auth.SessionCookie+"=") {
			continue
		}
		out = append(out, part)
	}
	return strings.Join(out, "; ")
}

func (s *Server) tunnelProxy(w http.ResponseWriter, r *http.Request) {
	secret := chi.URLParam(r, "secret")
	t, err := s.store.GetTunnelBySecret(secret)
	if err != nil || !t.Active(time.Now().UTC()) {
		http.NotFound(w, r)
		return
	}
	if !s.broker.Online(t.LunaID) {
		http.Error(w, "tunnel target unavailable", http.StatusServiceUnavailable)
		return
	}
	if !s.broker.HasCapability(t.LunaID, "tunnel_proxy") {
		http.Error(w, "tunnel target unavailable", http.StatusServiceUnavailable)
		return
	}
	prefix := "/tunnel/" + secret
	if r.URL.Path == prefix {
		http.Redirect(w, r, prefix+"/", http.StatusPermanentRedirect)
		return
	}
	w.Header().Del("Content-Security-Policy")
	w.Header().Set("Referrer-Policy", "no-referrer")
	_ = s.store.TouchTunnel(t.ID)
	transport := &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: false,
		// This transport belongs to one proxy request, so no later request
		// can reuse its idle connection. Keeping it alive leaks the upstream
		// WebSocket stream and its buffers/goroutines after every response.
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return s.broker.OpenTunnelStream(ctx, t.LunaID, protocol.TunnelOpen{ProjectID: t.ProjectID, MountID: t.MountID, ProcessID: t.ProcessID})
		},
	}
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Director: func(req *http.Request) {
			req.URL.Scheme = "http"
			req.URL.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(t.TargetPort))
			req.Host = req.URL.Host
			trimmed := strings.TrimPrefix(req.URL.Path, prefix)
			if trimmed == "" {
				trimmed = "/"
			}
			req.URL.Path = trimmed
			req.URL.RawPath = ""
			req.Header.Del(auth.CSRFHeader)
			cookie := stripTerraCookie(req.Header.Get("Cookie"))
			if cookie == "" {
				req.Header.Del("Cookie")
			} else {
				req.Header.Set("Cookie", cookie)
			}
			for _, key := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Prefix"} {
				req.Header.Del(key)
			}
			req.Header.Set("X-Forwarded-Host", r.Host)
			proto := "http"
			if publicURL, err := url.Parse(s.cfg.PublicURL); err == nil && (publicURL.Scheme == "http" || publicURL.Scheme == "https") {
				proto = publicURL.Scheme
			}
			req.Header.Set("X-Forwarded-Proto", proto)
			req.Header.Set("X-Forwarded-Prefix", prefix)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Content-Security-Policy")
			resp.Header.Set("Referrer-Policy", "no-referrer")
			if loc := resp.Header.Get("Location"); strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//") {
				resp.Header.Set("Location", prefix+loc)
			} else if loc != "" {
				if u, err := url.Parse(loc); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
					u.Scheme = ""
					u.Host = ""
					u.Path = prefix + "/" + strings.TrimPrefix(u.Path, "/")
					resp.Header.Set("Location", u.String())
				}
			}
			cookies := resp.Cookies()
			if len(cookies) > 0 {
				resp.Header.Del("Set-Cookie")
				for _, c := range cookies {
					if strings.HasPrefix(c.Name, "__Host-") {
						continue
					}
					c.Domain = ""
					if c.Path == "" || c.Path == "/" {
						c.Path = prefix + "/"
					}
					resp.Header.Add("Set-Cookie", c.String())
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, agent.ErrTunnelTargetGone):
				_ = s.store.CloseTunnelsForProcess(t.ProjectID, t.MountID, t.ProcessID)
				http.Error(w, "tunnel target process has exited", http.StatusGone)
				return
			case errors.Is(err, agent.ErrOffline):
				status = http.StatusServiceUnavailable
			case errors.Is(err, context.DeadlineExceeded):
				status = http.StatusGatewayTimeout
			}
			http.Error(w, "tunnel upstream unavailable", status)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (s *Server) listProjectTunnels(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "project_id")
	if _, err := s.store.GetProject(projectID); err != nil {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "project not found"})
		return
	}
	page, err := auditQueryInt(r.URL.Query().Get("page"), 1)
	if err != nil {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "page must be a positive integer"})
		return
	}
	pageData, err := s.store.ListTunnelsPage(projectID, page)
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(pageData.Items))
	for i := range pageData.Items {
		out = append(out, s.tunnelView(&pageData.Items[i]))
	}
	auth.JSON(w, http.StatusOK, map[string]any{
		"items":     out,
		"page":      pageData.Page,
		"page_size": pageData.PageSize,
		"total":     pageData.Total,
		"has_next":  pageData.HasNext,
	})
}

func (s *Server) closeProjectTunnel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID, tunnelID := chi.URLParam(r, "project_id"), chi.URLParam(r, "tunnel_id")
	t, err := s.store.GetTunnelContext(ctx, tunnelID)
	if err != nil || t.ProjectID != projectID {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "tunnel not found"})
		return
	}
	if err := s.store.CloseTunnelContext(ctx, tunnelID); err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"closed": true})
}

func (s *Server) deleteProjectTunnel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	projectID, tunnelID := chi.URLParam(r, "project_id"), chi.URLParam(r, "tunnel_id")
	tunnel, err := s.store.GetTunnelContext(ctx, tunnelID)
	if err != nil || tunnel.ProjectID != projectID {
		auth.JSON(w, http.StatusNotFound, map[string]string{"error": "tunnel not found"})
		return
	}
	if err := s.store.DeleteTunnel(tunnelID); err != nil {
		if errors.Is(err, store.ErrTunnelActive) {
			auth.JSON(w, http.StatusConflict, map[string]string{"error": "tunnel must be closed or expired before deleting"})
			return
		}
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	auth.JSON(w, http.StatusOK, map[string]bool{"deleted": true})
}
