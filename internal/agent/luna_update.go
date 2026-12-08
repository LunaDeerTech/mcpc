package agent

import (
	"context"
	"log"
	"slices"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

// Only the current authenticated connection can report a local rollback.
// The store also checks the request ID and the reporting device's version.
func (b *Broker) noteUpdateFailure(c *Connection, report protocol.LunaUpdateFailure) {
	if !report.Valid() {
		return
	}
	b.mu.Lock()
	h := b.status[c.lunaID]
	if b.conns[c.lunaID] != c || !slices.Contains(h.Capabilities, protocol.LunaUpdateCapability) {
		b.mu.Unlock()
		return
	}
	h.UpdateFailure = &report
	b.status[c.lunaID] = h
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.store.ReportLunaUpdateFailure(ctx, c.lunaID, report.ID, h.Version, report.Message); err != nil {
		log.Printf("mcpc: could not record update failure for Luna %s: %v", c.lunaID, err)
	}
}
