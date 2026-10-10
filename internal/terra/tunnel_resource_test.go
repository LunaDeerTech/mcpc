package terra

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/coder/websocket"
)

// A proxy transport belongs to one request. Its keep-alive connection cannot
// be reused by the next request, so completing the response must release the
// upstream WebSocket stream even when the upstream HTTP server stays alive.
func TestTunnelProxyReleasesCompletedUpstreamStreams(t *testing.T) {
	s, project, mount, publicURL, private := newComputerTestServer(t)
	agent := connectTestAgentWithHello(t, s, publicURL, mount.LunaID, private, protocol.Hello{
		LunaID: mount.LunaID, Name: "tunnel-resource-test", Version: "test", OS: "linux", Arch: "amd64", Capabilities: []string{"tunnel_proxy"},
	})
	t.Cleanup(func() { _ = agent.CloseNow() })
	tunnel, err := s.store.CreateTunnel(project.ID, mount.ID, mount.LunaID, "process-test", 12345, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var opened, closed atomic.Int32
	var streamsMu sync.Mutex
	var streams []*websocket.Conn
	var workers sync.WaitGroup
	workerErrors := make(chan error, 16)
	t.Cleanup(func() {
		cancel()
		_ = agent.CloseNow()
		streamsMu.Lock()
		for _, stream := range streams {
			_ = stream.CloseNow()
		}
		streamsMu.Unlock()
		workers.Wait()
	})
	workers.Go(func() {
		for {
			_, data, err := agent.Read(ctx)
			if err != nil {
				return
			}
			var envelope protocol.Envelope
			if err := json.Unmarshal(data, &envelope); err != nil || envelope.Type != protocol.TypeTunnelOpen {
				continue
			}
			var open protocol.TunnelOpen
			if err := json.Unmarshal(envelope.Payload, &open); err != nil {
				workerErrors <- err
				return
			}
			workers.Go(func() {
				header := http.Header{}
				header.Set("X-MCPC-Tunnel-Token", open.Token)
				stream, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(publicURL, "http")+"/agent/v1/tunnel-stream", &websocket.DialOptions{HTTPHeader: header})
				if err != nil {
					workerErrors <- err
					return
				}
				streamsMu.Lock()
				streams = append(streams, stream)
				streamsMu.Unlock()
				defer stream.CloseNow()
				stream.SetReadLimit(-1)
				remote := websocket.NetConn(ctx, stream, websocket.MessageBinary)
				request, err := http.ReadRequest(bufio.NewReader(remote))
				if err != nil {
					workerErrors <- err
					return
				}
				_ = request.Body.Close()
				opened.Add(1)
				// Deliberately advertise keep-alive, just as normal application
				// servers do. The test never closes this connection to make the
				// production proxy responsible for its own resource lifetime.
				if _, err := io.WriteString(remote, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: keep-alive\r\n\r\nok"); err != nil {
					workerErrors <- err
					return
				}
				_, _ = io.Copy(io.Discard, remote)
				closed.Add(1)
			})
		}
	})
	client := &http.Client{Timeout: 3 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	const calls = 6
	for range calls {
		response, err := client.Get(publicURL + "/tunnel/" + tunnel.Secret + "/")
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil || response.StatusCode != http.StatusOK || string(data) != "ok" {
			t.Fatalf("proxy response: status=%d read=%v body=%q", response.StatusCode, readErr, data)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for closed.Load() < calls && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-workerErrors:
		t.Fatalf("fake upstream stream: %v", err)
	default:
	}
	if opened.Load() != calls || closed.Load() != calls {
		t.Fatalf("%d completed HTTP responses retained %d upstream tunnel streams (opened=%d closed=%d)", calls, opened.Load()-closed.Load(), opened.Load(), closed.Load())
	}
}
