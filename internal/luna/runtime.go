package luna

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/LunaDeerTech/mcpc/internal/computer"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/google/uuid"
)

const (
	MaxFileBytes  = 1 << 20
	MaxHTTPBytes  = protocol.MaxHTTPFetchBytes
	MaxCommandOut = 512 << 10
	MaxLogBytes   = 4 << 20
	MaxProcesses  = 8
)

type Runtime struct {
	processChanged chan struct{}
	mu             sync.RWMutex
	writeMu        sync.Mutex
	processes      map[string]*managedProcess
	computer       *computer.Controller
	running        int
	completed      []completedProcess
	historyBytes   int
	historyTimer   *time.Timer
	closed         bool
}

type managedProcess struct {
	info   protocol.ProcessInfo
	cmd    *exec.Cmd
	stdout *ringBuffer
	stderr *ringBuffer
	done   chan struct{}
	mu     sync.RWMutex
}

func NewRuntime() *Runtime {
	return &Runtime{processes: make(map[string]*managedProcess), computer: computer.New(), processChanged: make(chan struct{}, 1)}
}

// Close terminates all managed process groups. It is called when the Luna
// service exits so child processes cannot outlive their owning agent.
func (r *Runtime) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	if r.historyTimer != nil {
		r.historyTimer.Stop()
	}
	processes := make([]*managedProcess, 0, len(r.processes))
	for _, p := range r.processes {
		processes = append(processes, p)
	}
	r.mu.Unlock()
	for _, p := range processes {
		p.mu.RLock()
		running := p.info.Running
		cmd := p.cmd
		p.mu.RUnlock()
		if running {
			killProcessGroup(cmd)
			select {
			case <-p.done:
			case <-time.After(2 * time.Second):
			}
		}
	}
}

// Snapshot returns a copy of the currently managed process list for the
// reverse channel's reconnect snapshot.
func (r *Runtime) Snapshot(projectID, mountID string) []protocol.ProcessInfo {
	return r.listProcesses(projectID, mountID)
}

