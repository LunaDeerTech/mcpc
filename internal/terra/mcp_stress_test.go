package terra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// This opt-in integration load test runs a real HTTP server, SQLite database,
// and two enrolled Luna clients (including their real filesystem/shell runtime).
// Example:
//
//	MCPC_STRESS=1 MCPC_STRESS_CONCURRENCY=128 MCPC_STRESS_LOOPS=56 \
//	  go test ./internal/terra -run '^TestMCPMixedStress$' -count=1 -v -timeout=10m
//
// Run concurrency levels separately: simultaneous runs compete for resources.
// The test binary is also self-contained for execution inside a Docker image
// with /bin/sh. No source checkout or external service is needed at runtime.
func TestMCPMixedStress(t *testing.T) {
	if os.Getenv("MCPC_STRESS") != "1" {
		t.Skip("set MCPC_STRESS=1 to run real mixed HTTP/Luna load")
	}
	concurrency := mcpStressEnvInt(t, "MCPC_STRESS_CONCURRENCY", 32, 1, 4096)
	loops := mcpStressEnvInt(t, "MCPC_STRESS_LOOPS", 28, 1, 100000)
	timeout := time.Duration(mcpStressEnvInt(t, "MCPC_STRESS_TIMEOUT_SECONDS", 30, 1, 300)) * time.Second
	commandDelay := mcpStressEnvInt(t, "MCPC_STRESS_COMMAND_DELAY_MS", 0, 0, 5000)
	fileBytes := mcpStressEnvInt(t, "MCPC_STRESS_FILE_BYTES", 4096, 128, lunaclient.MaxFileBytes)
	cooldown := time.Duration(mcpStressEnvInt(t, "MCPC_STRESS_COOLDOWN_SECONDS", 2, 1, 30)) * time.Second
	fixture := newMCPStressFixture(t, fileBytes)
	transport := &http.Transport{MaxIdleConns: concurrency + 8, MaxIdleConnsPerHost: concurrency + 8}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: timeout}
	kinds := mcpStressKinds
	// Warm every route and both real agents before measuring steady-state load.
	for _, identity := range fixture.identities {
		for _, kind := range kinds {
			call := mcpStressCallFor(kind, identity, -1, 0, commandDelay)
			result := mcpStressPerform(client, fixture.endpoint, identity, call)
			if result.err != nil {
				t.Fatalf("warmup %s: %v", kind, result.err)
			}
		}
	}
	transport.CloseIdleConnections()
	runtime.GC()
	before := mcpStressRuntimeSnapshot()
	dbBefore := fixture.server.store.DB().Stats()
	fixture.peak.Store(0)
	var inflight, peak atomic.Int64
	var statsMu sync.Mutex
	stats := make(map[string]*mcpStressStats)
	overall := &mcpStressStats{}
	var examples []string

	// Probe both liveness and real database readiness while traffic is active.
	probeClient := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2}, Timeout: 3 * time.Second}
	defer probeClient.CloseIdleConnections()
	probeCtx, stopProbe := context.WithCancel(context.Background())
	probeDone := make(chan struct{})
	probes := make(map[string]*mcpStressStats)
	peakRuntime := before
	go func() {
		defer close(probeDone)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			for _, path := range []string{"/healthz", "/readyz"} {
				started := time.Now()
				response, err := probeClient.Get(fixture.endpoint + path)
				status := 0
				if response != nil {
					status = response.StatusCode
					_, readErr := io.Copy(io.Discard, response.Body)
					_ = response.Body.Close()
					if err == nil {
						err = readErr
					}
				}
				if err == nil && status != http.StatusOK {
					err = fmt.Errorf("HTTP %d", status)
				}
				if probes[path] == nil {
					probes[path] = &mcpStressStats{}
				}
				probes[path].add(mcpStressResult{status: status, elapsed: time.Since(started), err: err})
			}
			current := mcpStressRuntimeSnapshot()
			peakRuntime.Goroutines = max(peakRuntime.Goroutines, current.Goroutines)
			peakRuntime.HeapBytes = max(peakRuntime.HeapBytes, current.HeapBytes)
			select {
			case <-probeCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	var workers sync.WaitGroup
	start := make(chan struct{})
	started := time.Now()
	for worker := range concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			identity := fixture.identities[worker%len(fixture.identities)]
			<-start
			for iteration := range loops {
				// Stagger the operation mix across workers, rather than issuing
				// synchronized batches of one cheap operation at a time.
				kind := kinds[(iteration+worker)%len(kinds)]
				call := mcpStressCallFor(kind, identity, worker, iteration, commandDelay)
				mcpStressUpdatePeak(&peak, inflight.Add(1))
				result := mcpStressPerform(client, fixture.endpoint, identity, call)
				inflight.Add(-1)
				statsMu.Lock()
				if stats[kind] == nil {
					stats[kind] = &mcpStressStats{}
				}
				stats[kind].add(result)
				overall.add(result)
				if result.err != nil && len(examples) < 12 {
					examples = append(examples, fmt.Sprintf("worker=%d iteration=%d kind=%s: %v", worker, iteration, kind, result.err))
				}
				statsMu.Unlock()
			}
		}()
	}
	close(start)
	workers.Wait()
	elapsed := time.Since(started)
	stopProbe()
	<-probeDone
	serverPeak := fixture.peak.Load()
	loaded := mcpStressRuntimeSnapshot()
	dbLoaded := fixture.server.store.DB().Stats()
	auditAfterLoad := map[string]any{"pending": fixture.server.auditPending.Load(), "dropped": fixture.server.auditDropped.Load(), "failed": fixture.server.auditFailed.Load()}
	transport.CloseIdleConnections()
	probeClient.CloseIdleConnections()
	time.Sleep(cooldown)
	// Stop accounting before recovery adds more events. Drain with a deadline
	// so queued records cannot race the count or make a broken worker hang the
	// test. Every successful warmup/load RPC produces one MCP audit event.
	auditCtx, cancelAuditCheck := context.WithTimeout(context.Background(), 5*time.Second)
	flushErr := fixture.server.flushAudit(auditCtx)
	var auditObserved int
	auditCountErr := fixture.server.store.DB().QueryRowContext(auditCtx,
		`SELECT COUNT(*) FROM audit_events WHERE project_id IN (?,?)`,
		fixture.identities[0].project, fixture.identities[1].project).Scan(&auditObserved)
	cancelAuditCheck()
	auditExpected := overall.count + len(fixture.identities)*len(kinds)
	auditDropped, auditFailed := fixture.server.auditDropped.Load(), fixture.server.auditFailed.Load()
	if flushErr != nil || auditCountErr != nil {
		t.Errorf("audit accounting after cooldown: flush=%v count=%v", flushErr, auditCountErr)
	} else if overall.failures == 0 && uint64(auditObserved)+auditDropped+auditFailed != uint64(auditExpected) {
		t.Errorf("unaccounted audit events: expected=%d observed=%d dropped=%d failed=%d", auditExpected, auditObserved, auditDropped, auditFailed)
	}
	runtime.GC()
	cooled := mcpStressRuntimeSnapshot()
	dbCooled := fixture.server.store.DB().Stats()
	auditAfterCooldown := map[string]any{"pending": fixture.server.auditPending.Load(), "dropped": auditDropped, "failed": auditFailed}

	// Verify all operation families recover after the burst, without restart.
	recovery := &mcpStressStats{}
	for _, identity := range fixture.identities {
		for _, kind := range kinds {
			result := mcpStressPerform(client, fixture.endpoint, identity, mcpStressCallFor(kind, identity, -2, 0, commandDelay))
			recovery.add(result)
			if result.err != nil && len(examples) < 12 {
				examples = append(examples, fmt.Sprintf("recovery kind=%s: %v", kind, result.err))
			}
		}
	}
	// A successful write response must correspond to the right client's data
	// on the right mount, even though every JSON-RPC request reused id=1.
	writesVerified := 0
	for worker := range concurrency {
		identity := fixture.identities[worker%len(fixture.identities)]
		for iteration := loops - 1; iteration >= 0; iteration-- {
			if kinds[(iteration+worker)%len(kinds)] != "write_file" {
				continue
			}
			actual, err := os.ReadFile(filepath.Join(identity.root, fmt.Sprintf("worker-%d.txt", worker)))
			want := mcpStressWriteContent(identity, worker, iteration)
			if err != nil || string(actual) != want {
				t.Errorf("persisted client isolation: worker=%d read=%v got=%.100q want=%.100q", worker, err, actual, want)
			} else {
				writesVerified++
			}
			break
		}
	}
	byKind := make(map[string]mcpStressSummary)
	for kind, stat := range stats {
		byKind[kind] = stat.summary()
	}
	byProbe := make(map[string]mcpStressSummary)
	for path, stat := range probes {
		byProbe[path] = stat.summary()
		if stat.failures > 0 {
			t.Errorf("health probe %s had %d failures", path, stat.failures)
		}
	}
	summary := map[string]any{
		"concurrency": concurrency, "loops_per_client": loops, "request_timeout_seconds": timeout.Seconds(),
		"command_delay_ms": commandDelay, "file_bytes": fileBytes, "elapsed_seconds": elapsed.Seconds(),
		"throughput_rps":       float64(overall.count) / elapsed.Seconds(),
		"client_inflight_peak": peak.Load(), "server_mcp_inflight_peak": serverPeak,
		"overall": overall.summary(), "by_kind": byKind, "health_probes": byProbe,
		"runtime_before": before, "runtime_after_load": loaded, "runtime_sampled_peak": peakRuntime,
		"runtime_after_cooldown": cooled, "cooldown_seconds": cooldown.Seconds(),
		"db_before": dbBefore, "db_after_load": dbLoaded, "db_after_cooldown": dbCooled,
		"audit_after_load": auditAfterLoad, "audit_after_cooldown": auditAfterCooldown,
		"audit_accounting": map[string]any{"expected": auditExpected, "observed": auditObserved, "dropped": auditDropped, "failed": auditFailed,
			"flush_error": fmt.Sprint(flushErr), "count_error": fmt.Sprint(auditCountErr)},
		"recovery": recovery.summary(), "persisted_client_writes_verified": writesVerified,
		"error_examples": examples, "go_version": runtime.Version(), "gomaxprocs": runtime.GOMAXPROCS(0),
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("MCPC_STRESS_SUMMARY %s", encoded)
	if overall.failures != 0 || recovery.failures != 0 {
		t.Errorf("unexpected load failures=%d recovery failures=%d; examples=%v", overall.failures, recovery.failures, examples)
	}
}

