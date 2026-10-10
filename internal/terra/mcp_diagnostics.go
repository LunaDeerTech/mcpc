package terra

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/go-chi/chi/v5/middleware"
)

const mcpAuthDatabaseTimeout = 3 * time.Second

// Keep this outside both authentication and Recoverer: requests rejected before
// reaching the SDK, including recovered panics, need the same diagnostics.
func (s *Server) mcpDiagnosticsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" && !strings.HasPrefix(r.URL.Path, "/mcp/") {
			next.ServeHTTP(w, r)
			return
		}
		started := time.Now()
		requestID := safeAuditValue(middleware.GetReqID(r.Context()))
		w.Header().Set("X-Request-ID", requestID)
		// Unlike a response-body recorder, this retains streaming interfaces and
		// never stores tool results or client-supplied request data.
		recorder := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		defer func() {
			status := recorder.Status()
			if status == 0 {
				status = http.StatusOK
			}
			contextError := "none"
			switch r.Context().Err() {
			case context.Canceled:
				contextError = "canceled"
			case context.DeadlineExceeded:
				contextError = "deadline_exceeded"
			}
			stats := s.store.DB().Stats()
			log.Printf("mcp request_id=%q method=%q status=%d duration_ms=%d context_error=%s db_max_open=%d db_open=%d db_in_use=%d db_idle=%d db_wait_count=%d db_wait_ms=%d", requestIDOrDash(requestID), r.Method, status, time.Since(started).Milliseconds(), contextError, stats.MaxOpenConnections, stats.OpenConnections, stats.InUse, stats.Idle, stats.WaitCount, stats.WaitDuration.Milliseconds())
		}()
		next.ServeHTTP(recorder, r)
	})
}

func mcpDatabaseUnavailable(w http.ResponseWriter, r *http.Request, stage string, err error) {
	log.Printf("mcp database unavailable request_id=%q stage=%s error=%v", requestIDOrDash(safeAuditValue(middleware.GetReqID(r.Context()))), stage, err)
	auth.NoStore(w)
	w.Header().Set("Retry-After", "1")
	auth.JSON(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
}