func (r *Runtime) TunnelTarget(projectID, mountID, processID string) (int, error) {
	r.mu.RLock()
	p := r.processes[processID]
	r.mu.RUnlock()
	if p == nil {
		return 0, errors.New("process not found")
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.info.ProjectID != projectID || p.info.MountID != mountID || !p.info.Running || p.info.Port <= 0 {
		return 0, errors.New("process not found")
	}
	return p.info.Port, nil
}

func (r *Runtime) Handle(ctx context.Context, operation string, req protocol.Request) protocol.Response {
	if permission := requiredPermission(operation); permission != "" && !req.Permissions[permission] {
		return failure("PERMISSION_DENIED", "operation is not enabled for this mount")
	}
	if requiredPermission(operation) == "computer_use" {
		if req.ProjectID == "" || req.MountID == "" {
			return failure("INVALID_MOUNT", "project and mount identity are required for computer use")
		}
		var request protocol.ComputerRequest
		if err := decode(req.Payload, &request); err != nil {
			return failure("INVALID_ARGUMENT", err.Error())
		}
		result, err := r.computer.Handle(ctx, operation, request)
		if err != nil {
			return failure(errorCode(err), err.Error())
		}
		data, err := json.Marshal(result)
		if err != nil {
			return failure("ENCODE_ERROR", err.Error())
		}
		return protocol.Response{OK: true, Payload: data}
	}
	if req.MountPath == "" && operation != "list_processes" && operation != "list_mounts" {
		return failure("INVALID_MOUNT", "mount path is required")
	}
	if req.MountPath != "" && !filepath.IsAbs(req.MountPath) {
		return failure("PATH_OUTSIDE_MOUNT", "mount path must be absolute")
	}
	var payload any
	var err error
	switch operation {
	case "list_mounts":
		payload = map[string]any{"mount_id": req.MountID, "path": req.MountPath}
	case "list_directory":
		var p protocol.DirectoryRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.listDirectory(ctx, req.MountPath, p)
		}
	case "stat_path":
		var p protocol.PathRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.statPath(req.MountPath, p.Path)
		}
	case "read_file":
		var p protocol.FileReadRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.readFile(ctx, req.MountPath, p)
		}
	case "search_files":
		var p protocol.SearchRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.searchFiles(ctx, req.MountPath, p)
		}
	case "write_file":
		var p protocol.FileWriteRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.writeFile(ctx, req.MountPath, p)
		}
	case "apply_patch":
		var p protocol.PatchRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.applyPatch(ctx, req.MountPath, p)
		}
	case "create_directory":
		var p protocol.PathRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.createDirectory(req.MountPath, p.Path)
		}
	case "copy_path":
		var p protocol.MoveCopyRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.copyPath(ctx, req.MountPath, p)
		}
	case "move_path":
		var p protocol.MoveCopyRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.movePath(req.MountPath, p)
		}
	case "delete_path":
		var p protocol.PathRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.deletePath(req.MountPath, p.Path)
		}
	case "run_command":
		var p protocol.RunCommandRequest
		err = decode(req.Payload, &p)
		if err == nil {
			result, commandErr := r.runCommand(ctx, req.MountPath, p)
			if result != nil && result.TimedOut && errors.Is(commandErr, context.DeadlineExceeded) {
				response := failure("TIMEOUT", commandErr.Error())
				response.Payload, _ = json.Marshal(result)
				return response
			}
			payload, err = result, commandErr
		}
	case "start_process":
		var p protocol.StartProcessRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.startProcess(req.ProjectID, req.MountID, req.MountPath, p)
		}
	case "list_processes":
		payload = r.listProcesses(req.ProjectID, req.MountID)
	case "read_process_output":
		var p protocol.ProcessOutputRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.readProcessOutput(req.ProjectID, req.MountID, p)
		}
	case "stop_process":
		var p protocol.StopProcessRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.stopProcess(req.ProjectID, req.MountID, p.ProcessID)
		}
	case "http_fetch":
		var p protocol.HTTPFetchRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.httpFetch(ctx, req.ProjectID, req.MountID, p)
		}
	case "resolve_tunnel_target":
		var p protocol.ProcessOutputRequest
		err = decode(req.Payload, &p)
		if err == nil {
			var port int
			port, err = r.TunnelTarget(req.ProjectID, req.MountID, p.ProcessID)
			if err == nil {
				payload = map[string]any{"process_id": p.ProcessID, "port": port}
			}
		}
	default:
		return failure("UNKNOWN_OPERATION", operation)
	}
	if err != nil {
		return failure(errorCode(err), err.Error())
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return failure("ENCODE_ERROR", err.Error())
	}
	return protocol.Response{OK: true, Payload: data}
}

func requiredPermission(operation string) string {
	switch operation {
	case "computer_status", "computer_screenshot", protocol.ComputerScreenshotRegion, "computer_action", protocol.ComputerActionObserve:
		return "computer_use"
	case "list_directory", "stat_path", "read_file", "search_files":
		return "read"
	case "write_file", "apply_patch", "create_directory", "copy_path", "move_path", "delete_path":
		return "write"
	case "run_command", "start_process", "list_processes", "read_process_output", "stop_process":
		return "execute"
	case "http_fetch":
		return "http_fetch"
	case "resolve_tunnel_target":
		return "tunnel"
	default:
		return ""
	}
}

func decode(data json.RawMessage, target any) error {
	if len(data) == 0 {
		data = []byte(`{}`)
	}
	return json.Unmarshal(data, target)
}

func failure(code, message string) protocol.Response {
	return protocol.Response{OK: false, Code: code, Message: message}
}

func errorCode(err error) string {
	switch {
	case errors.Is(err, computer.ErrInvalidArgument):
		return "INVALID_ARGUMENT"
	case errors.Is(err, computer.ErrUnavailable):
		return "DESKTOP_UNAVAILABLE"
	case errors.Is(err, context.Canceled):
		return "CANCELED"
	case errors.Is(err, fs.ErrNotExist):
		return "NOT_FOUND"
	case errors.Is(err, fs.ErrPermission):
		return "PERMISSION_DENIED"
	case errors.Is(err, context.DeadlineExceeded):
		return "TIMEOUT"
	case strings.Contains(err.Error(), "outside mount"), strings.Contains(err.Error(), "path escapes from parent"), strings.Contains(err.Error(), "outside root"):
		return "PATH_OUTSIDE_MOUNT"
	case strings.Contains(err.Error(), "conflict"):
		return "CONFLICT"
	default:
		return "OPERATION_FAILED"
	}
}