var mcpStressKinds = []string{
	"initialize", "tools/list", "resources/list", "resources/templates/list", "resources/read",
	"list_mounts", "list_directory", "stat_path", "read_file", "write_file", "search_files", "run_command", "list_processes", "ping",
}

type mcpStressIdentity struct {
	project, token, mount, root, seed, marker string
	fileBytes                                 int
	seedContent                               string
}

type mcpStressFixture struct {
	endpoint   string
	identities []mcpStressIdentity
	server     *Server
	active     atomic.Int64
	peak       atomic.Int64
}

func newMCPStressFixture(t *testing.T, fileBytes int) *mcpStressFixture {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	fixture := &mcpStressFixture{endpoint: "http://" + listener.Addr().String()}
	server, err := New(Config{PublicURL: fixture.endpoint, AdminPassword: "stress-test", DataPath: filepath.Join(t.TempDir(), "stress.db")})
	if err != nil {
		t.Fatal(err)
	}
	fixture.server = server
	t.Cleanup(func() { _ = server.Close() })
	handler := server.Handler()
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/mcp/") {
			mcpStressUpdatePeak(&fixture.peak, fixture.active.Add(1))
			defer fixture.active.Add(-1)
		}
		handler.ServeHTTP(w, r)
	})}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	for i := range 2 {
		project, err := server.store.CreateProject(fmt.Sprintf("stress-project-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		luna, err := server.store.CreateLuna(fmt.Sprintf("stress-luna-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := server.store.SetLunaKeepAwake(luna.Luna.ID, "off"); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		marker := fmt.Sprintf("project-%d-stress-marker", i)
		seed := marker + ".txt"
		seedContent := marker + strings.Repeat(".", fileBytes-len(marker))
		if err := os.WriteFile(filepath.Join(root, seed), []byte(seedContent), 0o600); err != nil {
			t.Fatal(err)
		}
		mount, err := server.store.AddMount(project.ID, luna.Luna.ID, root, true, true, true, false)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := server.auth.IssueMCPToken(project.ID)
		if err != nil {
			t.Fatal(err)
		}
		fixture.identities = append(fixture.identities, mcpStressIdentity{project.ID, token, mount.ID, root, seed, marker, fileBytes, seedContent})
		enrollCtx, cancelEnroll := context.WithTimeout(context.Background(), 5*time.Second)
		client, err := lunaclient.Enroll(enrollCtx, fixture.endpoint, luna.Token, filepath.Join(t.TempDir(), "luna.json"), "stress-test")
		cancelEnroll()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- client.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Luna shutdown: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("real Luna did not shut down within 5 seconds")
			}
		})
		deadline := time.Now().Add(5 * time.Second)
		for !server.broker.Online(luna.Luna.ID) {
			if time.Now().After(deadline) {
				t.Fatal("real Luna did not connect")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return fixture
}

type mcpStressCall struct {
	method string
	params any
	check  func(json.RawMessage) error
}

func mcpStressMarker(identity mcpStressIdentity, worker, iteration int) string {
	return fmt.Sprintf("%s-worker-%d-iteration-%d", identity.marker, worker, iteration)
}

func mcpStressWriteContent(identity mcpStressIdentity, worker, iteration int) string {
	marker := mcpStressMarker(identity, worker, iteration)
	return marker + strings.Repeat(".", max(0, identity.fileBytes-len(marker)))
}

func mcpStressCallFor(kind string, identity mcpStressIdentity, worker, iteration, commandDelay int) mcpStressCall {
	call := mcpStressCall{method: kind, params: map[string]any{}}
	var want string
	switch kind {
	case "initialize":
		call.params = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "mixed-stress", "version": "test"}}
		want = "serverInfo"
	case "tools/list":
		want = "read_file"
	case "resources/list":
		want = "resources"
	case "resources/templates/list":
		want = "mounted-file"
	case "resources/read":
		call.params = map[string]string{"uri": "mcpc://mount/" + identity.mount + "/" + identity.seed}
		want = identity.marker
	case "ping":
		// Only the common JSON-RPC result/id checks apply.
	default:
		call.method = "tools/call"
		arguments := map[string]any{"mount_id": identity.mount}
		switch kind {
		case "list_mounts":
			arguments = map[string]any{}
			want = identity.project
		case "list_directory":
			arguments["path"] = "."
			want = identity.seed
		case "stat_path", "read_file":
			arguments["path"] = identity.seed
			want = identity.seed
			if kind == "read_file" {
				want = identity.marker
			}
		case "write_file":
			arguments["path"] = fmt.Sprintf("worker-%d.txt", worker)
			arguments["content"] = mcpStressWriteContent(identity, worker, iteration)
			want = arguments["path"].(string)
		case "search_files":
			arguments["path"] = "."
			arguments["query"] = identity.marker
			arguments["glob"] = identity.seed
			arguments["max_results"] = 4
			want = identity.marker
		case "run_command":
			marker := mcpStressMarker(identity, worker, iteration)
			command := "echo " + marker
			if commandDelay > 0 && runtime.GOOS != "windows" {
				command = fmt.Sprintf("sleep %.3f; %s", float64(commandDelay)/1000, command)
			}
			arguments["command"] = command
			arguments["timeout_seconds"] = 15
			want = marker
		case "list_processes":
			want = "content"
		}
		call.params = map[string]any{"name": kind, "arguments": arguments}
	}
	call.check = func(result json.RawMessage) error {
		if want != "" && !bytes.Contains(result, []byte(want)) {
			return fmt.Errorf("missing expected response marker %q: %.500s", want, result)
		}
		if kind == "read_file" {
			var file struct {
				Structured protocol.FileResult `json:"structuredContent"`
			}
			if err := json.Unmarshal(result, &file); err != nil || file.Structured.Path != identity.seed || file.Structured.Encoding != "utf8" || file.Structured.Content != identity.seedContent || file.Structured.Size != int64(identity.fileBytes) || file.Structured.Truncated {
				return fmt.Errorf("file response body crossed clients or was incomplete: decode=%v path=%q size=%d content_bytes=%d", err, file.Structured.Path, file.Structured.Size, len(file.Structured.Content))
			}
		}
		if kind == "resources/read" {
			var resource struct {
				Contents []struct {
					URI  string `json:"uri"`
					Text string `json:"text"`
				} `json:"contents"`
			}
			wantURI := "mcpc://mount/" + identity.mount + "/" + identity.seed
			if err := json.Unmarshal(result, &resource); err != nil || len(resource.Contents) != 1 || resource.Contents[0].URI != wantURI || resource.Contents[0].Text != identity.seedContent {
				return fmt.Errorf("resource response body crossed clients or was incomplete: decode=%v", err)
			}
		}
		if kind == "run_command" {
			var command struct {
				Structured struct {
					Stdout   string `json:"stdout"`
					ExitCode int    `json:"exit_code"`
				} `json:"structuredContent"`
			}
			if err := json.Unmarshal(result, &command); err != nil || command.Structured.ExitCode != 0 || strings.TrimSpace(command.Structured.Stdout) != want {
				return fmt.Errorf("command response crossed clients or failed: %.500s", result)
			}
		}
		return nil
	}
	return call
}

