package terra

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/protocol"
	"github.com/LunaDeerTech/mcpc/internal/store"
	"github.com/go-chi/chi/v5"
)

// KeepAwakeView distinguishes the persisted desired policy from the latest
// status acknowledged by the currently connected Luna.
type KeepAwakeView struct {
	Mode     string                    `json:"mode"`
	Revision int64                     `json:"revision"`
	Capable  bool                      `json:"capable"`
	Status   *protocol.KeepAwakeStatus `json:"status,omitempty"`
}

func (s *Server) lunaKeepAwakeView(luna store.Luna) KeepAwakeView {
	view := KeepAwakeView{Mode: luna.KeepAwakeMode, Revision: luna.KeepAwakeRevision, Capable: s.broker.HasCapability(luna.ID, "keep_awake")}
	if hello, online := s.broker.Status(luna.ID); online {
		view.Status = hello.KeepAwake
	}
	return view
}

func (s *Server) setLunaKeepAwake(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Mode string `json:"mode"`
	}
	if err := decodeBody(r, &request); err != nil {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "mode must be off, system, or display"})
		return
	}
	luna, err := s.store.SetLunaKeepAwake(chi.URLParam(r, "luna_id"), request.Mode)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, store.ErrInvalidKeepAwakeMode):
			status = http.StatusBadRequest
		case errors.Is(err, sql.ErrNoRows):
			status = http.StatusNotFound
		case errors.Is(err, store.ErrLunaRevoked):
			status = http.StatusConflict
		}
		auth.JSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	// Saving remains successful when a device is offline or delivery fails.
	// Only a device's acknowledged status can show that the revision applied.
	if s.broker.HasCapability(luna.ID, "keep_awake") {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		_ = s.broker.SyncKeepAwake(ctx, luna.ID)
		cancel()
	}
	auth.NoStore(w)
	auth.JSON(w, http.StatusOK, s.lunaKeepAwakeView(*luna))
}
