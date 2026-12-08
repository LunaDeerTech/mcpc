package luna

import (
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/keepawake"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/coder/websocket"
)

const (
	heartbeatInterval      = 15 * time.Second
	serverInactivityLimit  = 40 * time.Second
	stableConnectionPeriod = 30 * time.Second
	maxReconnectBackoff    = 10 * time.Second
	connectionAttemptLimit = 10 * time.Second
	writeTimeout           = 5 * time.Second
)

type connectError struct {
	err        error
	auth       bool
	retryAfter time.Duration
}

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

type Config struct {
	LunaID     string `json:"luna_id"`
	Name       string `json:"name"`
	TerraURL   string `json:"terra_url"`
	PrivateKey string `json:"private_key"`
	// Version is retained for compatibility with existing config files. The
	// running agent version comes from Client.Version so upgrades never report
	// a stale enrollment-time value.
	Version string `json:"version"`
	// Cached Terra policy lets Luna preserve the last server setting while
	// offline or restarting. Terra remains authoritative on every connection.
	KeepAwake         keepawake.Mode `json:"keep_awake,omitempty"`
	KeepAwakeRevision int64          `json:"keep_awake_revision,omitempty"`
}

type Client struct {
	ConfigPath       string
	Config           Config
	Version          string
	acquireKeepAwake func(keepawake.Mode) (io.Closer, error)
	update           updateControl
}

type enrollmentResponse struct {
	LunaID    string                      `json:"luna_id"`
	Name      string                      `json:"name"`
	TerraURL  string                      `json:"terra_url"`
	KeepAwake *protocol.KeepAwakeSettings `json:"keep_awake,omitempty"`
}

type challengeResponse struct {
	Nonce string `json:"nonce"`
}

var terraHTTPClient = &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}}