func openRoot(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("mount path must be absolute")
	}
	return os.OpenRoot(filepath.Clean(path))
}

func cleanRelative(path string) (string, error) {
	if path == "" {
		return ".", nil
	}
	if filepath.IsAbs(path) || filepath.VolumeName(path) != "" {
		return "", errors.New("path is outside mount")
	}
	clean := filepath.Clean(filepath.FromSlash(path))
	if !filepath.IsLocal(clean) {
		return "", errors.New("path is outside mount")
	}
	return clean, nil
}

func canonicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(resolved)
}

func (r *Runtime) statPath(rootPath, path string) (any, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(path)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(rel)
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": path, "name": info.Name(), "size": info.Size(), "directory": info.IsDir(), "mode": info.Mode().String(), "modified_at": info.ModTime().UTC()}, nil
}

func (r *Runtime) readFile(ctx context.Context, rootPath string, req protocol.FileReadRequest) (*protocol.FileResult, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(req.Path)
	if err != nil {
		return nil, err
	}
	if req.Offset < 0 {
		return nil, errors.New("offset must be non-negative")
	}
	// Reject special files before opening: opening a named pipe may otherwise
	// block waiting for a writer. Recheck the actual opened file below.
	if info, err := root.Stat(rel); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, errors.New("read_file requires a regular file")
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("read_file requires a regular file")
	}
	limit := req.Limit
	if limit <= 0 || limit > MaxFileBytes {
		limit = MaxFileBytes
	}

	// Hash the same open file, including exactly the bytes returned to the
	// caller. Reopening the path could select a newer atomic replacement.
	h := sha256.New()
	source := fileContextReader{ctx, f}
	var reader io.Reader = source
	if req.OmitSHA256 {
		if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
			return nil, err
		}
	} else {
		if _, err := io.Copy(h, io.LimitReader(source, req.Offset)); err != nil {
			return nil, err
		}
		reader = io.TeeReader(source, h)
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	result := &protocol.FileResult{Path: req.Path, Size: info.Size(), Truncated: int64(len(data)) > limit}
	if result.Truncated {
		data = data[:limit]
		result.NextOffset = req.Offset + limit
	}
	if !req.OmitSHA256 {
		if result.Truncated {
			if _, err := io.Copy(h, source); err != nil {
				return nil, err
			}
		}
		result.SHA256 = hex.EncodeToString(h.Sum(nil))
	}
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.ModTime().Equal(after.ModTime()) || info.Size() != after.Size() {
		return nil, errors.New("conflict: file changed during read")
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8Valid(data) {
		result.Encoding = "base64"
		result.Content = base64.StdEncoding.EncodeToString(data)
	} else {
		result.Encoding = "utf8"
		result.Content = string(data)
	}
	return result, nil
}

func utf8Valid(data []byte) bool {
	return !bytes.Contains(data, []byte{0xff, 0xfe}) && utf8.Valid(data)
}

func (r *Runtime) writeFile(ctx context.Context, rootPath string, req protocol.FileWriteRequest) (any, error) {
	// Serialize writes within one Luna so expected_sha256 behaves as a
	// compare-and-swap operation for concurrent MCP requests.
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(req.Path)
	if err != nil || rel == "." {
		return nil, errors.New("invalid file path")
	}
	mode := os.FileMode(0600)
	if info, statErr := root.Stat(rel); statErr == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("write_file requires a regular file")
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return nil, statErr
	}
	if req.ExpectedSHA256 != "" {
		current, err := root.Open(rel)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errors.New("conflict: expected file no longer exists")
		}
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		_, err = io.Copy(h, fileContextReader{ctx, current})
		current.Close()
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), req.ExpectedSHA256) {
			return nil, errors.New("conflict: expected sha256 does not match")
		}
	}
	var data []byte
	if strings.EqualFold(req.Encoding, "base64") {
		data, err = base64.StdEncoding.DecodeString(req.Content)
	} else {
		data = []byte(req.Content)
	}
	if err != nil {
		return nil, fmt.Errorf("decode content: %w", err)
	}
	if len(data) > MaxFileBytes {
		return nil, errors.New("file content exceeds 1 MiB limit")
	}
	parent := filepath.Dir(rel)
	if req.CreateParents {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return nil, err
		}
	}
	parentRoot, err := root.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	defer parentRoot.Close()
	tmpBase := ".mcpc-write-" + strings.ReplaceAll(fmt.Sprint(time.Now().UnixNano()), "-", "")
	tmp, err := parentRoot.OpenFile(tmpBase, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer parentRoot.Remove(tmpBase)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := parentRoot.Rename(tmpBase, filepath.Base(rel)); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return map[string]any{"path": req.Path, "size": len(data), "sha256": hex.EncodeToString(sum[:])}, nil
}

