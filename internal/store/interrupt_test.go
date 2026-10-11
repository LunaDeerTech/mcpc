package store

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCanceledQueriesDoNotPoisonSQLiteConnection(t *testing.T) {
	// Give the cancellation watcher and SQLite query separate execution slots
	// so cancellation can land while the driver is handing back its Rows.
	previousProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(previousProcs)
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	project, err := s.CreateProject("cancellation recovery")
	if err != nil {
		t.Fatal(err)
	}
	const iterations = 10000
	canceled := 0
	for i := 0; i < iterations; i++ {
		// Vary the deadline across both sides of a short real query. A context
		// canceled before the driver starts cannot exercise the Rows leak.
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(1+i%25)*time.Microsecond)
		_, queryErr := s.GetProjectContext(ctx, project.ID)
		cancel()
		if errors.Is(queryErr, context.DeadlineExceeded) || errors.Is(queryErr, context.Canceled) {
			canceled++
		}
		var one int
		healthErr := s.DB().QueryRowContext(context.Background(), "SELECT 1").Scan(&one)
		pruneErr := s.PruneAuditEventsContext(context.Background(), time.Now().Add(-AuditRetention))
		if healthErr != nil || pruneErr != nil {
			t.Fatalf("canceled query poisoned connection at iteration %d: query=%v health=%v empty_audit_prune=%v stats=%+v", i, queryErr, healthErr, pruneErr, s.DB().Stats())
		}
		if queryErr != nil && !errors.Is(queryErr, context.DeadlineExceeded) && !errors.Is(queryErr, context.Canceled) {
			t.Fatalf("unexpected error on a fresh query at iteration %d: %v", i, queryErr)
		}
	}
	if canceled == 0 {
		t.Fatal("test did not exercise query cancellation")
	}
	t.Logf("%d queries, %d cancellations; health checks and empty audit pruning all recovered", iterations, canceled)
}
