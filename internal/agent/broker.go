package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/coder/websocket"
	"github.com/google/uuid"
)

var (
	ErrOffline           = errors.New("luna is offline")
	ErrUnknown           = errors.New("request outcome is unknown")
	ErrUnauthorized      = errors.New("luna authentication failed")
	ErrUnsupported       = errors.New("luna does not support keep-awake settings")
	ErrTunnelTargetGone  = errors.New("tunnel target process has exited")
	ErrTunnelUnavailable = errors.New("tunnel target unavailable")
	ErrUpdateUnsupported = errors.New("connected Luna does not support remote updates")
)

type Broker struct {
	store   *store.Store
	mu      sync.RWMutex
	conns   map[string]*Connection
	nonces  map[string]challenge
	status  map[string]protocol.Hello
	streams map[string]*tunnelStreamWait
}

type tunnelStreamWait struct {
	LunaID    string
	ExpiresAt time.Time
	Ready     chan net.Conn
	Failed    chan error
	Done      chan struct{}
	Owner     *Connection
}

type challenge struct {
	LunaID    string
	ExpiresAt time.Time
}

type Connection struct {
	lunaID          string
	conn            *websocket.Conn
	hello           protocol.Hello
	mu              sync.Mutex
	pending         map[string]chan protocol.Envelope
	done            chan struct{}
	closeOnce       sync.Once
	lastHeartbeat   time.Time
	lastSnapshot    time.Time
	keepAwakeSend   chan struct{}
	keepAwakePolicy *protocol.KeepAwakeSettings
}

func NewBroker(s *store.Store) *Broker {
	return &Broker{store: s, conns: make(map[string]*Connection), nonces: make(map[string]challenge), status: make(map[string]protocol.Hello), streams: make(map[string]*tunnelStreamWait)}
}

func randomStreamToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (b *Broker) HasCapability(lunaID, capability string) bool {
	b.mu.RLock()
	h, ok := b.status[lunaID]
	b.mu.RUnlock()
	if !ok {
		return false
	}
	for _, item := range h.Capabilities {
		if item == capability {
			return true
		}
	}
	return false
}

// SyncKeepAwake sends the latest persisted device policy independently of MCP
// projects and mounts. The authenticated administrator endpoint owns access
// control; delivery still checks the current device connection and credentials.
func (b *Broker) SyncKeepAwake(ctx context.Context, lunaID string) error {
	b.mu.RLock()
	c := b.conns[lunaID]
	b.mu.RUnlock()
	if c == nil {
		return ErrOffline
	}
	return b.syncKeepAwake(ctx, c, false)
}

func (b *Broker) syncKeepAwake(ctx context.Context, c *Connection, pendingOnly bool) error {
	// Serialize the policy lookup as well as the write: a delayed call must
	// not overwrite a newer policy that another caller already delivered.
	c.mu.Lock()
	if c.keepAwakeSend == nil {
		c.keepAwakeSend = make(chan struct{}, 1)
	}
	gate := c.keepAwakeSend
	c.mu.Unlock()
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return ErrOffline
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.done:
		return ErrOffline
	default:
	}
	b.mu.RLock()
	current := b.conns[c.lunaID] == c
	b.mu.RUnlock()
	if !current {
		return ErrOffline
	}
	c.mu.Lock()
	capable := supportsKeepAwake(c.hello)
	reported := c.hello.KeepAwake
	c.mu.Unlock()
	if !capable {
		return ErrUnsupported
	}
	luna, err := b.store.GetLuna(c.lunaID)
	if err != nil {
		return err
	}
	if luna.Revoked || luna.PublicKey == "" {
		return ErrUnauthorized
	}
	settings := protocol.KeepAwakeSettings{Mode: luna.KeepAwakeMode, Revision: luna.KeepAwakeRevision}
	if !validKeepAwakeMode(settings.Mode) || settings.Revision < 1 {
		return errors.New("invalid persisted keep-awake policy")
	}
	if pendingOnly && reported != nil && reported.Mode == settings.Mode && reported.Revision == settings.Revision {
		return nil
	}
	// A connection can have been replaced while the store lookup ran. The
	// replacement receives its own fresh policy after its authenticated hello.
	b.mu.RLock()
	current = b.conns[c.lunaID] == c
	b.mu.RUnlock()
	if !current {
		return ErrOffline
	}
	payload, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	// Install the authoritative target before writing: Luna may acknowledge
	// it as soon as the frame arrives, even before Write returns. Keep this
	// target on a failed write too, since delivery may already have happened.
	c.mu.Lock()
	c.keepAwakePolicy = &settings
	c.mu.Unlock()
	if err := c.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeKeepAwakeSettings, Payload: payload}); err != nil {
		return fmt.Errorf("send keep-awake policy: %w", err)
	}
	return nil
}

