package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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

// A desktop timeout must return even while the control channel is unable to
// send its best-effort cancellation. Luna receives the original deadline too.
func TestDispatchCancellationDoesNotWaitForBlockedWriter(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	enrollment, err := db.CreateLuna("desktop")
	if err != nil {
		t.Fatal(err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(pub), "test", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer server.Close()
	client, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close(websocket.StatusNormalClosure, "test done")
	var socket *websocket.Conn
	select {
	case socket = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("websocket not accepted")
	}
	defer socket.Close(websocket.StatusNormalClosure, "test done")
	b := NewBroker(db)
	b.conns[enrollment.Luna.ID] = &Connection{conn: socket, pending: make(map[string]chan protocol.Envelope), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := b.Dispatch(ctx, enrollment.Luna.ID, "computer_action", protocol.Request{})
		done <- err
	}()
	readCtx, readCancel := context.WithTimeout(context.Background(), time.Second)
	defer readCancel()
	if _, _, err := client.Read(readCtx); err != nil {
		t.Fatal(err)
	}
	// Keep a streaming writer open so subsequent cancellation writes must wait.
	writer, err := socket.Writer(context.Background(), websocket.MessageText)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnknown) {
			t.Errorf("canceled delivered request: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("canceled dispatch waited for the blocked transport")
	}
	_ = writer.Close()
}