type mcpStressResult struct {
	status  int
	elapsed time.Duration
	err     error
}

func mcpStressPerform(client *http.Client, endpoint string, identity mcpStressIdentity, call mcpStressCall) (result mcpStressResult) {
	started := time.Now()
	defer func() { result.elapsed = time.Since(started) }()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": call.method, "params": call.params})
	if err != nil {
		result.err = err
		return
	}
	req, err := http.NewRequest(http.MethodPost, endpoint+"/mcp/"+identity.project, bytes.NewReader(body))
	if err != nil {
		result.err = err
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	req.Header.Set("Authorization", "Bearer "+identity.token)
	response, err := client.Do(req)
	if err != nil {
		result.err = err
		return
	}
	defer response.Body.Close()
	result.status = response.StatusCode
	data, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		result.err = err
		return
	}
	if result.status != http.StatusOK {
		result.err = fmt.Errorf("HTTP %d: %.500s", result.status, data)
		return
	}
	var rpc struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &rpc); err != nil || rpc.ID != 1 || len(rpc.Result) == 0 || (len(rpc.Error) > 0 && string(rpc.Error) != "null") {
		result.err = fmt.Errorf("invalid/error RPC: decode=%v body=%.500s", err, data)
		return
	}
	var tool struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(rpc.Result, &tool); err != nil || tool.IsError {
		result.err = fmt.Errorf("invalid/error tool result: decode=%v body=%.500s", err, data)
		return
	}
	result.err = call.check(rpc.Result)
	return
}