func (b *Broker) syncKeepAwakeAsync(c *Connection, pendingOnly bool) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Unacknowledged settings are retried on the next heartbeat. The
		// persisted policy remains authoritative even when a write fails.
		_ = b.syncKeepAwake(ctx, c, pendingOnly)
	}()
}

func supportsKeepAwake(hello protocol.Hello) bool {
	for _, capability := range hello.Capabilities {
		if capability == "keep_awake" {
			return true
		}
	}
	return false
}

func validKeepAwakeMode(mode string) bool {
	return mode == "off" || mode == "system" || mode == "display"
}

func validKeepAwakeStatus(status *protocol.KeepAwakeStatus) bool {
	return status != nil && validKeepAwakeMode(status.Mode) && status.Revision >= 0
}

func (b *Broker) updateKeepAwakeStatus(c *Connection, status protocol.KeepAwakeStatus) {
	if !validKeepAwakeStatus(&status) {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conns[c.lunaID] != c {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !supportsKeepAwake(c.hello) {
		return
	}
	if policy := c.keepAwakePolicy; policy != nil {
		// A restored Terra database can legitimately have a lower revision
		// than Luna's cached Hello. The newly sent policy is authoritative.
		// Delayed reports for another policy must not replace its status.
		if status.Mode != policy.Mode || status.Revision != policy.Revision {
			return
		}
	} else if c.hello.KeepAwake != nil && status.Revision < c.hello.KeepAwake.Revision {
		return
	}
	c.hello.KeepAwake = &status
	hello := b.status[c.lunaID]
	hello.KeepAwake = &status
	b.status[c.lunaID] = hello
}

func (b *Broker) updateProcesses(c *Connection, processes []protocol.ProcessInfo) {
	b.mu.Lock()
	if b.conns[c.lunaID] != c {
		b.mu.Unlock()
		return
	}
	c.mu.Lock()
	c.hello.Processes = processes
	cutoff := c.lastSnapshot
	c.lastSnapshot = time.Now()
	c.mu.Unlock()
	hello := b.status[c.lunaID]
	hello.Processes = processes
	b.status[c.lunaID] = hello
	b.mu.Unlock()

	// Only a tunnel older than the preceding snapshot can be considered
	// missing. A process started since then can still be reporting its state.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.store.ReconcileLunaTunnels(ctx, c.lunaID, cutoff, processes); err != nil {
		log.Printf("mcpc: reconcile Luna tunnel targets: %v", err)
	}
}

func (b *Broker) OpenTunnelStream(ctx context.Context, lunaID string, req protocol.TunnelOpen) (net.Conn, error) {
	if !b.HasCapability(lunaID, "tunnel_proxy") {
		return nil, ErrOffline
	}
	token, err := randomStreamToken()
	if err != nil {
		return nil, err
	}
	wait := &tunnelStreamWait{LunaID: lunaID, ExpiresAt: time.Now().Add(10 * time.Second),
		Ready: make(chan net.Conn), Failed: make(chan error, 1), Done: make(chan struct{})}
	b.mu.Lock()
	c := b.conns[lunaID]
	if c == nil {
		b.mu.Unlock()
		return nil, ErrOffline
	}
	wait.Owner = c
	b.streams[token] = wait
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.streams, token)
		b.mu.Unlock()
		close(wait.Done)
	}()
	req.Token = token
	payload, _ := json.Marshal(req)
	if err := c.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeTunnelOpen, Payload: payload}); err != nil {
		return nil, ErrUnknown
	}
	timer := time.NewTimer(time.Until(wait.ExpiresAt))
	defer timer.Stop()
	select {
	case conn := <-wait.Ready:
		return conn, nil
	case err := <-wait.Failed:
		return nil, err
	case <-c.done:
		return nil, ErrOffline
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, context.DeadlineExceeded
	}

}

func (b *Broker) ServeTunnelStream(w http.ResponseWriter, r *http.Request) error {
	token := r.Header.Get("X-MCPC-Tunnel-Token")
	b.mu.Lock()
	wait := b.streams[token]
	if wait != nil {
		delete(b.streams, token)
		if b.conns[wait.LunaID] != wait.Owner {
			wait = nil
		}
	}
	b.mu.Unlock()
	if wait == nil || !wait.ExpiresAt.After(time.Now().UTC()) {
		return ErrUnauthorized
	}
	if luna, err := b.store.GetLuna(wait.LunaID); err != nil || luna.Revoked || luna.PublicKey == "" {
		return ErrUnauthorized
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return err
	}
	c.SetReadLimit(-1)
	nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	select {
	case wait.Ready <- nc:
		return nil
	case <-wait.Done:
		_ = nc.Close()
		return ErrUnknown
	}
}

