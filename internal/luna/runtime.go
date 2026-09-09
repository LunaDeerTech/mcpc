package luna

import (
	"bufio"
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
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/google/uuid"
)

const (
	MaxFileBytes  = 1 << 20
	MaxHTTPBytes  = 2 << 20
	MaxCommandOut = 512 << 10
	MaxLogBytes   = 4 << 20
	MaxProcesses  = 8
)

type Runtime struct {
	mu        sync.RWMutex
	writeMu   sync.Mutex
	processes map[string]*managedProcess
	running   int
	closed    bool
}

type managedProcess struct {
	info      protocol.ProcessInfo
	cmd       *exec.Cmd
	stdout    *ringBuffer
	stderr    *ringBuffer
	done      chan struct{}
	mu        sync.RWMutex
	port      int
	startedAt time.Time
}

type ringBuffer struct {
	mu     sync.Mutex
	data   []byte
	start  uint64
	closed bool
}

func NewRuntime() *Runtime {
	return &Runtime{processes: make(map[string]*managedProcess)}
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
		var p protocol.PathRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.listDirectory(req.MountPath, p.Path)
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
			payload, err = r.readFile(req.MountPath, p)
		}
	case "search_files":
		var p protocol.SearchRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.searchFiles(req.MountPath, p)
		}
	case "write_file":
		var p protocol.FileWriteRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.writeFile(req.MountPath, p)
		}
	case "apply_patch":
		var p protocol.PatchRequest
		err = decode(req.Payload, &p)
		if err == nil {
			payload, err = r.applyPatch(req.MountPath, p)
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
			payload, err = r.copyPath(req.MountPath, p)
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
			payload, err = r.runCommand(ctx, req.MountPath, p)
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
	if filepath.IsAbs(path) {
		return "", errors.New("path is outside mount")
	}
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("path is outside mount")
	}
	return clean, nil
}