type mcpStressStats struct {
	count, failures, timeouts int
	statuses                  map[string]int
	latencies                 []time.Duration
}

func (s *mcpStressStats) add(result mcpStressResult) {
	s.count++
	if s.statuses == nil {
		s.statuses = make(map[string]int)
	}
	s.statuses[strconv.Itoa(result.status)]++
	s.latencies = append(s.latencies, result.elapsed)
	if result.err != nil {
		s.failures++
		var netErr net.Error
		if errors.Is(result.err, context.DeadlineExceeded) || (errors.As(result.err, &netErr) && netErr.Timeout()) {
			s.timeouts++
		}
	}
}

type mcpStressSummary struct {
	Count      int            `json:"count"`
	Successes  int            `json:"successes"`
	Failures   int            `json:"unexpected_errors"`
	Timeouts   int            `json:"timeouts"`
	HTTPStatus map[string]int `json:"http_status"`
	P50MS      float64        `json:"p50_ms"`
	P95MS      float64        `json:"p95_ms"`
	P99MS      float64        `json:"p99_ms"`
	MaxMS      float64        `json:"max_ms"`
}

func (s *mcpStressStats) summary() mcpStressSummary {
	sort.Slice(s.latencies, func(i, j int) bool { return s.latencies[i] < s.latencies[j] })
	percentile := func(fraction float64) float64 {
		if len(s.latencies) == 0 {
			return 0
		}
		index := max(0, int(math.Ceil(fraction*float64(len(s.latencies))))-1)
		return float64(s.latencies[index]) / float64(time.Millisecond)
	}
	return mcpStressSummary{s.count, s.count - s.failures, s.failures, s.timeouts, s.statuses, percentile(.5), percentile(.95), percentile(.99), percentile(1)}
}

type mcpStressRuntime struct {
	Goroutines int    `json:"goroutines"`
	HeapBytes  uint64 `json:"heap_bytes"`
}

func mcpStressRuntimeSnapshot() mcpStressRuntime {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return mcpStressRuntime{runtime.NumGoroutine(), memory.HeapAlloc}
}

func mcpStressUpdatePeak(peak *atomic.Int64, value int64) {
	for current := peak.Load(); value > current; current = peak.Load() {
		if peak.CompareAndSwap(current, value) {
			return
		}
	}
}

func mcpStressEnvInt(t *testing.T, key string, fallback, minimum, maximum int) int {
	t.Helper()
	value := os.Getenv(key)
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < minimum || parsed > maximum {
		t.Fatalf("%s must be an integer in [%d, %d], got %q", key, minimum, maximum, value)
	}
	return parsed
}