func (b *Broker) IssueChallenge(lunaID string) (string, time.Time, error) {
	l, err := b.store.GetLuna(lunaID)
	if err != nil {
		return "", time.Time{}, err
	}
	if l.Revoked || l.PublicKey == "" {
		return "", time.Time{}, ErrUnauthorized
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	nonce := base64.RawURLEncoding.EncodeToString(buf)
	expires := time.Now().UTC().Add(2 * time.Minute)
	b.mu.Lock()
	for pendingNonce, pending := range b.nonces {
		if !pending.ExpiresAt.After(time.Now().UTC()) {
			delete(b.nonces, pendingNonce)
		}
	}
	b.nonces[nonce] = challenge{LunaID: lunaID, ExpiresAt: expires}
	b.mu.Unlock()
	return nonce, expires, nil
}

func (b *Broker) VerifyChallenge(lunaID, nonce, signature, timestamp string) error {
	b.mu.Lock()
	c, ok := b.nonces[nonce]
	b.mu.Unlock()
	if !ok || c.LunaID != lunaID || !c.ExpiresAt.After(time.Now().UTC()) {
		return ErrUnauthorized
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || absDuration(time.Since(time.Unix(ts, 0))) > 2*time.Minute {
		return ErrUnauthorized
	}
	l, err := b.store.GetLuna(lunaID)
	if err != nil || l.Revoked || l.PublicKey == "" {
		return ErrUnauthorized
	}
	publicKey, err := base64.RawURLEncoding.DecodeString(l.PublicKey)
	if err != nil || len(publicKey) != ed25519.PublicKeySize {
		return ErrUnauthorized
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrUnauthorized
	}
	message := []byte(nonce + "|" + timestamp + "|" + lunaID)
	if !ed25519.Verify(ed25519.PublicKey(publicKey), message, sig) {
		return ErrUnauthorized
	}
	// Consume only after the signature has been verified. The final locked
	// check makes two concurrent valid handshakes race safely: exactly one can
	// remove the nonce and the other is rejected as a replay.
	b.mu.Lock()
	current, stillPending := b.nonces[nonce]
	if !stillPending || current != c || !current.ExpiresAt.After(time.Now().UTC()) {
		b.mu.Unlock()
		return ErrUnauthorized
	}
	delete(b.nonces, nonce)
	b.mu.Unlock()
	return nil
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func (b *Broker) ServeAgent(w http.ResponseWriter, r *http.Request, lunaID string) error {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return err
	}
	c.SetReadLimit(8 << 20)
	conn := &Connection{lunaID: lunaID, conn: c, pending: make(map[string]chan protocol.Envelope), done: make(chan struct{}), lastHeartbeat: time.Now().UTC()}
	conn.lastSnapshot = time.Now()
	if err := conn.expectHello(r.Context(), lunaID); err != nil {
		_ = c.Close(websocket.StatusPolicyViolation, "hello required")
		return err
	}
	b.mu.Lock()
	luna, err := b.store.GetLuna(lunaID)
	if err != nil || luna.Revoked || luna.PublicKey == "" {
		b.mu.Unlock()
		_ = c.Close(websocket.StatusPolicyViolation, "luna credential invalid")
		return ErrUnauthorized
	}
	if err := b.store.UpdateLunaRuntime(lunaID, conn.hello.Version, conn.hello.OS, conn.hello.Arch); err != nil {
		b.mu.Unlock()
		_ = c.Close(websocket.StatusCode(1011), "failed to persist Luna runtime metadata")
		return err
	}
	if err := b.store.ReconcileLunaTunnels(r.Context(), lunaID, conn.lastSnapshot, conn.hello.Processes); err != nil {
		b.mu.Unlock()
		_ = c.Close(websocket.StatusCode(1011), "failed to reconcile Luna tunnel targets")
		return err
	}
	old := b.conns[lunaID]
	b.conns[lunaID] = conn
	b.status[lunaID] = conn.hello
	initialFailure := conn.hello.UpdateFailure
	b.mu.Unlock()
	if initialFailure != nil {
		b.noteUpdateFailure(conn, *initialFailure)
	}
	go b.readLoop(conn)
	go b.heartbeatMonitor(conn)
	b.syncKeepAwakeAsync(conn, false)
	// A peer that no longer reads can delay the WebSocket close handshake.
	// Publish and start the replacement first, then close without holding the
	// broker lock so the old connection cannot stall unrelated devices.
	if old != nil {
		old.close(websocket.StatusPolicyViolation, "replaced by newer connection")
	}
	return nil
}

func (b *Broker) heartbeatMonitor(c *Connection) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.mu.Lock()
			last := c.lastHeartbeat
			c.mu.Unlock()
			if time.Since(last) > 40*time.Second {
				c.close(websocket.StatusPolicyViolation, "heartbeat timeout")
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *Connection) expectHello(ctx context.Context, lunaID string) error {
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, data, err := c.conn.Read(readCtx)
	if err != nil {
		return err
	}
	var env protocol.Envelope
	if err := json.Unmarshal(data, &env); err != nil || env.Version != protocol.Version || env.Type != protocol.TypeHello {
		return errors.New("invalid hello")
	}
	var hello protocol.Hello
	if err := json.Unmarshal(env.Payload, &hello); err != nil || hello.LunaID != lunaID {
		return errors.New("hello luna mismatch")
	}
	if !supportsKeepAwake(hello) || !validKeepAwakeStatus(hello.KeepAwake) {
		hello.KeepAwake = nil
	}
	if !hello.UpdateFailure.Valid() || !slices.Contains(hello.Capabilities, protocol.LunaUpdateCapability) {
		hello.UpdateFailure = nil
	}
	if len(hello.UpdateUnavailableReason) > 512 {
		hello.UpdateUnavailableReason = "manual update required"
	}
	c.hello = hello
	return nil
}

func (b *Broker) readLoop(c *Connection) {
	defer func() {
		c.close(websocket.StatusNormalClosure, "connection closed")
		b.mu.Lock()
		if b.conns[c.lunaID] == c {
			delete(b.conns, c.lunaID)
			delete(b.status, c.lunaID)
		}
		b.mu.Unlock()
	}()
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			return
		}
		var env protocol.Envelope
		if json.Unmarshal(data, &env) != nil || env.Version != protocol.Version {
			continue
		}
		switch env.Type {
		case protocol.TypeHeartbeat:
			c.mu.Lock()
			c.lastHeartbeat = time.Now().UTC()
			c.mu.Unlock()
			_ = b.store.TouchLuna(c.lunaID)
			ackCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = c.send(ackCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHeartbeatAck})
			cancel()
			b.syncKeepAwakeAsync(c, true)
		case protocol.TypeLunaUpdateFailure:
			var report protocol.LunaUpdateFailure
			if json.Unmarshal(env.Payload, &report) == nil {
				b.noteUpdateFailure(c, report)
			}
		case protocol.TypeKeepAwakeStatus:
			var status protocol.KeepAwakeStatus
			if json.Unmarshal(env.Payload, &status) == nil {
				b.updateKeepAwakeStatus(c, status)
			}
		case protocol.TypeResponse:
			c.mu.Lock()
			ch := c.pending[env.RequestID]
			if ch != nil {
				delete(c.pending, env.RequestID)
			}
			c.mu.Unlock()
			if ch != nil {
				ch <- env
				close(ch)
			}
		case protocol.TypeTunnelOpenFailed:
			var failure protocol.TunnelOpenFailure
			if json.Unmarshal(env.Payload, &failure) != nil {
				continue
			}
			b.mu.Lock()
			wait := b.streams[failure.Token]
			if wait != nil && wait.Owner == c && b.conns[c.lunaID] == c {
				delete(b.streams, failure.Token)
				reason := ErrTunnelUnavailable
				if failure.Reason == protocol.TunnelTargetGone {
					reason = ErrTunnelTargetGone
				}
				wait.Failed <- reason
			}
			b.mu.Unlock()
		case protocol.TypeProcessSnapshot:
			var processes []protocol.ProcessInfo
			if json.Unmarshal(env.Payload, &processes) == nil {
				b.updateProcesses(c, processes)
			}
		}
	}
}

