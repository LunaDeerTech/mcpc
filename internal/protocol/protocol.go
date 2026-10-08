package protocol

import (
	"encoding/json"
	"time"
)

const Version = 1

const (
	TypeHello             = "hello"
	TypeHeartbeat         = "heartbeat"
	TypeHeartbeatAck      = "heartbeat_ack"
	TypeRequest           = "request"
	TypeChunk             = "chunk"
	TypeResponse          = "response"
	TypeCancel            = "cancel"
	TypeProcessSnapshot   = "process_snapshot"
	TypeTunnelOpen        = "tunnel_open"
	TypeKeepAwakeSettings = "keep_awake_settings"
	TypeKeepAwakeStatus   = "keep_awake_status"
)

type Envelope struct {
	Version   int             `json:"version"`
	Type      string          `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	Operation string          `json:"operation,omitempty"`
	Deadline  time.Time       `json:"deadline,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

type Hello struct {
	LunaID       string           `json:"luna_id"`
	Name         string           `json:"name"`
	Version      string           `json:"version"`
	OS           string           `json:"os"`
	Arch         string           `json:"arch"`
	Capabilities []string         `json:"capabilities,omitempty"`
	Mounts       []Mount          `json:"mounts,omitempty"`
	Processes    []ProcessInfo    `json:"processes,omitempty"`
	KeepAwake    *KeepAwakeStatus `json:"keep_awake,omitempty"`
}

// KeepAwakeSettings is Terra's persisted device policy. It is sent on the
// authenticated control channel independently of project or mount permissions.
type KeepAwakeSettings struct {
	Mode     string `json:"mode"`
	Revision int64  `json:"revision"`
}

// KeepAwakeStatus reports the last applied policy and the current native
// assertion. A saved policy alone does not mean the device has applied it.
type KeepAwakeStatus struct {
	Mode      string `json:"mode"`
	Revision  int64  `json:"revision"`
	Active    bool   `json:"active"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
}

type Mount struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type Request struct {
	ProjectID   string          `json:"project_id"`
	MountID     string          `json:"mount_id,omitempty"`
	MountPath   string          `json:"mount_path,omitempty"`
	Permissions map[string]bool `json:"permissions,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
}

type Response struct {
	OK      bool            `json:"ok"`
	Code    string          `json:"code,omitempty"`
	Message string          `json:"message,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

type Chunk struct {
	Stream string `json:"stream"`
	Data   string `json:"data"`
	EOF    bool   `json:"eof,omitempty"`
}

type ProcessInfo struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"project_id"`
	MountID   string    `json:"mount_id"`
	Command   string    `json:"command"`
	PID       int       `json:"pid"`
	Port      int       `json:"port,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Running   bool      `json:"running"`
}

type RunCommandRequest struct {
	Command string            `json:"command"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Timeout int               `json:"timeout_seconds,omitempty"`
}

type StartProcessRequest struct {
	Command string            `json:"command"`
	CWD     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	PortEnv string            `json:"port_env,omitempty"`
}

type ProcessOutputRequest struct {
	ProcessID string `json:"process_id"`
	Stream    string `json:"stream,omitempty"`
	Cursor    uint64 `json:"cursor,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type StopProcessRequest struct {
	ProcessID string `json:"process_id"`
}

type TunnelOpen struct {
	ProjectID string `json:"project_id"`
	MountID   string `json:"mount_id"`
	ProcessID string `json:"process_id"`
	Token     string `json:"token"`
}

type HTTPFetchRequest struct {
	ProcessID string            `json:"process_id"`
	Path      string            `json:"path"`
	Headers   map[string]string `json:"headers,omitempty"`
	Method    string            `json:"method,omitempty"`
}

type FileReadRequest struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset,omitempty"`
	Limit  int64  `json:"limit,omitempty"`
}

type FileWriteRequest struct {
	Path           string `json:"path"`
	Content        string `json:"content"`
	Encoding       string `json:"encoding,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	CreateParents  bool   `json:"create_parents,omitempty"`
}

type PatchRequest struct {
	Patch          string `json:"patch"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

type PathRequest struct {
	Path string `json:"path"`
}

type MoveCopyRequest struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

type SearchRequest struct {
	Path          string `json:"path,omitempty"`
	Query         string `json:"query"`
	Glob          string `json:"glob,omitempty"`
	Regex         bool   `json:"regex,omitempty"`
	CaseSensitive bool   `json:"case_sensitive,omitempty"`
	MaxResults    int    `json:"max_results,omitempty"`
}

type FileResult struct {
	Path      string `json:"path"`
	Encoding  string `json:"encoding"`
	Content   string `json:"content"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Truncated bool   `json:"truncated,omitempty"`
}

type CommandResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout,omitempty"`
	Stderr    string `json:"stderr,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

type HTTPResult struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers,omitempty"`
	Content    string            `json:"content"`
	Encoding   string            `json:"encoding"`
	Truncated  bool              `json:"truncated,omitempty"`
}
