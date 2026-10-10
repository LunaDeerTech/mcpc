package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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

func TestReplacingAgentDoesNotBlockBrokerWhileOldPeerStopsReading(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	enrollment, err := db.CreateLuna("reconnecting")
	if err != nil {
		t.Fatal(err)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "test", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	b := NewBroker(db)
	defer b.Close()
	served := make(chan error, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served <- b.ServeAgent(w, r, enrollment.Luna.ID)
	}))
	defer server.Close()
	connect := func(version string) *websocket.Conn {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		payload, _ := json.Marshal(protocol.Hello{LunaID: enrollment.Luna.ID, Version: version})
		envelope, _ := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHello, Payload: payload})
		if err := conn.Write(ctx, websocket.MessageText, envelope); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	first := connect("old")
	defer first.CloseNow()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	b.mu.RLock()
	old := b.conns[enrollment.Luna.ID]
	b.mu.RUnlock()
	second := connect("new")
	defer second.CloseNow()
	select {
	case <-old.done:
	case <-time.After(time.Second):
		t.Fatal("replacement did not start closing the old connection")
	}

	// The old client deliberately never reads the close frame, so its close
	// handshake is still waiting. Unrelated broker calls must remain usable.
	lookup := make(chan bool, 1)
	go func() { lookup <- b.Online("unrelated-luna") }()
	select {
	case online := <-lookup:
		if online {
			t.Error("unknown Luna unexpectedly online")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("old connection close handshake blocked the global broker lock")
	}
	if hello, online := b.Status(enrollment.Luna.ID); !online || hello.Version != "new" {
		t.Fatalf("replacement not published: online=%v hello=%+v", online, hello)
	}

	// The replacement must also process requests before the old handshake
	// completes, not merely make the broker's lookup lock available.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	dispatched := make(chan error, 1)
	go func() {
		response, err := b.Dispatch(ctx, enrollment.Luna.ID, "list_mounts", protocol.Request{})
		if err == nil && !response.OK {
			err = ErrUnknown
		}
		dispatched <- err
	}()
	_, data, err := second.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var request protocol.Envelope
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	if request.Type != protocol.TypeRequest || request.RequestID == "" {
		t.Fatalf("unexpected request: %+v", request)
	}
	payload, _ := json.Marshal(protocol.Response{OK: true})
	response, _ := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: request.RequestID, Payload: payload})
	if err := second.Write(ctx, websocket.MessageText, response); err != nil {
		t.Fatal(err)
	}
	if err := <-dispatched; err != nil {
		t.Fatalf("replacement did not serve request while old peer stalled: %v", err)
	}
	_ = first.CloseNow()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("old connection did not finish closing")
	}
}