func (c *Connection) send(ctx context.Context, env protocol.Envelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return err
	}
	// websocket.Write already serializes writers with a context-aware lock.
	// An outer mutex would make cancellation wait behind a stalled writer.
	return c.conn.Write(ctx, websocket.MessageText, data)
}

func (c *Connection) close(status websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close(status, reason)
		c.mu.Lock()
		for id, ch := range c.pending {
			delete(c.pending, id)
			close(ch)
		}
		c.mu.Unlock()
	})
}

func (b *Broker) Dispatch(ctx context.Context, lunaID, operation string, request protocol.Request) (protocol.Response, error) {
	return b.dispatch(ctx, lunaID, protocol.TypeRequest, operation, request)
}

// RequestLunaUpdate sends a device control message. Project operations always
// use TypeRequest and cannot be interpreted as a software update.
func (b *Broker) RequestLunaUpdate(ctx context.Context, lunaID string, request protocol.LunaUpdateRequest) (protocol.Response, error) {
	if err := request.Validate(); err != nil {
		return protocol.Response{}, err
	}
	return b.dispatch(ctx, lunaID, protocol.TypeLunaUpdate, "", request)
}

func (b *Broker) dispatch(ctx context.Context, lunaID, kind, operation string, request any) (protocol.Response, error) {
	if luna, err := b.store.GetLunaContext(ctx, lunaID); err != nil || luna.Revoked || luna.PublicKey == "" {
		return protocol.Response{}, ErrOffline
	}
	b.mu.RLock()
	c := b.conns[lunaID]
	hello := b.status[lunaID]
	capable := kind != protocol.TypeLunaUpdate || (hello.UpdateUnavailableReason == "" && slices.Contains(hello.Capabilities, protocol.LunaUpdateCapability))
	b.mu.RUnlock()
	if c == nil {
		return protocol.Response{}, ErrOffline
	}
	if !capable {
		return protocol.Response{}, ErrUpdateUnsupported
	}
	id := uuid.NewString()
	payload, err := json.Marshal(request)
	if err != nil {
		return protocol.Response{}, err
	}
	ch := make(chan protocol.Envelope, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	env := protocol.Envelope{Version: protocol.Version, Type: kind, RequestID: id, Operation: operation, Deadline: deadlineFromContext(ctx), Payload: payload}
	if err := c.send(ctx, env); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return protocol.Response{}, ErrUnknown
	}
	select {
	case response, ok := <-ch:
		if !ok {
			return protocol.Response{}, ErrUnknown
		}
		var out protocol.Response
		if err := json.Unmarshal(response.Payload, &out); err != nil {
			return protocol.Response{}, fmt.Errorf("invalid luna response: %w", err)
		}
		return out, nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		// Deliver cancellation best-effort without extending the caller's
		// deadline. Luna also enforces the deadline carried by the request.
		go func() {
			cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = c.send(cancelCtx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeCancel, RequestID: id})
		}()
		// The request may already have reached Luna. Once dispatched, a
		// disconnected or cancelled call cannot be safely replayed or reported
		// as definitely not executed.
		return protocol.Response{}, ErrUnknown
	case <-c.done:
		return protocol.Response{}, ErrUnknown
	}
}

