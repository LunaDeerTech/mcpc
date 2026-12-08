package luna

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestProcessLogRollover(t *testing.T) {
	var log ringBuffer
	first := bytes.Repeat([]byte{'a'}, MaxLogBytes-5)
	_, _ = log.Write(first)
	_, _ = log.Write([]byte("123456789"))
	data, next, oldest, more := log.read(0, 4)
	if string(data) != "aaaa" || oldest != 4 || next != 8 || !more {
		t.Fatalf("stale cursor: %q %d %d %v", data, next, oldest, more)
	}
	data, next, _, more = log.read(MaxLogBytes-5, 9)
	if string(data) != "123456789" || next != MaxLogBytes+4 || more {
		t.Fatalf("wrapped page: %q %d %v", data, next, more)
	}
	_, _ = log.Write(bytes.Repeat([]byte{'x'}, MaxLogBytes+7))
	data, next, oldest, more = log.read(math.MaxUint64, 12)
	if len(data) != 0 || next != 2*MaxLogBytes+11 || oldest != MaxLogBytes+11 || more {
		t.Fatalf("future cursor: %d %d %d %v", len(data), next, oldest, more)
	}
	chunk := make([]byte, 32<<10)
	if alloc := testing.AllocsPerRun(20, func() { _, _ = log.Write(chunk) }); alloc != 0 {
		t.Fatalf("steady writes allocate %v times", alloc)
	}
}

func TestProcessHistoryEvictsOnlyFinishedRecords(t *testing.T) {
	r := NewRuntime()
	defer r.Close()
	now := time.Now()
	r.processes["running"] = &managedProcess{}
	complete := func(id string, ts time.Time, retained int) {
		r.processes[id] = &managedProcess{}
		r.completed = append(r.completed, completedProcess{id: id, finished: ts, retained: retained})
		r.historyBytes += retained
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	complete("expired", now.Add(-processHistoryTTL), 1)
	for i := 0; i < maxCompletedProcesses+1; i++ {
		complete(strconv.Itoa(i), now, 1)
	}
	r.pruneHistoryLocked(now)
	if len(r.completed) != maxCompletedProcesses || r.processes["expired"] != nil || r.processes["0"] != nil || r.processes["running"] == nil {
		t.Fatal("wrong records evicted for age/count")
	}
	complete("latest", now, maxCompletedLogBytes)
	r.pruneHistoryLocked(now)
	if len(r.completed) != 1 || r.completed[0].id != "latest" || r.processes["running"] == nil {
		t.Fatal("log memory budget not enforced")
	}
}

func TestCommandLogFixture(t *testing.T) {
	switch os.Getenv("MCPC_LOG_FIXTURE") {
	case "exit":
		_, _ = io.WriteString(os.Stdout, strings.Repeat("x", MaxCommandOut+8192))
		_, _ = io.WriteString(os.Stderr, "finished")
		os.Exit(17)
	case "timeout":
		_, _ = io.WriteString(os.Stdout, "started")
		_, _ = io.WriteString(os.Stderr, "last diagnostic")
		time.Sleep(10 * time.Second)
		os.Exit(17)
	default:
		t.Skip("subprocess fixture")
	}
}

func TestCommandAndManagedProcessResults(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := "'" + strings.ReplaceAll(exe, "'", "'\"'\"'") + "' -test.run=^TestCommandLogFixture$"
	if runtime.GOOS == "windows" {
		cmd = "\"" + exe + "\" -test.run=TestCommandLogFixture"
	}
	r := NewRuntime()
	defer r.Close()
	dir := t.TempDir()
	env := map[string]string{"MCPC_LOG_FIXTURE": "exit"}
	limited, err := r.runCommand(t.Context(), dir, protocol.RunCommandRequest{Command: cmd, Env: env})
	if err != nil || limited.ExitCode != 17 || !limited.Truncated || len(limited.Stdout) != MaxCommandOut || limited.Stderr != "finished" {
		t.Fatalf("command output limit/exit: %v", err)
	}
	p, err := r.startProcess("p", "m", dir, protocol.StartProcessRequest{Command: cmd, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.processes[p.ID].done:
	case <-time.After(10 * time.Second):
		t.Fatal("process not finished")
	}
	info := r.listProcesses("p", "m")[0]
	if !p.Running || info.Running || info.FinishedAt == nil || info.ExitCode == nil || *info.ExitCode != 17 {
		t.Fatalf("start=%+v final=%+v", p, info)
	}
	final, err := r.readProcessOutput("p", "m", protocol.ProcessOutputRequest{ProcessID: p.ID, Limit: MaxLogBytes})
	if err != nil {
		t.Fatal(err)
	}
	data := final.(map[string]any)
	if len(data["content"].(string)) != MaxCommandOut+8192 || data["exit_code"] != 17 {
		t.Fatal("final output incomplete")
	}
	env["MCPC_LOG_FIXTURE"] = "timeout"
	request, _ := json.Marshal(protocol.RunCommandRequest{Command: cmd, Env: env, Timeout: 2})
	response := r.Handle(context.Background(), "run_command", protocol.Request{MountPath: dir, Permissions: map[string]bool{"execute": true}, Payload: request})
	var timeout protocol.CommandResult
	if response.OK || response.Code != "TIMEOUT" || json.Unmarshal(response.Payload, &timeout) != nil || !timeout.TimedOut || timeout.ExitCode != -1 || timeout.Stdout != "started" || timeout.Stderr != "last diagnostic" {
		t.Fatalf("timeout result: %+v", response)
	}
}