func (r *Runtime) applyPatch(ctx context.Context, rootPath string, req protocol.PatchRequest) (any, error) {
	path, hunks, err := parsePatch(req.Patch)
	if err != nil {
		return nil, err
	}
	read, err := r.readFile(ctx, rootPath, protocol.FileReadRequest{Path: path, Limit: MaxFileBytes})
	if err != nil {
		return nil, err
	}
	if read.Truncated {
		return nil, errors.New("patch file exceeds 1 MiB limit")
	}
	if read.Encoding != "utf8" {
		return nil, errors.New("patch only supports UTF-8 text files")
	}
	originalSHA256 := read.SHA256
	if req.ExpectedSHA256 != "" && !strings.EqualFold(req.ExpectedSHA256, originalSHA256) {
		return nil, errors.New("conflict: expected sha256 does not match")
	}
	content, err := applyHunks(read.Content, hunks)
	if err != nil {
		return nil, err
	}
	_, err = r.writeFile(ctx, rootPath, protocol.FileWriteRequest{Path: path, Content: content, ExpectedSHA256: originalSHA256, CreateParents: false})
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": path, "sha256": sha256String([]byte(content))}, nil
}

func (r *Runtime) createDirectory(rootPath, path string) (any, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(path)
	if err != nil || rel == "." {
		return nil, errors.New("invalid directory path")
	}
	if err := root.MkdirAll(rel, 0o755); err != nil {
		return nil, err
	}
	return map[string]any{"path": path}, nil
}

