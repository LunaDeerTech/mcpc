package terra

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	lunaclient "github.com/LunaDeerTech/mcpc/internal/luna"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// The managed process is this same test binary, so the stress test works in
// minimal Docker images without Python, Node, or another HTTP server installed.
func TestMCPStressProcessHelper(t *testing.T) {
	if os.Getenv("MCPC_STRESS_PROCESS_HELPER") != "1" {
		t.Skip("managed HTTP subprocess helper")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("PORT"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("mcpc-process-stress-ready")
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Println("mcpc-process-stress-request", r.Method)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "mcpc-process-stress-ok")
	})}
	defer server.Close()
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		t.Fatal(err)
	}
}

type processStressIdentity struct {
	project, mount, token string
	process               protocol.ProcessInfo
	tunnelURL             string
}

type processStressStats struct {
	mu           sync.Mutex
	requests     map[string]int
	statuses     map[int]int
	toolErrors   map[string]int
	expected     map[string]int
	failures     []string
	failureCount int
	durations    []float64
	transportErr int
	rpcErr       int
	publicGETs   int
	publicErrors int
}

func processStressInt(t *testing.T, key string, fallback, maximum int) int {
	t.Helper()
	if value := os.Getenv(key); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > maximum {
			t.Fatalf("%s must be between 1 and %d", key, maximum)
		}
		return n
	}
	return fallback
}

func (s *processStressStats) fail(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failureCount++
	if len(s.failures) < 20 {
		s.failures = append(s.failures, fmt.Sprintf(format, args...))
	}
}

func (s *processStressStats) call(ctx context.Context, client *http.Client, endpoint string, who processStressIdentity, tool string, args map[string]any, expected string) json.RawMessage {
	started := time.Now()
	s.mu.Lock()
	s.requests[tool]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.durations = append(s.durations, float64(time.Since(started).Microseconds())/1000)
		s.mu.Unlock()
	}()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/mcp/"+who.project, bytes.NewReader(body))
	if err != nil {
		s.fail("%s: build request: %v", tool, err)
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+who.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	response, err := client.Do(req)
	if err != nil {
		s.mu.Lock()
		s.transportErr++
		s.mu.Unlock()
		s.fail("%s: HTTP transport: %v", tool, err)
		return nil
	}
	data, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	s.mu.Lock()
	s.statuses[response.StatusCode]++
	s.mu.Unlock()
	if response.StatusCode != http.StatusOK || readErr != nil {
		s.fail("%s: HTTP %d read=%v", tool, response.StatusCode, readErr)
		return nil
	}
	var rpc struct {
		ID     int             `json:"id"`
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &rpc); err != nil || rpc.ID != 1 || len(rpc.Error) != 0 {
		s.mu.Lock()
		s.rpcErr++
		s.mu.Unlock()
		s.fail("%s: invalid JSON-RPC response: %s", tool, data)
		return nil
	}
	if rpc.Result.IsError {
		message := ""
		for _, item := range rpc.Result.Content {
			message += item.Text
		}
		code, _, _ := strings.Cut(message, ":")
		s.mu.Lock()
		s.toolErrors[code]++
		accepted := expected != "" && strings.Contains(message, expected)
		if accepted {
			s.expected[expected]++
		}
		s.mu.Unlock()
		if !accepted {
			s.fail("%s: unexpected tool error %s", tool, message)
		}
		return nil
	}
	return rpc.Result.StructuredContent
}