func (r *Runtime) listDirectory(rootPath, path string) (any, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(path)
	if err != nil {
		return nil, err
	}
	dir, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	type item struct {
		Name string `json:"name"`
		Dir  bool   `json:"directory"`
		Size int64  `json:"size,omitempty"`
	}
	out := make([]item, 0, len(entries))
	for _, entry := range entries {
		info, infoErr := entry.Info()
		item := item{Name: entry.Name(), Dir: entry.IsDir()}
		if infoErr == nil && !entry.IsDir() {
			item.Size = info.Size()
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return map[string]any{"path": path, "entries": out, "canonical_mount_path": canonicalPath(rootPath)}, nil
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

func (r *Runtime) readFile(rootPath string, req protocol.FileReadRequest) (*protocol.FileResult, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel, err := cleanRelative(req.Path)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(rel)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, errors.New("cannot read a directory")
	}
	limit := req.Limit
	if limit <= 0 || limit > MaxFileBytes {
		limit = MaxFileBytes
	}
	if req.Offset < 0 {
		return nil, errors.New("offset must be non-negative")
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	truncated := int64(len(data)) > limit
	if truncated {
		data = data[:limit]
	}
	fullHash, err := hashRootFile(root, rel)
	if err != nil {
		return nil, err
	}
	result := &protocol.FileResult{Path: req.Path, SHA256: fullHash, Size: info.Size(), Truncated: truncated}
	if bytes.IndexByte(data, 0) >= 0 || !utf8Valid(data) {
		result.Encoding = "base64"
		result.Content = base64.StdEncoding.EncodeToString(data)
	} else {
		result.Encoding = "utf8"
		result.Content = string(data)
	}
	return result, nil
}

func hashRootFile(root *os.Root, rel string) (string, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func utf8Valid(data []byte) bool {
	return !bytes.Contains(data, []byte{0xff, 0xfe}) && utf8.Valid(data)
}

func (r *Runtime) writeFile(rootPath string, req protocol.FileWriteRequest) (any, error) {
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
	if req.ExpectedSHA256 != "" {
		current, readErr := root.ReadFile(rel)
		if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
			return nil, readErr
		}
		sum := sha256.Sum256(current)
		if hex.EncodeToString(sum[:]) != strings.ToLower(req.ExpectedSHA256) {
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
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := parentRoot.Rename(tmpBase, filepath.Base(rel)); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return map[string]any{"path": req.Path, "size": len(data), "sha256": hex.EncodeToString(sum[:])}, nil
}

func (r *Runtime) applyPatch(rootPath string, req protocol.PatchRequest) (any, error) {
	path, hunks, err := parsePatch(req.Patch)
	if err != nil {
		return nil, err
	}
	read, err := r.readFile(rootPath, protocol.FileReadRequest{Path: path, Limit: MaxFileBytes})
	if err != nil {
		return nil, err
	}
	if req.ExpectedSHA256 != "" && !strings.EqualFold(req.ExpectedSHA256, read.SHA256) {
		return nil, errors.New("conflict: expected sha256 does not match")
	}
	if read.Truncated {
		return nil, errors.New("patch file exceeds 1 MiB limit")
	}
	if read.Encoding != "utf8" {
		return nil, errors.New("patch only supports UTF-8 text files")
	}
	lines := splitLines(read.Content)
	for _, hunk := range hunks {
		lines, err = applyHunk(lines, hunk)
		if err != nil {
			return nil, err
		}
	}
	content := strings.Join(lines, "")
	_, err = r.writeFile(rootPath, protocol.FileWriteRequest{Path: path, Content: content, ExpectedSHA256: read.SHA256, CreateParents: false})
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": path, "sha256": sha256String([]byte(content))}, nil
}

type patchHunk struct {
	lines []string
}

func parsePatch(patch string) (string, []patchHunk, error) {
	lines := strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n")
	var path string
	var hunks []patchHunk
	var current *patchHunk
	for _, line := range lines {
		switch {
		case strings.HasPrefix(line, "*** Update File: "):
			path = strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
		case strings.HasPrefix(line, "@@"):
			hunks = append(hunks, patchHunk{})
			current = &hunks[len(hunks)-1]
		case current != nil && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			current.lines = append(current.lines, line)
		}
	}
	if path == "" || len(hunks) == 0 {
		return "", nil, errors.New("invalid patch: expected one *** Update File and at least one hunk")
	}
	if _, err := cleanRelative(path); err != nil {
		return "", nil, err
	}
	return path, hunks, nil
}

func splitLines(content string) []string {
	if content == "" {
		return nil
	}
	lines := strings.SplitAfter(content, "\n")
	return lines
}

func applyHunk(lines []string, h patchHunk) ([]string, error) {
	var expected []string
	var replacement []string
	for _, line := range h.lines {
		if line == "" {
			continue
		}
		prefix := line[0]
		text := line[1:]
		if prefix != '+' {
			expected = append(expected, text)
		}
		if prefix != '-' {
			replacement = append(replacement, text)
		}
	}
	for start := 0; start+len(expected) <= len(lines); start++ {
		match := true
		for i := range expected {
			if strings.TrimSuffix(lines[start+i], "\n") != strings.TrimSuffix(expected[i], "\n") {
				match = false
				break
			}
		}
		if match {
			out := make([]string, 0, len(lines)-len(expected)+len(replacement))
			out = append(out, lines[:start]...)
			out = append(out, replacement...)
			out = append(out, lines[start+len(expected):]...)
			return out, nil
		}
	}
	return nil, errors.New("conflict: patch context does not match")
}

func (r *Runtime) createDirectory(rootPath, path string) (any, error) {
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

func (r *Runtime) copyPath(rootPath string, req protocol.MoveCopyRequest) (any, error) {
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
	info, err := root.Stat(source)
	if err != nil {
		return nil, err
	}
	// Refuse to copy a directory into itself. Apart from being surprising to
	// callers, doing so would make a walk observe the files being created and
	// could grow without bound.
	if target == source || (info.IsDir() && pathIsDescendant(target, source)) {
		return nil, errors.New("target is inside source directory")
	}
	// Root.Lstat lets us fail closed for symbolic links instead of copying a
	// link whose target may be outside the configured mount.
	lstat, err := root.Lstat(source)
	if err != nil {
		return nil, err
	}
	if lstat.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("symbolic-link copy is not supported")
	}
	if info.IsDir() {
		if err := copyDirectory(root, source, target, lstat.Mode().Perm()); err != nil {
			return nil, err
		}
		return map[string]any{"source": req.Source, "target": req.Target, "directory": true}, nil
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("only regular files and directories can be copied")
	}
	if err := copyRegularFile(root, source, target, lstat.Mode().Perm()); err != nil {
		return nil, err
	}
	return map[string]any{"source": req.Source, "target": req.Target, "size": info.Size()}, nil
}

func pathIsDescendant(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func copyDirectory(root *os.Root, source, target string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o755
	}
	if err := root.MkdirAll(target, mode); err != nil {
		return err
	}
	return fs.WalkDir(root.FS(), source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		entryInfo, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			return errors.New("symbolic-link copy is not supported")
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := target
		if rel != "." {
			destination = filepath.Join(target, rel)
		}
		if entry.IsDir() {
			return root.MkdirAll(destination, entryInfo.Mode().Perm())
		}
		if !entryInfo.Mode().IsRegular() {
			return errors.New("only regular files and directories can be copied")
		}
		return copyRegularFile(root, path, destination, entryInfo.Mode().Perm())
	})
}

func copyRegularFile(root *os.Root, source, target string, mode os.FileMode) error {
	if mode == 0 {
		mode = 0o644
	}
	src, err := root.Open(source)
	if err != nil {
		return err
	}
	defer src.Close()
	parent := filepath.Dir(target)
	if parent == "." {
		parent = "."
	}
	parentRoot, err := root.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer parentRoot.Close()
	dst, err := parentRoot.OpenFile(filepath.Base(target), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

func (r *Runtime) movePath(rootPath string, req protocol.MoveCopyRequest) (any, error) {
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

func (r *Runtime) searchFiles(rootPath string, req protocol.SearchRequest) (any, error) {
	root, err := openRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	base, err := cleanRelative(req.Path)
	if err != nil {
		return nil, err
	}
	if req.MaxResults <= 0 || req.MaxResults > 500 {
		req.MaxResults = 100
	}
	var matcher *regexp.Regexp
	if req.Regex {
		pattern := req.Query
		if !req.CaseSensitive {
			pattern = "(?i)" + pattern
		}
		matcher, err = regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
	}
	type match struct {
		Path string `json:"path"`
		Line int    `json:"line"`
		Text string `json:"text"`
	}
	var matches []match
	err = fs.WalkDir(root.FS(), base, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() || len(matches) >= req.MaxResults {
			return nil
		}
		rel := filepath.ToSlash(path)
		if req.Glob != "" {
			ok, globErr := filepath.Match(req.Glob, rel)
			if globErr != nil {
				return globErr
			}
			if !ok {
				return nil
			}
		}
		data, readErr := root.ReadFile(path)
		if readErr != nil || bytes.IndexByte(data, 0) >= 0 || len(data) > 4<<20 {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			candidate := line
			query := req.Query
			if !req.CaseSensitive && !req.Regex {
				candidate = strings.ToLower(candidate)
				query = strings.ToLower(query)
			}
			matched := false
			if matcher != nil {
				matched = matcher.MatchString(line)
			} else {
				matched = strings.Contains(candidate, query)
			}
			if matched {
				matches = append(matches, match{Path: rel, Line: i + 1, Text: line})
				if len(matches) >= req.MaxResults {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"matches": matches, "truncated": len(matches) >= req.MaxResults}, nil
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
	err = cmd.Start()
	if err != nil {
		return nil, err
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	timedOut := false
	select {
	case err = <-waitDone:
	case <-commandCtx.Done():
		timedOut = errors.Is(commandCtx.Err(), context.DeadlineExceeded)
		killProcessGroup(cmd)
		err = <-waitDone
	}
	result := &protocol.CommandResult{Stdout: stdout.String(), Stderr: stderr.String(), Truncated: stdout.truncated || stderr.truncated}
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

func mergedEnv(extra map[string]string) []string {
	values := make(map[string]string)
	for _, item := range os.Environ() {
		key, value, ok := strings.Cut(item, "=")
		if ok && key != "" {
			values[key] = value
		}
	}
	for k, v := range extra {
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
	cmdStdout, err := cmd.StdoutPipe()
	if err != nil {
		return protocol.ProcessInfo{}, err
	}
	cmdStderr, err := cmd.StderrPipe()
	if err != nil {
		return protocol.ProcessInfo{}, err
	}
	if err := cmd.Start(); err != nil {
		return protocol.ProcessInfo{}, err
	}
	started := time.Now().UTC()
	process := &managedProcess{info: protocol.ProcessInfo{ID: id, ProjectID: projectID, MountID: mountID, Command: req.Command, PID: cmd.Process.Pid, Port: port, StartedAt: started, Running: true}, cmd: cmd, stdout: stdout, stderr: stderr, done: make(chan struct{}), startedAt: started, port: port}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		killProcessGroup(cmd)
		_ = cmd.Wait()
		return protocol.ProcessInfo{}, errors.New("runtime is closed")
	}
	r.processes[id] = process
	r.mu.Unlock()
	releaseSlot = false
	go copyToRing(stdout, cmdStdout)
	go copyToRing(stderr, cmdStderr)
	go func() {
		err := cmd.Wait()
		process.mu.Lock()
		process.info.Running = false
		if err != nil {
			process.info.Command = req.Command
		}
		process.mu.Unlock()
		r.mu.Lock()
		if r.running > 0 {
			r.running--
		}
		r.mu.Unlock()
		close(process.done)
	}()
	return process.info, nil
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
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
	var out []protocol.ProcessInfo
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
	buffer := p.stdout
	if strings.EqualFold(req.Stream, "stderr") {
		buffer = p.stderr
	}
	data, next, truncated := buffer.read(req.Cursor, req.Limit)
	p.mu.RLock()
	running := p.info.Running
	p.mu.RUnlock()
	return map[string]any{"process_id": req.ProcessID, "stream": req.Stream, "cursor": req.Cursor, "next_cursor": next, "content": string(data), "truncated": truncated, "running": running}, nil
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
	p.mu.RUnlock()
	if !valid {
		return nil, errors.New("process not found")
	}
	if running {
		killProcessGroup(p.cmd)
		select {
		case <-p.done:
		case <-time.After(2 * time.Second):
		}
	}
	return map[string]any{"process_id": id, "stopped": true}, nil
}

func (r *Runtime) httpFetch(ctx context.Context, projectID, mountID string, req protocol.HTTPFetchRequest) (*protocol.HTTPResult, error) {
	r.mu.RLock()
	p := r.processes[req.ProcessID]
	r.mu.RUnlock()
	if p == nil {
		return nil, errors.New("process not found")
	}
	p.mu.RLock()
	valid := p.info.ProjectID == projectID && p.info.MountID == mountID && p.info.Port > 0 && p.info.Running
	port := p.info.Port
	p.mu.RUnlock()
	if !valid {
		return nil, errors.New("process not found")
	}
	path := req.Path
	if path == "" {
		path = "/"
	}
	decodedPath := path
	for i := 0; i < 2; i++ {
		unescaped, unescapeErr := url.PathUnescape(decodedPath)
		if unescapeErr != nil {
			return nil, errors.New("invalid local HTTP path")
		}
		if unescaped == decodedPath {
			break
		}
		decodedPath = unescaped
	}
	if !strings.HasPrefix(decodedPath, "/") || strings.Contains(decodedPath, "\\") || pathHasDotDot(decodedPath) {
		return nil, errors.New("invalid local HTTP path")
	}
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodHead {
		return nil, errors.New("only GET and HEAD are supported")
	}
	request, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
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
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxHTTPBytes+1))
	if err != nil {
		return nil, err
	}
	truncated := len(data) > MaxHTTPBytes
	if truncated {
		data = data[:MaxHTTPBytes]
	}
	headers := make(map[string]string)
	for key, values := range response.Header {
		if len(values) > 0 {
			headers[key] = values[0]
		}
	}
	result := &protocol.HTTPResult{StatusCode: response.StatusCode, Headers: headers, Truncated: truncated, Encoding: "utf8"}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		result.Encoding = "base64"
		result.Content = base64.StdEncoding.EncodeToString(data)
	} else {
		result.Content = string(data)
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

func copyToRing(buffer *ringBuffer, reader io.Reader) {
	_, _ = io.Copy(buffer, bufio.NewReader(reader))
	buffer.mu.Lock()
	buffer.closed = true
	buffer.mu.Unlock()
}

func (b *ringBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(data) >= MaxLogBytes {
		b.data = append([]byte(nil), data[len(data)-MaxLogBytes:]...)
		b.start += uint64(len(data) - MaxLogBytes)
		return len(data), nil
	}
	b.data = append(b.data, data...)
	if len(b.data) > MaxLogBytes {
		drop := len(b.data) - MaxLogBytes
		b.data = append([]byte(nil), b.data[drop:]...)
		b.start += uint64(drop)
	}
	return len(data), nil
}

func (b *ringBuffer) read(cursor uint64, limit int) ([]byte, uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	lost := cursor < b.start
	if cursor < b.start {
		cursor = b.start
	}
	pos := int(cursor - b.start)
	if pos > len(b.data) {
		pos = len(b.data)
	}
	end := pos + limit
	truncated := lost || end < len(b.data)
	if end > len(b.data) {
		end = len(b.data)
	}
	return append([]byte(nil), b.data[pos:end]...), b.start + uint64(end), truncated
}

type limitedBuffer struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	remaining := b.limit - b.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(data), nil
	}
	if len(data) > remaining {
		_, _ = b.Buffer.Write(data[:remaining])
		b.truncated = true
		return len(data), nil
	}
	return b.Buffer.Write(data)
}

func sha256String(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