func DefaultConfigPath() string {
	if runtime.GOOS == "darwin" {
		// Terra's installers use the XDG location on macOS too. Retain
		// Application Support for standalone installations and new enrollments.
		installedDir := os.Getenv("XDG_CONFIG_HOME")
		if installedDir == "" {
			installedDir = filepath.Join(os.Getenv("HOME"), ".config")
		}
		installed := filepath.Join(installedDir, "mcpc-luna", "config.json")
		if info, err := os.Stat(installed); err == nil && info.Mode().IsRegular() {
			return installed
		}
	}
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
	if _, err := keepawake.Resolve(cfg.KeepAwake); err != nil {
		return nil, fmt.Errorf("invalid Luna keep-awake setting: %w", err)
	}
	if cfg.KeepAwakeRevision < 0 {
		return nil, errors.New("invalid cached keep-awake revision")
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
	// Preserve a cached Terra policy when re-enrolling against an older server.
	// Read it before consuming the one-time token so malformed cache data cannot
	// discard a valid enrollment response.
	var previousKeepAwake keepawake.Mode
	var previousKeepAwakeRevision int64
	if data, err := os.ReadFile(configPath); err == nil {
		var previous Config
		if err := json.Unmarshal(data, &previous); err != nil {
			return nil, fmt.Errorf("decode existing Luna configuration before enrollment: %w", err)
		}
		if _, err := keepawake.Resolve(previous.KeepAwake); err != nil {
			return nil, fmt.Errorf("invalid existing Luna keep-awake setting: %w", err)
		}
		if previous.KeepAwakeRevision < 0 {
			return nil, errors.New("invalid cached keep-awake revision")
		}
		previousKeepAwake = previous.KeepAwake
		previousKeepAwakeRevision = previous.KeepAwakeRevision
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read existing Luna configuration before enrollment: %w", err)
	}
	_, private, err := ed25519.GenerateKey(cryptorand.Reader)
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
	if enrolled.KeepAwake != nil {
		if err := validateKeepAwakeSettings(*enrolled.KeepAwake); err != nil {
			return nil, fmt.Errorf("invalid keep-awake policy from Terra: %w", err)
		}
		previousKeepAwake = keepawake.Mode(enrolled.KeepAwake.Mode)
		previousKeepAwakeRevision = enrolled.KeepAwake.Revision
	}
	cfg := Config{LunaID: enrolled.LunaID, Name: enrolled.Name, TerraURL: strings.TrimRight(enrolled.TerraURL, "/"), PrivateKey: base64.RawURLEncoding.EncodeToString(private), Version: runtimeVersion, KeepAwake: previousKeepAwake, KeepAwakeRevision: previousKeepAwakeRevision}
	client := &Client{ConfigPath: configPath, Config: cfg, Version: runtimeVersion}
	if err := client.Save(); err != nil {
		return nil, err
	}
	return client, nil
}

func (c *Client) Save() error {
	if _, err := keepawake.Resolve(c.Config.KeepAwake); err != nil {
		return fmt.Errorf("invalid Luna keep-awake setting: %w", err)
	}
	if c.Config.KeepAwakeRevision < 0 {
		return errors.New("invalid cached keep-awake revision")
	}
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
	return writeConfigData(c.ConfigPath, data)
}

func writeConfigData(configPath string, data []byte) error {
	tmp := configPath + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, configPath); err != nil {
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
	if c.Config.LunaID == "" || c.Config.TerraURL == "" {
		return errors.New("Luna config is incomplete")
	}
	mode, err := keepawake.Resolve(c.Config.KeepAwake)
	if err != nil {
		return fmt.Errorf("invalid Luna keep-awake setting: %w", err)
	}
	if c.Config.KeepAwakeRevision < 0 {
		return errors.New("invalid cached keep-awake revision")
	}
	private, err := c.privateKey()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	instance, err := acquireInstance(c.ConfigPath, c.Version)
	if err != nil {
		return err
	}
	defer instance.Close()
	power := newKeepAwakeManager(ctx, c, instance, mode)
	defer power.Close()
	runtime := NewRuntime()
	defer runtime.Close()
	backoff := time.Second
	for {
		connectedFor, err := c.connectOnce(ctx, private, runtime, power)
		if ctx.Err() != nil {
			return nil
		}
		if connectedFor >= stableConnectionPeriod {
			backoff = time.Second
		}
		delay := jitter(backoff)
		var cErr *connectError
		if errors.As(err, &cErr) {
			switch {
			case cErr.auth:
				delay = jitter(30 * time.Second)
				log.Printf("mcpc-luna: authentication rejected; device may require re-enrollment")
			case cErr.retryAfter > 0:
				delay = cErr.retryAfter
			}
		}
		if err != nil {
			log.Printf("mcpc-luna: Terra connection lost: %v; retrying in %s", err, delay.Round(100*time.Millisecond))
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if connectedFor < stableConnectionPeriod && (cErr == nil || (!cErr.auth && cErr.retryAfter == 0)) {
			backoff *= 2
			if backoff > maxReconnectBackoff {
				backoff = maxReconnectBackoff
			}
		}
	}
}

func jitter(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	return time.Duration(float64(base) * (0.8 + mathrand.Float64()*0.4))
}

func (c *Client) connectOnce(ctx context.Context, private ed25519.PrivateKey, rt *Runtime, power *keepAwakeManager) (time.Duration, error) {
	log.Printf("mcpc-luna: connecting to Terra %s", c.Config.TerraURL)
	probeCtx, cancelProbe := context.WithTimeout(ctx, 2*time.Second)
	eligibilityErr := lunaUpdateEligibility(probeCtx, c.ConfigPath, c.Config.TerraURL)
	cancelProbe()
	attemptCtx, attemptCancel := context.WithTimeout(ctx, connectionAttemptLimit)
	challenge, err := c.challenge(attemptCtx)
	attemptCancel()
	if err != nil {
		return 0, err
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := ed25519.Sign(private, []byte(challenge.Nonce+"|"+timestamp+"|"+c.Config.LunaID))
	wsURL, err := websocketURL(c.Config.TerraURL, c.Config.LunaID, challenge.Nonce, timestamp, base64.RawURLEncoding.EncodeToString(signature))
	if err != nil {
		return 0, err
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, connectionAttemptLimit)
	conn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{HTTPClient: terraHTTPClient})
	dialCancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return 0, &connectError{err: fmt.Errorf("websocket authentication failed: %w", err), auth: true}
		}
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			return 0, &connectError{err: err, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
		}
		return 0, err
	}
	defer conn.Close(websocket.StatusNormalClosure, "agent stopping")
	conn.SetReadLimit(8 << 20)
	writer := &wsWriter{conn: conn}
	powerStatus := power.Snapshot()
	lastFailure := readLunaUpdateFailure(c.ConfigPath)
	hello := protocol.Hello{
		Shell:  filepath.Base(commandShell()),
		LunaID: c.Config.LunaID, Name: c.Config.Name, Version: c.Version, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Capabilities:  []string{"files", protocol.FileNavigationCapability, "processes", "http_fetch", protocol.HTTPFetchMaxBytesCapability, "tunnel_proxy", "computer_use", protocol.ComputerScreenshotRegion, protocol.ComputerActionObserve, "keep_awake", protocol.LunaUpdateCapability},
		UpdateFailure: lastFailure, Processes: rt.Snapshot("", ""), KeepAwake: &powerStatus,
	}
	if eligibilityErr != nil {
		hello.UpdateUnavailableReason = eligibilityErr.Error()
	}
	helloPayload, _ := json.Marshal(hello)
	helloCtx, helloCancel := context.WithTimeout(ctx, connectionAttemptLimit)
	if err := writer.send(helloCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHello, Payload: helloPayload}); err != nil {
		helloCancel()
		return 0, err
	}
	helloCancel()
	connectedAt := time.Now()
	log.Printf("mcpc-luna: connected to Terra")
	sessionCtx, cancel := context.WithCancel(ctx)
	var sessionWorkers sync.WaitGroup
	defer func() {
		cancel()
		sessionWorkers.Wait()
	}()
	var lastServerActivity atomic.Int64
	lastServerActivity.Store(time.Now().UnixNano())
	var serverTimedOut atomic.Bool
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
	sessionWorkers.Add(3)
	go func() {
		defer sessionWorkers.Done()
		for {
			select {
			case <-rt.processChanged:
				writeCtx, writeCancel := context.WithTimeout(sessionCtx, writeTimeout)
				err := writer.send(writeCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeProcessSnapshot, Payload: mustJSON(rt.Snapshot("", ""))})
				writeCancel()
				if err != nil {
					writeErr <- err
					return
				}
			case <-heartbeat.C:
				writeCtx, writeCancel := context.WithTimeout(sessionCtx, writeTimeout)
				err := writer.send(writeCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHeartbeat})
				if err == nil {
					err = writer.send(writeCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeProcessSnapshot, Payload: mustJSON(rt.Snapshot("", ""))})
				}
				if err == nil {
					err = power.sendStatus(writeCtx, writer)
				}
				if err == nil {
					// A failed installer can leave the original Luna online, without
					// a reconnect. Forward the private receipt on its next heartbeat.
					if report := readLunaUpdateFailure(c.ConfigPath); report.Valid() && (lastFailure == nil || *lastFailure != *report) {
						err = writer.send(writeCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeLunaUpdateFailure, Payload: mustJSON(report)})
						if err == nil {
							lastFailure = report
						}
					}
				}
				writeCancel()
				if err != nil {
					writeErr <- err
					return
				}
			case <-power.changed:
				writeCtx, writeCancel := context.WithTimeout(sessionCtx, writeTimeout)
				err := power.sendStatus(writeCtx, writer)
				writeCancel()
				if err != nil {
					writeErr <- err
					return
				}
			case <-sessionCtx.Done():
				return
			}
		}
	}()
	go func() {
		defer sessionWorkers.Done()
		select {
		case <-writeErr:
			cancel()
		case <-sessionCtx.Done():
		}
	}()

	liveness := time.NewTicker(5 * time.Second)
	defer liveness.Stop()
	go func() {
		defer sessionWorkers.Done()
		for {
			select {
			case <-liveness.C:
				last := time.Unix(0, lastServerActivity.Load())
				if time.Since(last) > serverInactivityLimit {
					serverTimedOut.Store(true)
					cancel()
					return
				}
			case <-sessionCtx.Done():
				return
			}
		}
	}()

	// Revision ordering belongs to a connection. A restored Terra database may
	// legitimately send a smaller revision on the next authenticated session.
	var settingsRevision int64
	for {
		_, data, err := conn.Read(sessionCtx)
		if err != nil {
			if serverTimedOut.Load() {
				return time.Since(connectedAt), errors.New("Terra heartbeat timeout")
			}
			return time.Since(connectedAt), err
		}
		lastServerActivity.Store(time.Now().UnixNano())
		var envelope protocol.Envelope
		if err := json.Unmarshal(data, &envelope); err != nil || envelope.Version != protocol.Version {
			continue
		}
		switch envelope.Type {
		case protocol.TypeHeartbeatAck:
			continue
		case protocol.TypeKeepAwakeSettings:
			var settings protocol.KeepAwakeSettings
			if err := json.Unmarshal(envelope.Payload, &settings); err != nil {
				log.Printf("mcpc-luna: invalid keep-awake settings from Terra: %v", err)
				continue
			}
			if err := validateKeepAwakeSettings(settings); err != nil {
				log.Printf("mcpc-luna: invalid keep-awake settings from Terra: %v", err)
				continue
			}
			if settings.Revision > settingsRevision {
				if err := power.Apply(settings); err != nil {
					log.Printf("mcpc-luna: cannot apply Terra keep-awake policy: %v", err)
					continue
				}
				settingsRevision = settings.Revision
			}
			writeCtx, writeCancel := context.WithTimeout(sessionCtx, writeTimeout)
			err := power.sendStatus(writeCtx, writer)
			writeCancel()
			if err != nil {
				return time.Since(connectedAt), err
			}
		case protocol.TypeLunaUpdate:
			if envelope.RequestID == "" {
				continue
			}
			// Preparation downloads a binary, so it must not block heartbeats or
			// other requests. A started installer owns its own lifetime.
			sessionWorkers.Add(1)
			go func(env protocol.Envelope) {
				defer sessionWorkers.Done()
				deadline := time.Now().Add(3 * time.Minute)
				if !env.Deadline.IsZero() && env.Deadline.Before(deadline) {
					deadline = env.Deadline
				}
				updateCtx, stop := context.WithDeadline(sessionCtx, deadline)
				defer stop()
				var result protocol.Response
				if updateCtx.Err() != nil {
					result = failure("TIMEOUT", "update request expired")
				} else {
					result = c.handleLunaUpdate(updateCtx, env.Payload)
				}
				replyCtx, done := context.WithTimeout(sessionCtx, writeTimeout)
				defer done()
				_ = writer.send(replyCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: env.RequestID, Payload: mustJSON(result)})
			}(envelope)
		case protocol.TypeRequest:
			var request protocol.Request
			if err := json.Unmarshal(envelope.Payload, &request); err != nil {
				_ = writer.send(sessionCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: envelope.RequestID, Payload: mustJSON(protocol.Response{OK: false, Code: "INVALID_REQUEST", Message: err.Error()})})
				continue
			}
			requestCtx := sessionCtx
			var requestCancel context.CancelFunc
			if !envelope.Deadline.IsZero() {
				requestCtx, requestCancel = context.WithDeadline(sessionCtx, envelope.Deadline)
			} else {
				requestCtx, requestCancel = context.WithTimeout(sessionCtx, 15*time.Minute)
			}
			pendingMu.Lock()
			pending[envelope.RequestID] = requestCancel
			pendingMu.Unlock()
			go func(id, operation string, req protocol.Request, callCtx context.Context) {
				response := rt.Handle(callCtx, operation, req)
				_ = writer.send(sessionCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: id, Operation: operation, Payload: mustJSON(response)})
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
				go c.openTunnelStream(sessionCtx, ctx, rt, writer, open)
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
		err := fmt.Errorf("challenge failed (%s): %s", resp.Status, strings.TrimSpace(string(data)))
		if resp.StatusCode == http.StatusUnauthorized {
			return challengeResponse{}, &connectError{err: err, auth: true}
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			return challengeResponse{}, &connectError{err: err, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
		}
		return challengeResponse{}, err
	}
	var out challengeResponse
	if err := json.Unmarshal(data, &out); err != nil || out.Nonce == "" {
		return challengeResponse{}, errors.New("invalid challenge response")
	}
	return out, nil
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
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