func pathIsDescendant(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (r *Runtime) movePath(rootPath string, req protocol.MoveCopyRequest) (any, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	source, err := cleanRelative(req.Source)
	if err != nil {
		return nil, err
	}
	target, err := cleanRelative(req.Target)
	if err != nil || target == "." {
		return nil, errors.New("invalid target path")
	}
	if err := root.Rename(source, target); err != nil {
		return nil, err
	}
	return map[string]any{"source": req.Source, "target": req.Target}, nil
}

func (r *Runtime) deletePath(rootPath, path string) (any, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(path)
	if err != nil || rel == "." {
		return nil, errors.New("invalid delete path")
	}
	if err := root.RemoveAll(rel); err != nil {
		return nil, err
	}
	return map[string]any{"path": path}, nil
}

func (r *Runtime) runCommand(ctx context.Context, rootPath string, req protocol.RunCommandRequest) (*protocol.CommandResult, error) {
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("command is required")
	}
	timeout := time.Duration(req.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if timeout > 15*time.Minute {
		timeout = 15 * time.Minute
	}
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := commandCtx.Err(); err != nil {
		return nil, err
	}
	cwd, err := cleanRelative(req.CWD)
	if err != nil {
		return nil, err
	}
	if err := validateRootCWD(root, cwd); err != nil {
		return nil, err
	}
	absoluteCWD := rootPath
	if cwd != "." {
		absoluteCWD = filepath.Join(rootPath, cwd)
	}
	// Use an explicit cancellation watcher instead of exec.CommandContext's
	// single-process kill. On Unix, a command may spawn grandchildren; killing
	// the process group is required to keep those children from outliving the
	// synchronous request.
	cmd := shellCommand(context.Background(), req.Command)
	cmd.Dir = absoluteCWD
	cmd.Env = mergedEnv(req.Env)
	stdout := &limitedBuffer{limit: MaxCommandOut}
	stderr := &limitedBuffer{limit: MaxCommandOut}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cleanup, err := startShellCommand(cmd)
	if err != nil {
		return nil, err
	}
	waitDone := make(chan error, 1)
	go func() { err := cmd.Wait(); cleanup(); waitDone <- err }()
	timedOut := false
	select {
	case err = <-waitDone:
	case <-commandCtx.Done():
		timedOut = errors.Is(commandCtx.Err(), context.DeadlineExceeded)
		killProcessGroup(cmd)
		err = <-waitDone
	}
	result := &protocol.CommandResult{Stdout: stdout.data.String(), Stderr: stderr.data.String(), Truncated: stdout.truncated || stderr.truncated}
	if timedOut {
		result.TimedOut = true
		result.ExitCode = -1
		return result, context.DeadlineExceeded
	}
	if commandCtx.Err() != nil {
		return result, commandCtx.Err()
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		} else {
			return result, err
		}
	} else {
		result.ExitCode = 0
	}
	return result, nil
}

func environmentKey(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func mergedEnv(extra map[string]string) []string {
	values := make(map[string]string)
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if ok && key != "" {
			values[environmentKey(key)] = value
		}
	}
	for k, v := range extra {
		k = environmentKey(k)
		if k == "MCPC_LUNA_PRIVATE_KEY" || k == "MCPC_LUNA_TOKEN" || k == "" || strings.ContainsAny(k, "=\x00") {
			continue
		}
		values[k] = v
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func (r *Runtime) startProcess(projectID, mountID, rootPath string, req protocol.StartProcessRequest) (protocol.ProcessInfo, error) {
	if strings.TrimSpace(req.Command) == "" {
		return protocol.ProcessInfo{}, errors.New("command is required")
	}
	root, err := openRoot(rootPath)
	if err != nil {
		return protocol.ProcessInfo{}, err
	}
	cwd, err := cleanRelative(req.CWD)
	if err != nil {
		_ = root.Close()
		return protocol.ProcessInfo{}, err
	}
	if err := validateRootCWD(root, cwd); err != nil {
		_ = root.Close()
		return protocol.ProcessInfo{}, err
	}
	_ = root.Close()
	r.mu.Lock()
	if r.processes == nil {
		r.processes = make(map[string]*managedProcess)
	}
	if r.closed {
		r.mu.Unlock()
		return protocol.ProcessInfo{}, errors.New("runtime is closed")
	}
	if r.running >= MaxProcesses {
		r.mu.Unlock()
		return protocol.ProcessInfo{}, errors.New("maximum process count reached")
	}
	r.running++
	r.mu.Unlock()
	releaseSlot := true
	defer func() {
		if releaseSlot {
			r.mu.Lock()
			if r.running > 0 {
				r.running--
			}
			r.mu.Unlock()
		}
	}()
	port, err := allocatePort()
	if err != nil {
		return protocol.ProcessInfo{}, err
	}
	ctx := context.Background()
	cmd := shellCommand(ctx, req.Command)
	cmd.Dir = rootPath
	if cwd != "." {
		cmd.Dir = filepath.Join(rootPath, cwd)
	}
	cmd.Env = mergedEnv(req.Env)
	portEnv := req.PortEnv
	if portEnv == "" || strings.ContainsAny(portEnv, "=\x00") {
		portEnv = "PORT"
	}
	cmd.Env = setEnv(cmd.Env, portEnv, fmt.Sprint(port))
	id := "proc_" + uuid.NewString()
	stdout := &ringBuffer{}
	stderr := &ringBuffer{}
	// Wait drains both writers before publishing the process exit. Bound the
	// wait for open descriptors inherited by descendants of an exited shell.
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 2 * time.Second
	cleanup, err := startShellCommand(cmd)
	if err != nil {
		return protocol.ProcessInfo{}, err
	}
	started := time.Now().UTC()
	receipt := protocol.ProcessInfo{ID: id, ProjectID: projectID, MountID: mountID, Command: req.Command, PID: cmd.Process.Pid, Port: port, StartedAt: started, Running: true}
	process := &managedProcess{info: receipt, cmd: cmd, stdout: stdout, stderr: stderr, done: make(chan struct{})}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		killProcessGroup(cmd)
		_ = cmd.Wait()
		cleanup()
		return protocol.ProcessInfo{}, errors.New("runtime is closed")
	}
	r.processes[id] = process
	r.mu.Unlock()
	releaseSlot = false
	go func() {
		if err := cmd.Wait(); errors.Is(err, exec.ErrWaitDelay) {
			killProcessGroup(cmd)
		}
		cleanup()
		finished := time.Now().UTC()
		exitCode := -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		r.mu.Lock()
		process.mu.Lock()
		process.info.Running = false
		process.info.FinishedAt = &finished
		process.info.ExitCode = &exitCode
		process.cmd = nil
		process.mu.Unlock()
		r.running--
		if !r.closed {
			retained := cap(stdout.data) + cap(stderr.data)
			r.completed = append(r.completed, completedProcess{id: id, finished: finished, retained: retained})
			r.historyBytes += retained
			r.pruneHistoryLocked(finished)
		}
		close(process.done)
		r.mu.Unlock()
		select {
		case r.processChanged <- struct{}{}:
		default:
		}
	}()
	return receipt, nil
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		name, _, _ := strings.Cut(item, "=")
		if environmentKey(name) == environmentKey(key) {
			continue
		}
		out = append(out, item)
	}
	return append(out, prefix+value)
}