// Opt-in: MCPC_STRESS=1 go test ./internal/terra -run '^TestMCPProcessStress$'
// This uses real HTTP MCP requests, a real enrolled Luna, managed OS processes,
// loopback HTTP fetching and the public tunnel proxy, all on temporary fixtures.
func TestMCPProcessStress(t *testing.T) {
	if os.Getenv("MCPC_STRESS") != "1" {
		t.Skip("set MCPC_STRESS=1 to run process/tunnel mixed load")
	}
	observers := processStressInt(t, "MCPC_PROCESS_OBSERVERS", 48, 512)
	rounds := processStressInt(t, "MCPC_PROCESS_ROUNDS", 12, 1000)
	lifecycleWorkers := processStressInt(t, "MCPC_PROCESS_LIFECYCLE_WORKERS", 4, 6)
	stats := &processStressStats{requests: map[string]int{}, statuses: map[int]int{}, toolErrors: map[string]int{}, expected: map[string]int{}}
	started := time.Now()
	recovered := false
	resources := make(map[string]chaosStressResourceSnapshot)
	defer func() {
		stats.mu.Lock()
		defer stats.mu.Unlock()
		sort.Float64s(stats.durations)
		percentile := func(p float64) float64 {
			if len(stats.durations) == 0 {
				return 0
			}
			return stats.durations[int(float64(len(stats.durations)-1)*p)]
		}
		summary, _ := json.Marshal(map[string]any{"scenario": "managed_process_http_tunnels", "projects": 2, "lifecycle_workers": lifecycleWorkers, "observer_workers": observers, "rounds": rounds, "mcp_requests": len(stats.durations), "total_http_requests": len(stats.durations) + stats.publicGETs, "requests_by_tool": stats.requests, "http_statuses": stats.statuses, "tool_errors": stats.toolErrors, "expected_errors": stats.expected, "transport_errors": stats.transportErr, "rpc_errors": stats.rpcErr, "public_tunnel_gets": stats.publicGETs, "public_tunnel_errors": stats.publicErrors, "duration_seconds": time.Since(started).Seconds(), "p50_ms": percentile(.50), "p95_ms": percentile(.95), "p99_ms": percentile(.99), "max_ms": percentile(1), "recovered": recovered, "failure_count": stats.failureCount, "failures": stats.failures, "resources": resources})
		t.Logf("PROCESS_STRESS_SUMMARY %s", summary)
		for _, failure := range stats.failures {
			t.Error(failure)
		}
	}()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	publicURL := "http://" + listener.Addr().String()
	s, err := New(Config{PublicURL: publicURL, AdminPassword: "stress-secret", DataPath: filepath.Join(t.TempDir(), "process-stress.db")})
	if err != nil {
		listener.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	httpServer := &http.Server{Handler: s.Handler()}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	enrollment, err := s.store.CreateLuna("process-stress-luna")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.SetLunaKeepAwake(enrollment.Luna.ID, "off"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	luna, err := lunaclient.Enroll(ctx, publicURL, enrollment.Token, filepath.Join(t.TempDir(), "luna.json"), "process-stress")
	if err != nil {
		t.Fatal(err)
	}
	lunaCtx, stopLuna := context.WithCancel(context.Background())
	lunaDone := make(chan error, 1)
	go func() { lunaDone <- luna.Run(lunaCtx) }()
	t.Cleanup(func() {
		stopLuna()
		select {
		case err := <-lunaDone:
			if err != nil {
				t.Errorf("Luna stopped: %v", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("Luna cleanup hung")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for !s.broker.HasCapability(enrollment.Luna.ID, "tunnel_proxy") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !s.broker.HasCapability(enrollment.Luna.ID, "tunnel_proxy") {
		t.Fatal("Luna did not connect")
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{MaxIdleConns: observers + lifecycleWorkers + 16, MaxIdleConnsPerHost: observers + lifecycleWorkers + 16}}
	t.Cleanup(client.CloseIdleConnections)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := "exec '" + strings.ReplaceAll(executable, "'", "'\\''") + "' -test.run='^TestMCPStressProcessHelper$' -test.timeout=10m"
	call := func(who processStressIdentity, name string, args map[string]any, expected string) json.RawMessage {
		return stats.call(ctx, client, publicURL, who, name, args, expected)
	}
	startProcess := func(who processStressIdentity, expected string) protocol.ProcessInfo {
		raw := call(who, "start_process", map[string]any{"mount_id": who.mount, "command": command, "env": map[string]string{"MCPC_STRESS_PROCESS_HELPER": "1"}}, expected)
		var process protocol.ProcessInfo
		if raw != nil {
			if err := json.Unmarshal(raw, &process); err != nil || process.ID == "" || process.ProjectID != who.project || process.MountID != who.mount || !process.Running {
				stats.fail("start_process: invalid or cross-project result: %s", raw)
			}
		}
		return process
	}
	waitProcess := func(process protocol.ProcessInfo) bool {
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", process.Port), 50*time.Millisecond)
			if err == nil {
				connection.Close()
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		stats.fail("managed process did not listen within 8 seconds")
		return false
	}
	identities := make([]processStressIdentity, 2)
	for i := range identities {
		project, err := s.store.CreateProject(fmt.Sprintf("process-project-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		mount, err := s.store.AddMountWithMetadata(project.ID, enrollment.Luna.ID, t.TempDir(), "", "", true, true, true, true, true)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := s.auth.IssueMCPToken(project.ID)
		if err != nil {
			t.Fatal(err)
		}
		who := processStressIdentity{project: project.ID, mount: mount.ID, token: token}
		who.process = startProcess(who, "")
		if who.process.ID == "" || !waitProcess(who.process) {
			t.Fatal("failed to start initial process")
		}
		raw := call(who, "create_tunnel", map[string]any{"mount_id": who.mount, "process_id": who.process.ID}, "")
		var tunnel struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(raw, &tunnel)
		who.tunnelURL = tunnel.URL
		identities[i] = who
	}
	// Hold every successful start until all contenders finish. With two baseline
	// processes and an eight-process limit, exactly six of these sixteen win.
	const contenders = 16
	const limitError = "OPERATION_FAILED: maximum process count reached"
	var overflowMu sync.Mutex
	type ownedProcess struct {
		who     processStressIdentity
		process protocol.ProcessInfo
	}
	var overflow []ownedProcess
	var wg sync.WaitGroup
	barrier := make(chan struct{})
	for i := range contenders {
		wg.Go(func() {
			<-barrier
			who := identities[i%len(identities)]
			process := startProcess(who, limitError)
			if process.ID != "" {
				overflowMu.Lock()
				overflow = append(overflow, ownedProcess{who, process})
				overflowMu.Unlock()
			}
		})
	}
	close(barrier)
	wg.Wait()
	if len(overflow) != lunaclient.MaxProcesses-len(identities) || stats.expected[limitError] != contenders-len(overflow) {
		stats.fail("process limit: started=%d expected_errors=%d", len(overflow), stats.expected[limitError])
	}
	for _, item := range overflow {
		call(item.who, "stop_process", map[string]any{"mount_id": item.who.mount, "process_id": item.process.ID}, "")
	}
	// A valid token for another project must not access a process or mount.
	for i, who := range identities {
		other := identities[(i+1)%len(identities)]
		if raw := call(who, "read_process_output", map[string]any{"mount_id": who.mount, "process_id": other.process.ID}, "OPERATION_FAILED: process not found"); raw != nil {
			stats.fail("read_process_output allowed another project's process")
		}
		if raw := call(who, "list_processes", map[string]any{"mount_id": other.mount}, "PERMISSION_DENIED: mount is not part of this project"); raw != nil {
			stats.fail("list_processes allowed another project's mount")
		}
	}
	validateFetch := func(raw json.RawMessage, head bool) {
		if raw == nil {
			return
		}
		var result protocol.HTTPResult
		if err := json.Unmarshal(raw, &result); err != nil || result.StatusCode != 200 || (!head && result.Content != "mcpc-process-stress-ok") {
			stats.fail("http_fetch: wrong response %s", raw)
		}
	}
	validateProcesses := func(who processStressIdentity, raw json.RawMessage) {
		if raw == nil {
			return
		}
		var processes []protocol.ProcessInfo
		// MCP wraps array outputs to keep structuredContent a JSON object.
		if err := json.Unmarshal(raw, &processes); err != nil {
			var wrapped struct {
				Result []protocol.ProcessInfo `json:"result"`
			}
			if err := json.Unmarshal(raw, &wrapped); err != nil {
				stats.fail("list_processes: invalid response %s", raw)
				return
			}
			processes = wrapped.Result
		}
		if len(processes) == 0 {
			stats.fail("list_processes returned no baseline process")
			return
		}
		for _, process := range processes {
			if process.ProjectID != who.project || process.MountID != who.mount {
				stats.fail("list_processes crossed project isolation")
			}
		}
	}
	runtime.GC()
	resources["before"] = chaosStressResources()
	barrier = make(chan struct{})
	for i := range lifecycleWorkers {
		wg.Go(func() {
			<-barrier
			who := identities[i%len(identities)]
			for range rounds {
				process := startProcess(who, "")
				if process.ID == "" {
					return
				}
				if waitProcess(process) {
					validateFetch(call(who, "http_fetch", map[string]any{"mount_id": who.mount, "process_id": process.ID, "path": "/"}, ""), false)
					raw := call(who, "create_tunnel", map[string]any{"mount_id": who.mount, "process_id": process.ID}, "")
					var tunnel struct {
						ID      string `json:"tunnel_id"`
						Project string `json:"project_id"`
					}
					if raw != nil && (json.Unmarshal(raw, &tunnel) != nil || tunnel.ID == "" || tunnel.Project != who.project) {
						stats.fail("create_tunnel returned invalid or cross-project result")
					}
					if tunnel.ID != "" {
						call(who, "close_tunnel", map[string]any{"tunnel_id": tunnel.ID}, "")
					}
				}
				call(who, "read_process_output", map[string]any{"mount_id": who.mount, "process_id": process.ID, "limit": 4096}, "")
				call(who, "stop_process", map[string]any{"mount_id": who.mount, "process_id": process.ID}, "")
			}
		})
	}
	for i := range observers {
		wg.Go(func() {
			<-barrier
			who := identities[i%len(identities)]
			for j := range rounds * 4 {
				switch (i + j) % 6 {
				case 0:
					validateProcesses(who, call(who, "list_processes", map[string]any{"mount_id": who.mount}, ""))
				case 1:
					call(who, "read_process_output", map[string]any{"mount_id": who.mount, "process_id": who.process.ID, "limit": 4096}, "")
				case 2, 3:
					head := (i+j)%6 == 3
					method := "GET"
					if head {
						method = "HEAD"
					}
					validateFetch(call(who, "http_fetch", map[string]any{"mount_id": who.mount, "process_id": who.process.ID, "path": "/", "method": method}, ""), head)
				case 4:
					raw := call(who, "list_tunnels", map[string]any{}, "")
					var listed struct {
						Project string `json:"project_id"`
						Tunnels []struct {
							Project string `json:"project_id"`
						} `json:"tunnels"`
					}
					if raw != nil {
						if json.Unmarshal(raw, &listed) != nil || listed.Project != who.project {
							stats.fail("list_tunnels returned invalid or cross-project result")
						}
						for _, tunnel := range listed.Tunnels {
							if tunnel.Project != who.project {
								stats.fail("list_tunnels crossed project isolation")
							}
						}
					}
				case 5:
					if who.tunnelURL == "" {
						stats.fail("missing baseline tunnel URL")
						continue
					}
					req, _ := http.NewRequestWithContext(ctx, http.MethodGet, who.tunnelURL, nil)
					stats.mu.Lock()
					stats.publicGETs++
					stats.mu.Unlock()
					response, err := client.Do(req)
					if err != nil {
						stats.mu.Lock()
						stats.publicErrors++
						stats.transportErr++
						stats.mu.Unlock()
						stats.fail("public tunnel GET failed: %v", err)
						continue
					}
					data, readErr := io.ReadAll(response.Body)
					response.Body.Close()
					stats.mu.Lock()
					stats.statuses[response.StatusCode]++
					stats.mu.Unlock()
					if readErr != nil || response.StatusCode != 200 || string(data) != "mcpc-process-stress-ok" {
						stats.mu.Lock()
						stats.publicErrors++
						stats.mu.Unlock()
						stats.fail("public tunnel GET: status=%d read=%v", response.StatusCode, readErr)
					}
				}
			}
		})
	}
	close(barrier)
	wg.Wait()
	resources["load"] = chaosStressResources()
	// Keep baseline upstream processes alive while checking for retained idle
	// tunnel streams. Stopping them first would conceal a connection leak.
	client.CloseIdleConnections()
	time.Sleep(2 * time.Second)
	runtime.GC()
	resources["drain"] = chaosStressResources()
	if path := os.Getenv("MCPC_STRESS_HEAP_PROFILE"); path != "" {
		profile, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := pprof.WriteHeapProfile(profile); err != nil {
			t.Error(err)
		}
		if err := profile.Close(); err != nil {
			t.Error(err)
		}
	}
	// All short-lived work has stopped. A fresh process and MCP HTTP request
	// must still work, without restarting Terra or the real Luna client.
	beforeRecovery := stats.failureCount
	process := startProcess(identities[0], "")
	if process.ID != "" && waitProcess(process) {
		validateFetch(call(identities[0], "http_fetch", map[string]any{"mount_id": identities[0].mount, "process_id": process.ID, "path": "/"}, ""), false)
		call(identities[0], "stop_process", map[string]any{"mount_id": identities[0].mount, "process_id": process.ID}, "")
		recovered = stats.failureCount == beforeRecovery
	}
	for _, who := range identities {
		call(who, "stop_process", map[string]any{"mount_id": who.mount, "process_id": who.process.ID}, "")
		validateProcesses(who, call(who, "list_processes", map[string]any{"mount_id": who.mount}, ""))
	}
}
