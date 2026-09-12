package luna

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/coder/websocket"
)

const heartbeatInterval = 15 * time.Second

type Config struct {
	LunaID     string `json:"luna_id"`
	Name       string `json:"name"`
	TerraURL   string `json:"terra_url"`
	PrivateKey string `json:"private_key"`
	// Version is retained for compatibility with existing config files. The
	// running agent version comes from Client.Version so upgrades never report
	// a stale enrollment-time value.
	Version string `json:"version"`
}

type Client struct {
	ConfigPath string
	Config     Config
	Version    string
}

type enrollmentResponse struct {
	LunaID   string `json:"luna_id"`
	Name     string `json:"name"`
	TerraURL string `json:"terra_url"`
}

type challengeResponse struct {
	Nonce string `json:"nonce"`
}

var terraHTTPClient = &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}}

func DefaultConfigPath() string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(base, "mcpc-luna", "config.json")
}

func Load(configPath, runtimeVersion string) (*Client, error) {
	if configPath == "" {
		configPath = DefaultConfigPath()
	}
	runtimeVersion = strings.TrimSpace(runtimeVersion)
	if runtimeVersion == "" {
		return nil, errors.New("Luna runtime version is required")
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("decode Luna config: %w", err)
	}
	if cfg.LunaID == "" || cfg.TerraURL == "" || cfg.PrivateKey == "" {
		return nil, errors.New("Luna config is incomplete")
	}
	return &Client{ConfigPath: configPath, Config: cfg, Version: runtimeVersion}, nil
}

func Enroll(ctx context.Context, terraURL, token, configPath, runtimeVersion string) (*Client, error) {
	if strings.TrimSpace(terraURL) == "" || strings.TrimSpace(token) == "" {
		return nil, errors.New("terra URL and enrollment token are required")
	}
	runtimeVersion = strings.TrimSpace(runtimeVersion)
	if runtimeVersion == "" {
		return nil, errors.New("Luna runtime version is required")
	}
	if configPath == "" {
		configPath = DefaultConfigPath()
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	payload := map[string]string{
		"token":      token,
		"public_key": base64.RawURLEncoding.EncodeToString(private.Public().(ed25519.PublicKey)),
		"version":    runtimeVersion,
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
	}
	body, _ := json.Marshal(payload)
	endpoint := strings.TrimRight(terraURL, "/") + "/agent/v1/enroll"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := terraHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("enrollment failed (%s): %s", resp.Status, strings.TrimSpace(string(responseBody)))
	}
	var enrolled enrollmentResponse
	if err := json.Unmarshal(responseBody, &enrolled); err != nil {
		return nil, err
	}
	if enrolled.LunaID == "" || enrolled.TerraURL == "" {
		return nil, errors.New("terra returned an incomplete enrollment")
	}
	cfg := Config{LunaID: enrolled.LunaID, Name: enrolled.Name, TerraURL: strings.TrimRight(enrolled.TerraURL, "/"), PrivateKey: base64.RawURLEncoding.EncodeToString(private), Version: runtimeVersion}
	client := &Client{ConfigPath: configPath, Config: cfg, Version: runtimeVersion}
	if err := client.Save(); err != nil {
		return nil, err
	}
	return client, nil
}

func (c *Client) Save() error {
	if c.ConfigPath == "" {
		c.ConfigPath = DefaultConfigPath()
	}
	if err := os.MkdirAll(filepath.Dir(c.ConfigPath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c.Config, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.ConfigPath + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, c.ConfigPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (c *Client) privateKey() (ed25519.PrivateKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c.Config.PrivateKey)
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return nil, errors.New("invalid Luna private key")
	}
	return ed25519.PrivateKey(raw), nil
}

func (c *Client) Run(ctx context.Context) error {
	if c == nil {
		return errors.New("nil Luna client")
	}
	private, err := c.privateKey()
	if err != nil {
		return err
	}
	runtime := NewRuntime()
	defer runtime.Close()
	backoff := time.Second
	for {
		err := c.connectOnce(ctx, private, runtime)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
				if backoff > 30*time.Second {
					backoff = 30 * time.Second
				}
			}
			continue
		}
		backoff = time.Second
	}
}