func validateRootCWD(root *os.Root, cwd string) error {
	cwdRoot, err := root.OpenRoot(cwd)
	if err != nil {
		return err
	}
	return cwdRoot.Close()
}

func allocatePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	return port, listener.Close()
}

func (r *Runtime) listProcesses(projectID, mountID string) []protocol.ProcessInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.ProcessInfo, 0)
	for _, p := range r.processes {
		p.mu.RLock()
		info := p.info
		p.mu.RUnlock()
		if (projectID == "" || info.ProjectID == projectID) && (mountID == "" || info.MountID == mountID) {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

func (r *Runtime) readProcessOutput(projectID, mountID string, req protocol.ProcessOutputRequest) (any, error) {
	r.mu.RLock()
	p := r.processes[req.ProcessID]
	r.mu.RUnlock()
	if p == nil {
		return nil, errors.New("process not found")
	}
	p.mu.RLock()
	valid := (projectID == "" || p.info.ProjectID == projectID) && (mountID == "" || p.info.MountID == mountID)
	p.mu.RUnlock()
	if !valid {
		return nil, errors.New("process not found")
	}
	if req.Limit <= 0 || req.Limit > MaxLogBytes {
		req.Limit = 128 << 10
	}
	stream := strings.ToLower(req.Stream)
	buffer := p.stdout
	switch stream {
	case "", "stdout":
		stream = "stdout"
	case "stderr":
		buffer = p.stderr
	default:
		return nil, errors.New("stream must be stdout or stderr")
	}
	// A final result must include all log writes preceding the exit.
	p.mu.RLock()
	state := p.info
	p.mu.RUnlock()
	data, next, first, more := buffer.read(req.Cursor, req.Limit)
	out := map[string]any{"process_id": req.ProcessID, "stream": stream, "cursor": req.Cursor, "first_available_cursor": first, "next_cursor": next, "content": string(data), "has_more": more, "truncated": req.Cursor < first || more, "running": state.Running}
	if state.ExitCode != nil {
		out["exit_code"] = *state.ExitCode
		out["finished_at"] = state.FinishedAt
	}
	return out, nil
}

func (r *Runtime) stopProcess(projectID, mountID, id string) (any, error) {
	r.mu.RLock()
	p := r.processes[id]
	r.mu.RUnlock()
	if p == nil {
		return nil, errors.New("process not found")
	}
	p.mu.RLock()
	valid := (projectID == "" || p.info.ProjectID == projectID) && (mountID == "" || p.info.MountID == mountID)
	running := p.info.Running
	cmd := p.cmd
	p.mu.RUnlock()
	if !valid {
		return nil, errors.New("process not found")
	}
	if running {
		killProcessGroup(cmd)
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
			return nil, errors.New("stop requested; process exit is not yet confirmed")
		}
	}
	return map[string]any{"process_id": id, "stopped": true}, nil
}

// Preserve the original path on the wire, including literal percent signs.
// For the second decoded path check only dot and slash characters matter.
var escapedPathSeparators = strings.NewReplacer("%2E", ".", "%2e", ".", "%2F", "/", "%2f", "/", "%5C", "\\", "%5c", "\\")

func (r *Runtime) httpFetch(ctx context.Context, projectID, mountID string, req protocol.HTTPFetchRequest) (*protocol.HTTPResult, error) {
	port, err := r.TunnelTarget(projectID, mountID, req.ProcessID)
	if err != nil {
		return nil, err
	}
	limit := MaxHTTPBytes
	if req.MaxBytes != nil {
		limit = *req.MaxBytes
		if limit < 1 || limit > MaxHTTPBytes {
			return nil, fmt.Errorf("max_bytes must be between 1 and %d", MaxHTTPBytes)
		}
	}
	path := req.Path
	if path == "" {
		path = "/"
	}
	u, err := url.ParseRequestURI(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.Contains(path, "#") {
		return nil, errors.New("invalid local HTTP path")
	}
	decodedPath := escapedPathSeparators.Replace(u.Path)
	if strings.Contains(decodedPath, "\\") || pathHasDotDot(decodedPath) {
		return nil, errors.New("invalid local HTTP path")
	}
	u.Scheme = "http"
	u.Host = fmt.Sprintf("127.0.0.1:%d", port)
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return nil, errors.New("only GET and HEAD are supported")
	}
	request, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	for key, value := range req.Headers {
		if strings.EqualFold(key, "Host") || strings.EqualFold(key, "Authorization") {
			continue
		}
		request.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	// Read enough lookahead to identify a character crossing the byte limit.
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+utf8.UTFMax-1))
	if err != nil {
		return nil, err
	}
	result := &protocol.HTTPResult{
		StatusCode: response.StatusCode,
		Headers:    make(map[string]string),
		Truncated:  len(data) > limit,
	}
	for key, values := range response.Header {
		if len(values) > 0 {
			result.Headers[key] = values[0]
		}
		if len(values) > 1 {
			if result.HeaderValues == nil {
				result.HeaderValues = make(map[string][]string)
			}
			result.HeaderValues[key] = values
		}
	}
	body := data[:min(len(data), limit)]
	text := body
	if result.Truncated {
		for start := max(0, limit-utf8.UTFMax+1); start < limit; start++ {
			if _, size := utf8.DecodeRune(data[start:]); start+size > limit {
				text = body[:start]
				break
			}
		}
	}
	if bytes.IndexByte(text, 0) < 0 && utf8.Valid(text) {
		result.Encoding = "utf8"
		result.Content = string(text)
		result.ReturnedBytes = len(text)
	} else {
		result.Encoding = "base64"
		result.Content = base64.StdEncoding.EncodeToString(body)
		result.ReturnedBytes = len(body)
	}
	return result, nil
}

func pathHasDotDot(path string) bool {
	for _, part := range strings.Split(strings.ReplaceAll(path, "\\", "/"), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

type limitedBuffer struct {
	data      bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	remaining := b.limit - b.data.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(data), nil
	}
	if len(data) > remaining {
		_, _ = b.data.Write(data[:remaining])
		b.truncated = true
		return len(data), nil
	}
	return b.data.Write(data)
}

func sha256String(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
