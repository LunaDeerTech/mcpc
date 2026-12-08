package terra

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/coder/websocket"
)

// This is an opt-in fault-injection load test, not a throughput benchmark.
// HTTP, authentication, SQLite, MCP dispatch, and signed reverse WebSockets
// are real. Luna operations are controlled fake replies; no shell commands or
// filesystem mutations are executed by this test.
//
//	MCPC_STRESS=1 MCPC_CHAOS_CLIENTS=96 MCPC_CHAOS_ROUNDS=40 go test \
//	  ./internal/terra -run '^TestMCPChaosStress$' -count=1 -v -timeout=3m
func TestMCPChaosStress(t *testing.T) {
	if os.Getenv("MCPC_STRESS") != "1" {
		t.Skip("set MCPC_STRESS=1 to run HTTP fault-injection load")
	}
	clients := chaosStressInt(t, "MCPC_CHAOS_CLIENTS", 96)
	rounds := chaosStressInt(t, "MCPC_CHAOS_ROUNDS", 40)
	s, project, desktop, baseURL, private := newComputerTestServer(t)
	mount, err := s.store.AddMount(project.ID, desktop.LunaID, "/chaos", true, true, true, true)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := s.auth.IssueMCPToken(project.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	transport := &http.Transport{MaxIdleConns: clients * 2, MaxIdleConnsPerHost: clients * 2}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	stats := &chaosStressStats{counts: map[string]map[string]int{}, maxLatency: map[string]time.Duration{}}
	var dispatched, lunaCancels atomic.Int64
	var fakeAgents []*chaosStressAgent
	defer func() {
		for _, a := range fakeAgents {
			a.stop(t)
		}
	}()
	connect := func() *chaosStressAgent {
		conn := connectTestAgent(t, s, baseURL, desktop.LunaID, private)
		a := startChaosStressAgent(ctx, conn, &dispatched, &lunaCancels)
		fakeAgents = append(fakeAgents, a)
		return a
	}
	active := connect()
	endpoint := baseURL + "/mcp/" + project.ID
	tool := func(name string, args map[string]any) string {
		data, marshalErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return string(data)
	}
	type scenario struct {
		name, body, expected string
		cancel               bool
	}
	cases := []scenario{
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, "", false},
		{"resources/list", `{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`, "", false},
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{}}`, "", false},
		{"list_mounts", tool("list_mounts", map[string]any{}), "", false},
		{"read_file", tool("read_file", map[string]any{"mount_id": mount.ID, "path": "file.txt"}), "", false},
		{"write_file", tool("write_file", map[string]any{"mount_id": mount.ID, "path": "file.txt", "content": "sample"}), "", false},
		{"search_files", tool("search_files", map[string]any{"mount_id": mount.ID, "query": "sample"}), "", false},
		{"run_command", tool("run_command", map[string]any{"mount_id": mount.ID, "command": "fake-only", "timeout_seconds": 1}), "", false},
		{"missing_mount", tool("read_file", map[string]any{"mount_id": "missing", "path": "file.txt"}), "PERMISSION_DENIED", false},
		{"unknown_tool", tool("does_not_exist", map[string]any{}), "rpc_error", false},
		{"canceled_read", tool("read_file", map[string]any{"mount_id": mount.ID, "path": "cancel-me"}), "", true},
	}
	call := func(test scenario, phase string, allowFaults bool) string {
		timeout := 8 * time.Second
		if test.cancel {
			timeout = 150 * time.Millisecond
		}
		requestCtx, requestCancel := context.WithTimeout(ctx, timeout)
		defer requestCancel()
		started := time.Now()
		current := stats.inflight.Add(1)
		for previous := stats.peak.Load(); current > previous && !stats.peak.CompareAndSwap(previous, current); previous = stats.peak.Load() {
		}
		defer stats.inflight.Add(-1)
		req, requestErr := mcpConcurrencyRequest(requestCtx, endpoint, token, test.body)
		outcome, detail := "ok", ""
		if requestErr != nil {
			outcome, detail = "unexpected", requestErr.Error()
		} else {
			response, doErr := client.Do(req)
			if doErr != nil {
				if test.cancel && (errors.Is(doErr, context.Canceled) || errors.Is(doErr, context.DeadlineExceeded)) {
					outcome = "expected_client_cancel"
				} else {
					outcome, detail = "unexpected", doErr.Error()
				}
			} else {
				body, readErr := io.ReadAll(response.Body)
				_ = response.Body.Close()
				var rpc struct {
					ID     int             `json:"id"`
					Error  json.RawMessage `json:"error"`
					Result struct {
						IsError bool `json:"isError"`
					} `json:"result"`
				}
				decodeErr := json.Unmarshal(body, &rpc)
				switch {
				case test.cancel && readErr != nil && requestCtx.Err() != nil:
					outcome = "expected_client_cancel"
				case allowFaults && response.StatusCode == http.StatusServiceUnavailable:
					outcome = "expected_database_unavailable"
				case readErr != nil || decodeErr != nil || response.StatusCode != http.StatusOK || rpc.ID != 1:
					outcome, detail = "unexpected", fmt.Sprintf("status=%d read=%v decode=%v body=%.500s", response.StatusCode, readErr, decodeErr, body)
				case test.expected == "rpc_error" && len(rpc.Error) > 0:
					outcome = "expected_unknown_tool"
				case test.expected != "" && rpc.Result.IsError && strings.Contains(string(body), test.expected):
					outcome = "expected_" + strings.ToLower(test.expected)
				case allowFaults && rpc.Result.IsError && strings.Contains(string(body), "LUNA_OFFLINE"):
					outcome = "expected_luna_offline"
				case allowFaults && rpc.Result.IsError && strings.Contains(string(body), "UNKNOWN_OUTCOME"):
					outcome = "expected_unknown_outcome"
				case len(rpc.Error) > 0 || rpc.Result.IsError || test.expected != "" || test.cancel:
					outcome, detail = "unexpected", fmt.Sprintf("body=%.500s", body)
				}
			}
		}
		stats.record(phase+"/"+test.name, outcome, time.Since(started), detail)
		return outcome
	}

	// Establish that a client disconnect actually reaches the fake Luna as a
	// cancellation, before lock pressure can cancel requests before dispatch.
	call(cases[len(cases)-1], "preflight", true)
	cancelDeadline := time.Now().Add(time.Second)
	for lunaCancels.Load() == 0 && time.Now().Before(cancelDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if lunaCancels.Load() == 0 {
		t.Fatal("HTTP cancellation never reached Luna")
	}

	// Use an independent connection: BEGIN IMMEDIATE competes with audit and
	// reconnect writes while WAL readers remain possible. This is a real SQLite
	// write lock, not merely sleeping inside a mock store.
	lockDB, err := sql.Open("sqlite", s.cfg.DataPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lockDB.Close()
	lockConn, err := lockDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockConn.Close()
	if _, err := lockConn.ExecContext(ctx, "PRAGMA busy_timeout=2000"); err != nil {
		t.Fatal(err)
	}
	baseline := chaosStressResources()
	started := time.Now()
	start := make(chan struct{})
	var workers sync.WaitGroup
	for worker := range clients {
		workers.Go(func() {
			<-start
			for round := range rounds {
				// Spread even a smoke run over the injection window. Otherwise a
				// fast machine could finish all traffic before the first reconnect.
				if delay := time.Until(started.Add(time.Duration(round) * 3 * time.Second / time.Duration(rounds))); delay > 0 {
					time.Sleep(delay)
				}
				call(cases[(worker+round)%len(cases)], "load", true)
			}
		})
	}
	probeCtx, stopProbes := context.WithCancel(ctx)
	defer stopProbes()
	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		for {
			for _, path := range []string{"/healthz", "/readyz"} {
				probeStart := time.Now()
				requestCtx, requestCancel := context.WithTimeout(probeCtx, 4*time.Second)
				req, _ := http.NewRequestWithContext(requestCtx, http.MethodGet, baseURL+path, nil)
				response, probeErr := client.Do(req)
				outcome, detail := "ok", ""
				if response != nil {
					_, _ = io.Copy(io.Discard, response.Body)
					_ = response.Body.Close()
				}
				if probeErr != nil || response.StatusCode != http.StatusOK {
					if probeCtx.Err() != nil {
						requestCancel()
						return
					}
					if probeErr == nil && path == "/readyz" && response.StatusCode == http.StatusServiceUnavailable {
						outcome = "expected_database_unavailable"
					} else {
						outcome, detail = "unexpected", fmt.Sprintf("response=%v error=%v", response, probeErr)
					}
				}
				requestCancel()
				stats.record("probe"+path, outcome, time.Since(probeStart), detail)
			}
			select {
			case <-probeCtx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	lockDone := make(chan error, 1)
	var locksCompleted atomic.Int64
	go func() {
		<-start
		for range 6 {
			if _, err := lockConn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				lockDone <- fmt.Errorf("inject SQLite lock: %w", err)
				return
			}
			time.Sleep(180 * time.Millisecond)
			if _, err := lockConn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
				lockDone <- fmt.Errorf("release SQLite lock: %w", err)
				return
			}
			locksCompleted.Add(1)
			time.Sleep(120 * time.Millisecond)
		}
		lockDone <- nil
	}()
	close(start)
	// Replace a still-online Luna as well as completely disconnecting it. Both
	// transitions must release pending calls, and reconnect must not stall
	// unrelated protocol requests or health checks.
	reconnects := 0
	for cycle := range 4 {
		time.Sleep(220 * time.Millisecond)
		if cycle%2 == 0 {
			active.stop(t)
			time.Sleep(40 * time.Millisecond)
		}
		active = connect()
		reconnects++
	}
	workersDone := make(chan struct{})
	go func() { workers.Wait(); close(workersDone) }()
	select {
	case <-workersDone:
	case <-ctx.Done():
		t.Fatal("load did not finish within 90 seconds")
	}
	if err := <-lockDone; err != nil {
		t.Error(err)
	}
	loadDuration := time.Since(started)
	loaded := chaosStressResources()

	// No server restart or store reset: all successful cases must work once
	// disconnections and write locks stop. Cancellations must not poison the
	// connection shared by the remaining clients.
	recoveryOK := 0
	for i := range 64 {
		if call(cases[i%8], "recovery", false) == "ok" {
			recoveryOK++
		}
	}
	stopProbes()
	<-probeDone
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := s.flushAudit(flushCtx); err != nil {
		t.Errorf("audit did not drain after load: %v", err)
	}
	flushCancel()
	for _, a := range fakeAgents {
		a.stop(t)
	}
	client.CloseIdleConnections()
	_ = lockConn.Close()
	_ = lockDB.Close()
	runtime.GC()
	after := chaosStressResources()
	stats.report(t)
	t.Logf("chaos clients=%d rounds=%d load_calls=%d load_duration=%s peak_inflight=%d dispatched=%d luna_cancels=%d reconnects=%d sqlite_locks=%d lock_hold_ms=180 recovery=%d/64", clients, rounds, clients*rounds, loadDuration.Round(time.Millisecond), stats.peak.Load(), dispatched.Load(), lunaCancels.Load(), reconnects, locksCompleted.Load(), recoveryOK)
	t.Logf("resources (server still running): before=%s loaded=%s drained=%s db=%+v", baseline, loaded, after, s.store.DB().Stats())
	phaseCounts := make(map[string]map[string]int)
	probeSummary := make(map[string]any)
	clientCancels, unexpected := 0, 0
	for name, counts := range stats.counts {
		phase, operation, _ := strings.Cut(name, "/")
		if phaseCounts[phase] == nil {
			phaseCounts[phase] = make(map[string]int)
		}
		for outcome, count := range counts {
			phaseCounts[phase][outcome] += count
			if outcome == "expected_client_cancel" {
				clientCancels += count
			}
			if outcome == "unexpected" {
				unexpected += count
			}
		}
		if phase == "probe" {
			probeSummary[operation] = map[string]any{"outcomes": counts, "max_ms": float64(stats.maxLatency[name]) / float64(time.Millisecond)}
		}
	}
	latencySummary := make(map[string]float64)
	// report sorts the recorded load latencies before this summary is emitted.
	if len(stats.latency) > 0 {
		for name, percentile := range map[string]int{"p50_ms": 50, "p95_ms": 95, "p99_ms": 99, "max_ms": 100} {
			latencySummary[name] = float64(stats.latency[(len(stats.latency)-1)*percentile/100]) / float64(time.Millisecond)
		}
	}
	summary, _ := json.Marshal(map[string]any{
		"clients": clients, "rounds": rounds, "load_calls": clients * rounds,
		"load_duration_ms": float64(loadDuration) / float64(time.Millisecond), "peak_inflight": stats.peak.Load(),
		"outcomes_by_phase": phaseCounts, "outcomes_by_request": stats.counts,
		"load_latency": latencySummary, "probes": probeSummary,
		"recovery_successes": recoveryOK, "recovery_total": 64, "unexpected_errors": unexpected,
		"dispatched": dispatched.Load(), "client_cancels": clientCancels, "luna_cancels": lunaCancels.Load(),
		"reconnects": reconnects, "sqlite_locks": locksCompleted.Load(), "lock_hold_ms": 180,
		"resources": map[string]any{"before": baseline, "load": loaded, "drain": after},
		"luna_mode": "controlled_fake", "resources_server_running": true,
	})
	t.Logf("CHAOS_STRESS_SUMMARY %s", summary)
	if recoveryOK != 64 {
		t.Errorf("recovery without restart: %d/64", recoveryOK)
	}
}

type chaosStressAgent struct {
	conn   *websocket.Conn
	cancel context.CancelFunc
	done   chan struct{}
}

func startChaosStressAgent(parent context.Context, conn *websocket.Conn, dispatched, canceled *atomic.Int64) *chaosStressAgent {
	ctx, cancel := context.WithCancel(parent)
	a := &chaosStressAgent{conn: conn, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(a.done)
		var responses sync.WaitGroup
		defer responses.Wait()
		defer cancel()
		// Keep long or CPU-constrained runs from introducing an accidental
		// 40-second heartbeat timeout unrelated to the injected faults.
		responses.Go(func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					raw, _ := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeHeartbeat})
					if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
						return
					}
				}
			}
		})
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var env protocol.Envelope
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env.Type == protocol.TypeCancel {
				canceled.Add(1)
				continue
			}
			if env.Type != protocol.TypeRequest {
				continue
			}
			dispatched.Add(1)
			if strings.Contains(string(env.Payload), "cancel-me") {
				continue // Only cancellation/disconnection ends this request.
			}
			responses.Go(func() {
				select {
				case <-ctx.Done():
					return
				case <-time.After(25 * time.Millisecond):
				}
				var sample any = map[string]any{"fake_luna": true, "operation": env.Operation}
				switch env.Operation {
				case "read_file":
					sample = protocol.FileResult{Path: "file.txt", Encoding: "utf8", Size: 6, Content: "sample"}
				case "run_command":
					sample = protocol.CommandResult{ExitCode: 0}
				}
				result, _ := json.Marshal(sample)
				payload, _ := json.Marshal(protocol.Response{OK: true, Payload: result})
				response, _ := json.Marshal(protocol.Envelope{Version: protocol.Version, Type: protocol.TypeResponse, RequestID: env.RequestID, Operation: env.Operation, Payload: payload})
				_ = conn.Write(ctx, websocket.MessageText, response)
			})
		}
	}()
	return a
}

func (a *chaosStressAgent) stop(t *testing.T) {
	t.Helper()
	a.cancel()
	_ = a.conn.CloseNow()
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		t.Error("fake Luna did not stop")
	}
}

type chaosStressStats struct {
	mu         sync.Mutex
	counts     map[string]map[string]int
	maxLatency map[string]time.Duration
	latency    []time.Duration
	problems   []string
	inflight   atomic.Int64
	peak       atomic.Int64
}

func (s *chaosStressStats) record(name, outcome string, latency time.Duration, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.counts[name] == nil {
		s.counts[name] = map[string]int{}
	}
	s.counts[name][outcome]++
	if latency > s.maxLatency[name] {
		s.maxLatency[name] = latency
	}
	if strings.HasPrefix(name, "load/") {
		s.latency = append(s.latency, latency)
	}
	if outcome == "unexpected" && len(s.problems) < 20 {
		s.problems = append(s.problems, name+": "+detail)
	}
}

func (s *chaosStressStats) report(t *testing.T) {
	t.Helper()
	keys := make([]string, 0, len(s.counts))
	for key := range s.counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		t.Logf("%s: %v max_latency=%s", key, s.counts[key], s.maxLatency[key].Round(time.Microsecond))
	}
	sort.Slice(s.latency, func(i, j int) bool { return s.latency[i] < s.latency[j] })
	if len(s.latency) > 0 {
		percentile := func(p int) time.Duration { return s.latency[(len(s.latency)-1)*p/100].Round(time.Microsecond) }
		t.Logf("load latency p50=%s p95=%s p99=%s max=%s", percentile(50), percentile(95), percentile(99), percentile(100))
	}
	for _, problem := range s.problems {
		t.Error(problem)
	}
}

func chaosStressInt(t *testing.T, key string, fallback int) int {
	t.Helper()
	if raw := os.Getenv(key); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > 10000 {
			t.Fatalf("%s must be an integer in [1, 10000]", key)
		}
		return value
	}
	return fallback
}

type chaosStressResourceSnapshot struct {
	Goroutines  int    `json:"goroutines"`
	HeapBytes   uint64 `json:"heap_bytes"`
	HeapObjects uint64 `json:"heap_objects"`
	FD          int    `json:"fd"`
}

func (r chaosStressResourceSnapshot) String() string {
	return fmt.Sprintf("goroutines=%d heap_bytes=%d heap_objects=%d fd=%d", r.Goroutines, r.HeapBytes, r.HeapObjects, r.FD)
}

func chaosStressResources() chaosStressResourceSnapshot {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	fds := -1
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		fds = len(entries)
	}
	return chaosStressResourceSnapshot{Goroutines: runtime.NumGoroutine(), HeapBytes: memory.HeapAlloc, HeapObjects: memory.HeapObjects, FD: fds}
}
