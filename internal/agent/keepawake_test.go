package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/coder/websocket"
)

type keepAwakePeer struct {
	conn     *websocket.Conn
	messages chan protocol.Envelope
	errors   chan error
}

func newKeepAwakeBroker(t *testing.T) (*Broker, *store.Store, string, func(protocol.Hello) *keepAwakePeer) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "keepawake.db"))
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := db.CreateLuna("unmounted desktop")
	if err != nil {
		t.Fatal(err)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := enrollment.Luna.ID
	if _, err := db.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "test", "windows", "amd64"); err != nil {
		t.Fatal(err)
	}
	b := NewBroker(db)
	accepted := make(chan error, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepted <- b.ServeAgent(w, r, id)
	}))
	t.Cleanup(func() { b.Close(); server.Close(); _ = db.Close() })
	connect := func(hello protocol.Hello) *keepAwakePeer {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		peer := &keepAwakePeer{conn: conn, messages: make(chan protocol.Envelope, 32), errors: make(chan error, 1)}
		go func() {
			for {
				_, data, err := conn.Read(context.Background())
				if err != nil {
					peer.errors <- err
					return
				}
				var env protocol.Envelope
				if err := json.Unmarshal(data, &env); err != nil {
					peer.errors <- err
					return
				}
				peer.messages <- env
			}
		}()
		hello.LunaID, hello.Version, hello.OS, hello.Arch = id, "test", "windows", "amd64"
		peer.send(t, protocol.TypeHello, hello)
		select {
		case err := <-accepted:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("agent handshake did not complete")
		}
		return peer
	}
	return b, db, id, connect
}

func (p *keepAwakePeer) send(t *testing.T, kind string, payload any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	message, err := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: kind, Payload: data})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.conn.Write(ctx, websocket.MessageText, message); err != nil {
		t.Fatal(err)
	}
}