func deadlineFromContext(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().UTC().Add(60 * time.Second)
}

func (b *Broker) Online(lunaID string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.conns[lunaID] != nil
}

func (b *Broker) Status(lunaID string) (protocol.Hello, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	h, ok := b.status[lunaID]
	if h.UpdateFailure != nil {
		report := *h.UpdateFailure
		h.UpdateFailure = &report
	}
	if h.KeepAwake != nil {
		status := *h.KeepAwake
		h.KeepAwake = &status
	}
	return h, ok
}

func (b *Broker) Disconnect(lunaID string) {
	b.mu.Lock()
	c := b.conns[lunaID]
	delete(b.conns, lunaID)
	delete(b.status, lunaID)
	b.mu.Unlock()
	if c != nil {
		c.close(websocket.StatusPolicyViolation, "revoked")
	}
}

// Close disconnects every active Luna connection before the backing database
// is closed during terra shutdown.
func (b *Broker) Close() {
	b.mu.Lock()
	connections := make([]*Connection, 0, len(b.conns))
	for lunaID, c := range b.conns {
		delete(b.conns, lunaID)
		connections = append(connections, c)
	}
	b.mu.Unlock()
	for _, c := range connections {
		c.close(websocket.StatusNormalClosure, "terra stopping")
	}
}

func (b *Broker) SignMessage(private ed25519.PrivateKey, nonce, timestamp, lunaID string) string {
	sig := ed25519.Sign(private, []byte(nonce+"|"+timestamp+"|"+lunaID))
	return base64.RawURLEncoding.EncodeToString(sig)
}

func (b *Broker) PublicKeyFingerprint(lunaID string) string {
	l, err := b.store.GetLuna(lunaID)
	if err != nil || l.PublicKey == "" {
		return ""
	}
	decoded, err := base64.RawURLEncoding.DecodeString(l.PublicKey)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(decoded)
}
