package luna

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"

	"github.com/LunaDeerTech/mcpc/internal/keepawake"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

type keepAwakeMonitor interface {
	Done() <-chan struct{}
	Err() error
}

// The manager belongs to Run, not to a Terra connection, so a network outage
// does not drop the last requested power assertion. All policy changes and
// status sends are serialized to prevent a delayed status reporting an older
// assertion as active after a newer policy or helper failure.
type keepAwakeManager struct {
	mu            sync.Mutex
	ctx           context.Context
	client        *Client
	instance      *instance
	acquire       func(keepawake.Mode) (io.Closer, error)
	guard         io.Closer
	monitorCancel context.CancelFunc
	generation    uint64
	state         protocol.KeepAwakeStatus
	changed       chan struct{}
	closed        bool
}

func validateKeepAwakeSettings(settings protocol.KeepAwakeSettings) error {
	if settings.Mode == "" {
		return errors.New("keep-awake mode is required")
	}
	if _, err := keepawake.Resolve(keepawake.Mode(settings.Mode)); err != nil {
		return err
	}
	if settings.Revision < 1 {
		return errors.New("keep-awake revision must be positive")
	}
	return nil
}

func newKeepAwakeManager(ctx context.Context, client *Client, instance *instance, mode keepawake.Mode) *keepAwakeManager {
	acquire := client.acquireKeepAwake
	if acquire == nil {
		acquire = keepawake.Acquire
	}
	m := &keepAwakeManager{ctx: ctx, client: client, instance: instance, acquire: acquire, changed: make(chan struct{}, 1)}
	m.mu.Lock()
	m.applyLocked(mode, client.Config.KeepAwakeRevision)
	m.mu.Unlock()
	return m
}

func (m *keepAwakeManager) Apply(settings protocol.KeepAwakeSettings) error {
	if err := validateKeepAwakeSettings(settings); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("keep-awake manager is closed")
	}
	mode := keepawake.Mode(settings.Mode)
	m.applyLocked(mode, settings.Revision)
	m.client.Config.KeepAwake = mode
	m.client.Config.KeepAwakeRevision = settings.Revision
	if err := m.client.cacheKeepAwakePolicy(settings); err != nil {
		reason := fmt.Sprintf("could not cache Terra keep-awake policy: %v", err)
		log.Printf("mcpc-luna: %s", reason)
		if m.state.Reason != "" {
			m.state.Reason += "; "
		}
		m.state.Reason += reason
		m.reportLocked()
	}
	return nil
}

// A runtime Terra URL override and other in-memory values must never become
// persistent while caching a server policy. Preserve the complete disk config,
// including fields from newer clients, and follow the same canonical path as
// the process lock so an atomic replacement does not replace a config symlink.
func (c *Client) cacheKeepAwakePolicy(settings protocol.KeepAwakeSettings) error {
	path, err := normalizeConfigPath(c.ConfigPath)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return fmt.Errorf("decode current Luna configuration: %w", err)
	}
	var lunaID, privateKey string
	if json.Unmarshal(fields["luna_id"], &lunaID) != nil || json.Unmarshal(fields["private_key"], &privateKey) != nil || lunaID != c.Config.LunaID || privateKey != c.Config.PrivateKey {
		return errors.New("Luna identity changed on disk; refusing to overwrite policy cache")
	}
	fields["keep_awake"], _ = json.Marshal(settings.Mode)
	fields["keep_awake_revision"], _ = json.Marshal(settings.Revision)
	data, err = json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	return writeConfigData(path, data)
}

func (m *keepAwakeManager) applyLocked(mode keepawake.Mode, revision int64) {
	if m.state.Mode == string(mode) && (m.state.Active || (mode == keepawake.Off && m.guard == nil)) {
		m.state.Revision = revision
		m.state.Reason = ""
		m.reportLocked()
		return
	}
	m.generation++
	if m.monitorCancel != nil {
		m.monitorCancel()
		m.monitorCancel = nil
	}
	m.state = protocol.KeepAwakeStatus{Mode: string(mode), Revision: revision, Supported: keepawake.Supported()}
	if m.guard != nil {
		if err := m.guard.Close(); err != nil && !assertionHasEnded(m.guard) {
			m.state.Reason = fmt.Sprintf("could not release previous keep-awake assertion: %v", err)
			log.Printf("mcpc-luna: %s", m.state.Reason)
			m.reportLocked()
			return
		}
		m.guard = nil
	}
	if mode == keepawake.Off {
		m.reportLocked()
		return
	}
	guard, err := m.acquire(mode)
	if err != nil {
		m.state.Reason = err.Error()
		log.Printf("mcpc-luna: keep-awake is inactive: %v", err)
		m.reportLocked()
		return
	}
	m.guard = guard
	m.state.Active = true
	m.reportLocked()
	if monitor, ok := guard.(keepAwakeMonitor); ok {
		monitorCtx, cancel := context.WithCancel(m.ctx)
		m.monitorCancel = cancel
		generation := m.generation
		go m.monitor(monitorCtx, monitor, generation)
	}
}

// An exited helper has already dropped its process-owned assertion even if
// Close returns the diagnostic for its earlier unexpected exit.
func assertionHasEnded(guard io.Closer) bool {
	monitor, ok := guard.(keepAwakeMonitor)
	if !ok {
		return false
	}
	select {
	case <-monitor.Done():
		return true
	default:
		return false
	}
}

func (m *keepAwakeManager) monitor(ctx context.Context, monitor keepAwakeMonitor, generation uint64) {
	select {
	case <-ctx.Done():
		return
	case <-monitor.Done():
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil || m.closed || generation != m.generation {
		return
	}
	m.state.Active = false
	m.state.Reason = "keep-awake assertion ended unexpectedly"
	if err := monitor.Err(); err != nil {
		m.state.Reason = err.Error()
	}
	log.Printf("mcpc-luna: keep-awake is inactive: %s", m.state.Reason)
	m.reportLocked()
}

func (m *keepAwakeManager) reportLocked() {
	if err := m.instance.setKeepAwake(m.state); err != nil {
		log.Printf("mcpc-luna: cannot record keep-awake status: %v", err)
	}
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

func (m *keepAwakeManager) Snapshot() protocol.KeepAwakeStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *keepAwakeManager) sendStatus(ctx context.Context, writer *wsWriter) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return writer.send(ctx, protocol.Envelope{Version: protocol.Version, Type: protocol.TypeKeepAwakeStatus, Payload: mustJSON(m.state)})
}

func (m *keepAwakeManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	m.generation++
	if m.monitorCancel != nil {
		m.monitorCancel()
	}
	if m.guard != nil {
		if err := m.guard.Close(); err != nil {
			log.Printf("mcpc-luna: release keep-awake: %v", err)
		}
		m.guard = nil
	}
	m.state.Active = false
}