func (p *keepAwakePeer) read(t *testing.T, kind string) protocol.Envelope {
	t.Helper()
	select {
	case env := <-p.messages:
		if env.Type != kind {
			t.Fatalf("received %s, expected %s", env.Type, kind)
		}
		return env
	case err := <-p.errors:
		t.Fatalf("read %s: %v", kind, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", kind)
	}
	return protocol.Envelope{}
}

func (p *keepAwakePeer) settings(t *testing.T, mode string, revision int64) {
	t.Helper()
	var settings protocol.KeepAwakeSettings
	if err := json.Unmarshal(p.read(t, protocol.TypeKeepAwakeSettings).Payload, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Mode != mode || settings.Revision != revision {
		t.Fatalf("settings = %+v; expected %s at revision %d", settings, mode, revision)
	}
}

func (p *keepAwakePeer) noMessage(t *testing.T) {
	t.Helper()
	select {
	case env := <-p.messages:
		t.Fatalf("unexpected control message %s", env.Type)
	case err := <-p.errors:
		t.Fatalf("unexpected disconnection: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func waitKeepAwakeStatus(t *testing.T, b *Broker, id string, wanted protocol.KeepAwakeStatus) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		hello, ok := b.Status(id)
		if ok && hello.KeepAwake != nil && *hello.KeepAwake == wanted {
			return
		}
		time.Sleep(time.Millisecond)
	}
	hello, _ := b.Status(id)
	t.Fatalf("keep-awake status = %+v, expected %+v", hello.KeepAwake, wanted)
}

func TestKeepAwakeDeliveryAndHeartbeatConvergence(t *testing.T) {
	b, db, id, connect := newKeepAwakeBroker(t)
	peer := connect(protocol.Hello{Capabilities: []string{"keep_awake"}})
	peer.settings(t, "display", 1)
	initial := protocol.KeepAwakeStatus{Mode: "display", Revision: 1, Supported: true, Active: true}
	peer.send(t, protocol.TypeKeepAwakeStatus, initial)
	waitKeepAwakeStatus(t, b, id, initial)
	policy, err := db.SetLunaKeepAwake(id, "off")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.SyncKeepAwake(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	peer.settings(t, "off", policy.KeepAwakeRevision)
	// A successful socket write is not an acknowledgement from Luna.
	// Even the right revision is insufficient if the reported mode differs.
	peer.send(t, protocol.TypeKeepAwakeStatus, protocol.KeepAwakeStatus{Mode: "display", Revision: policy.KeepAwakeRevision, Supported: true, Active: true})
	peer.send(t, protocol.TypeHeartbeat, nil)
	peer.read(t, protocol.TypeHeartbeatAck)
	peer.settings(t, "off", policy.KeepAwakeRevision)
	applied := protocol.KeepAwakeStatus{Mode: "off", Revision: policy.KeepAwakeRevision, Supported: true}
	peer.send(t, protocol.TypeKeepAwakeStatus, applied)
	waitKeepAwakeStatus(t, b, id, applied)
	peer.send(t, protocol.TypeHeartbeat, nil)
	peer.read(t, protocol.TypeHeartbeatAck)
	peer.noMessage(t)
	policy, err = db.SetLunaKeepAwake(id, "system")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.SyncKeepAwake(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delivery: %v", err)
	}
	peer.send(t, protocol.TypeHeartbeat, nil)
	peer.read(t, protocol.TypeHeartbeatAck)
	peer.settings(t, "system", policy.KeepAwakeRevision)
	// A fresh connection gets policy even if its cached startup state is old.
	reconnected := connect(protocol.Hello{Capabilities: []string{"keep_awake"}, KeepAwake: &applied})
	reconnected.settings(t, "system", policy.KeepAwakeRevision)
}

func TestKeepAwakeStatusAndProcessSnapshotsIgnoreReplacedConnections(t *testing.T) {
	b, _, id, connect := newKeepAwakeBroker(t)
	peer := connect(protocol.Hello{Capabilities: []string{"keep_awake"}, KeepAwake: &protocol.KeepAwakeStatus{Mode: "display", Revision: 0}})
	peer.settings(t, "display", 1)
	b.mu.RLock()
	old := b.conns[id]
	b.mu.RUnlock()
	wanted := protocol.KeepAwakeStatus{Mode: "display", Revision: 1, Supported: true, Active: true}
	current := connect(protocol.Hello{Capabilities: []string{"keep_awake"}, KeepAwake: &wanted})
	current.settings(t, "display", 1)
	waitKeepAwakeStatus(t, b, id, wanted)
	b.updateKeepAwakeStatus(old, protocol.KeepAwakeStatus{Mode: "off", Revision: 100})
	b.updateProcesses(old, []protocol.ProcessInfo{{ID: "stale"}})
	for _, invalid := range []protocol.KeepAwakeStatus{
		{Mode: "invalid", Revision: 2}, {Mode: "off", Revision: -1}, {Mode: "off", Revision: 0},
	} {
		current.send(t, protocol.TypeKeepAwakeStatus, invalid)
	}
	current.send(t, protocol.TypeProcessSnapshot, []protocol.ProcessInfo{{ID: "current"}})
	// The heartbeat acknowledgement follows both preceding messages, making
	// this an ordered barrier for status and snapshot handling in readLoop.
	current.send(t, protocol.TypeHeartbeat, nil)
	current.read(t, protocol.TypeHeartbeatAck)
	hello, _ := b.Status(id)
	if hello.KeepAwake == nil || *hello.KeepAwake != wanted || len(hello.Processes) != 1 || hello.Processes[0].ID != "current" {
		t.Fatalf("new connection state overwritten: %+v", hello)
	}
	// Status callers receive their own copy of the acknowledgement.
	hello.KeepAwake.Mode = "off"
	waitKeepAwakeStatus(t, b, id, wanted)
	current.noMessage(t)
}

func TestKeepAwakeRestoredServerRevisionSupersedesCachedHello(t *testing.T) {
	b, _, id, connect := newKeepAwakeBroker(t)
	cached := protocol.KeepAwakeStatus{Mode: "off", Revision: 20, Supported: true}
	peer := connect(protocol.Hello{Capabilities: []string{"keep_awake"}, KeepAwake: &cached})
	peer.settings(t, "display", 1)
	applied := protocol.KeepAwakeStatus{Mode: "display", Revision: 1, Supported: true, Active: true}
	peer.send(t, protocol.TypeKeepAwakeStatus, applied)
	waitKeepAwakeStatus(t, b, id, applied)
	// A delayed report for the old locally cached policy must not overwrite
	// the newly acknowledged server policy, despite its higher revision.
	peer.send(t, protocol.TypeKeepAwakeStatus, cached)
	peer.send(t, protocol.TypeHeartbeat, nil)
	peer.read(t, protocol.TypeHeartbeatAck)
	waitKeepAwakeStatus(t, b, id, applied)
	peer.noMessage(t)
}

func TestKeepAwakeLegacyOfflineAndRevokedDevices(t *testing.T) {
	t.Run("offline", func(t *testing.T) {
		b, _, id, _ := newKeepAwakeBroker(t)
		if err := b.SyncKeepAwake(context.Background(), id); !errors.Is(err, ErrOffline) {
			t.Fatalf("offline device: %v", err)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		b, _, id, connect := newKeepAwakeBroker(t)
		peer := connect(protocol.Hello{KeepAwake: &protocol.KeepAwakeStatus{Mode: "display", Revision: 1}})
		if err := b.SyncKeepAwake(context.Background(), id); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("legacy device: %v", err)
		}
		hello, _ := b.Status(id)
		if hello.KeepAwake != nil {
			t.Fatal("legacy hello advertised unnegotiated keep-awake status")
		}
		peer.send(t, protocol.TypeKeepAwakeStatus, protocol.KeepAwakeStatus{Mode: "off", Revision: 2})
		peer.send(t, protocol.TypeHeartbeat, nil)
		peer.read(t, protocol.TypeHeartbeatAck)
		peer.noMessage(t)
		hello, _ = b.Status(id)
		if hello.KeepAwake != nil {
			t.Fatal("legacy connection set keep-awake status")
		}
	})
	t.Run("revoked", func(t *testing.T) {
		b, db, id, connect := newKeepAwakeBroker(t)
		peer := connect(protocol.Hello{Capabilities: []string{"keep_awake"}})
		peer.settings(t, "display", 1)
		if err := db.RevokeLuna(id); err != nil {
			t.Fatal(err)
		}
		if err := b.SyncKeepAwake(context.Background(), id); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("revoked device: %v", err)
		}
		peer.send(t, protocol.TypeHeartbeat, nil)
		peer.read(t, protocol.TypeHeartbeatAck)
		peer.noMessage(t)
	})
}

func TestKeepAwakeQueuedDeliveryReadsLatestPolicyAndHonorsCancellation(t *testing.T) {
	b, db, id, connect := newKeepAwakeBroker(t)
	peer := connect(protocol.Hello{Capabilities: []string{"keep_awake"}})
	peer.settings(t, "display", 1)
	b.mu.RLock()
	c := b.conns[id]
	b.mu.RUnlock()
	c.mu.Lock()
	gate := c.keepAwakeSend
	c.mu.Unlock()
	gate <- struct{}{}
	if _, err := db.SetLunaKeepAwake(id, "system"); err != nil {
		t.Fatal(err)
	}
	delivered := make(chan error, 1)
	go func() { delivered <- b.SyncKeepAwake(context.Background(), id) }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := b.SyncKeepAwake(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued canceled delivery: %v", err)
	}
	policy, err := db.SetLunaKeepAwake(id, "off")
	if err != nil {
		t.Fatal(err)
	}
	<-gate
	select {
	case err := <-delivered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued delivery did not complete")
	}
	peer.settings(t, "off", policy.KeepAwakeRevision)
	peer.noMessage(t)
}