func (c *Client) openTunnelStream(ctx, lifetime context.Context, rt *Runtime, writer *wsWriter, open protocol.TunnelOpen) {
	if open.Token == "" {
		return
	}
	fail := func(reason string) {
		replyCtx, cancel := context.WithTimeout(ctx, writeTimeout)
		defer cancel()
		_ = writer.send(replyCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeTunnelOpenFailed,
			Payload: mustJSON(protocol.TunnelOpenFailure{Token: open.Token, Reason: reason})})
	}
	port, err := rt.TunnelTarget(open.ProjectID, open.MountID, open.ProcessID)
	if err != nil {
		fail(protocol.TunnelTargetGone)
		return
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	local, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		fail(protocol.TunnelUnavailable)
		return
	}
	defer local.Close()
	endpoint, err := tunnelStreamURL(c.Config.TerraURL)
	if err != nil {
		fail(protocol.TunnelUnavailable)
		return
	}
	header := http.Header{}
	header.Set("X-MCPC-Tunnel-Token", open.Token)
	dialCtx, cancel := context.WithTimeout(ctx, connectionAttemptLimit)
	ws, _, err := websocket.Dial(dialCtx, endpoint, &websocket.DialOptions{HTTPHeader: header})
	cancel()
	if err != nil {
		fail(protocol.TunnelUnavailable)
		return
	}
	ws.SetReadLimit(-1)
	remote := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	defer remote.Close()
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(local, remote)
		done <- err
	}()
	go func() {
		_, err := io.Copy(remote, local)
		done <- err
	}()
	select {
	case err := <-done:
		// Send a real close frame before NetConn.Close cancels its readers.
		// Transport errors must not look like a clean end of the HTTP body.
		if err == nil {
			_ = ws.Close(websocket.StatusNormalClosure, "")
		} else {
			_ = ws.Close(websocket.StatusCode(1011), "tunnel stream interrupted")
		}
	case <-lifetime.Done():
		_ = ws.CloseNow()
	}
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