func (c *Client) connectOnce(ctx context.Context, private ed25519.PrivateKey, rt *Runtime) error {
	challenge, err := c.challenge(ctx)
	if err != nil {
		return err
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := ed25519.Sign(private, []byte(challenge.Nonce+"|"+timestamp+"|"+c.Config.LunaID))
	wsURL, err := websocketURL(c.Config.TerraURL, c.Config.LunaID, challenge.Nonce, timestamp, base64.RawURLEncoding.EncodeToString(signature))
	if err != nil {
		return err
	}
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return err
	}
	defer conn.Close(websocket.StatusNormalClosure, "agent stopping")
	conn.SetReadLimit(8 << 20)
	writer := &wsWriter{conn: conn}
	helloPayload, _ := json.Marshal(protocol.Hello{LunaID: c.Config.LunaID, Name: c.Config.Name, Version: c.Version, OS: runtime.GOOS, Arch: runtime.GOARCH, Capabilities: []string{"files", "processes", "http_fetch", "tunnel_proxy"}, Processes: rt.Snapshot("", "")})
	if err := writer.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHello, Payload: helloPayload}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var pendingMu sync.Mutex
	pending := make(map[string]context.CancelFunc)
	defer func() {
		pendingMu.Lock()
		for id, cancel := range pending {
			cancel()
			delete(pending, id)
		}
		pendingMu.Unlock()
	}()
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	writeErr := make(chan error, 1)
	go func() {
		for {
			select {
			case <-heartbeat.C:
				if err := writer.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHeartbeat, Payload: mustJSON(rt.Snapshot("", ""))}); err != nil {
					writeErr <- err
					return
				}
				if err := writer.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeProcessSnapshot, Payload: mustJSON(rt.Snapshot("", ""))}); err != nil {
					writeErr <- err
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		select {
		case <-writeErr:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var envelope protocol.Envelope
		if err := json.Unmarshal(data, &envelope); err != nil || envelope.Version != protocol.Version {
			continue
		}
		switch envelope.Type {
		case protocol.TypeRequest:
			var request protocol.Request
			if err := json.Unmarshal(envelope.Payload, &request); err != nil {
				_ = writer.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: envelope.RequestID, Payload: mustJSON(protocol.Response{OK: false, Code: "INVALID_REQUEST", Message: err.Error()})})
				continue
			}
			requestCtx := ctx
			var cancel context.CancelFunc
			if !envelope.Deadline.IsZero() {
				requestCtx, cancel = context.WithDeadline(ctx, envelope.Deadline)
			} else {
				requestCtx, cancel = context.WithTimeout(ctx, 15*time.Minute)
			}
			pendingMu.Lock()
			pending[envelope.RequestID] = cancel
			pendingMu.Unlock()
			go func(id, operation string, req protocol.Request, callCtx context.Context) {
				response := rt.Handle(callCtx, operation, req)
				_ = writer.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: id, Operation: operation, Payload: mustJSON(response)})
				pendingMu.Lock()
				if cancel := pending[id]; cancel != nil {
					cancel()
					delete(pending, id)
				}
				pendingMu.Unlock()
			}(envelope.RequestID, envelope.Operation, request, requestCtx)
		case protocol.TypeTunnelOpen:
			var open protocol.TunnelOpen
			if json.Unmarshal(envelope.Payload, &open) == nil {
				go c.openTunnelStream(ctx, rt, open)
			}
		case protocol.TypeCancel:
			pendingMu.Lock()
			if cancel := pending[envelope.RequestID]; cancel != nil {
				cancel()
				delete(pending, envelope.RequestID)
			}
			pendingMu.Unlock()
		}
	}
}

func (c *Client) challenge(ctx context.Context) (challengeResponse, error) {
	endpoint := strings.TrimRight(c.Config.TerraURL, "/") + "/agent/v1/challenge?luna_id=" + url.QueryEscape(c.Config.LunaID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return challengeResponse{}, err
	}
	resp, err := terraHTTPClient.Do(req)
	if err != nil {
		return challengeResponse{}, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return challengeResponse{}, fmt.Errorf("challenge failed (%s): %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out challengeResponse
	if err := json.Unmarshal(data, &out); err != nil || out.Nonce == "" {
		return challengeResponse{}, errors.New("invalid challenge response")
	}
	return out, nil
}

func websocketURL(base, lunaID, nonce, timestamp, signature string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + "/agent/v1/connect")
	if err != nil || u.Host == "" {
		return "", errors.New("invalid terra URL")
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else if u.Scheme == "http" {
		u.Scheme = "ws"
	} else {
		return "", errors.New("terra URL must use http or https")
	}
	q := u.Query()
	q.Set("luna_id", lunaID)
	q.Set("nonce", nonce)
	q.Set("timestamp", timestamp)
	q.Set("signature", signature)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func mustJSON(value any) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

type wsWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *wsWriter) send(ctx context.Context, envelope protocol.Envelope) error {
	data, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conn.Write(ctx, websocket.MessageText, data)
}

func (c *Client) openTunnelStream(ctx context.Context, rt *Runtime, open protocol.TunnelOpen) {
	port, err := rt.TunnelTarget(open.ProjectID, open.MountID, open.ProcessID)
	if err != nil || open.Token == "" {
		return
	}
	local, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		return
	}
	defer local.Close()
	endpoint, err := tunnelStreamURL(c.Config.TerraURL)
	if err != nil {
		return
	}
	header := http.Header{}
	header.Set("X-MCPC-Tunnel-Token", open.Token)
	ws, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return
	}
	ws.SetReadLimit(-1)
	remote := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	defer remote.Close()
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(local, remote)
		if tcp, ok := local.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() { _, _ = io.Copy(remote, local); done <- struct{}{} }()
	<-done
}

func tunnelStreamURL(base string) (string, error) {
	u, err := url.Parse(strings.TrimRight(base, "/") + "/agent/v1/tunnel-stream")
	if err != nil || u.Host == "" {
		return "", errors.New("invalid terra URL")
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", errors.New("terra URL must use http or https")
	}
	return u.String(), nil
}
