package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestTunnelPaginationAndInactiveDeletion(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	project, err := s.CreateProject("Tunnel project")
	if err != nil {
		t.Fatal(err)
	}
	enrollment, err := s.CreateLuna("Tunnel Luna")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := s.AddMountWithMetadata(project.ID, enrollment.Luna.ID, "/tmp/tunnel", "tunnel", "", true, false, false, false, true)
	if err != nil {
		t.Fatal(err)
	}

	tunnels := make([]*Tunnel, 0, 11)
	for i := 0; i < 11; i++ {
		tunnel, err := s.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "process", 3000+i, time.Now().UTC().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		createdAt := time.Date(2026, time.January, 1, 0, i, 0, 0, time.UTC)
		if _, err := s.DB().Exec(`UPDATE tunnels SET created_at=? WHERE id=?`, createdAt.Format(time.RFC3339Nano), tunnel.ID); err != nil {
			t.Fatal(err)
		}
		tunnels = append(tunnels, tunnel)
	}

	pageOne, err := s.ListTunnelsPage(project.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pageOne.Page != 1 || pageOne.PageSize != TunnelPageSize || pageOne.Total != 11 || len(pageOne.Items) != 5 || !pageOne.HasNext {
		t.Fatalf("unexpected first tunnel page: %#v", pageOne)
	}
	if pageOne.Items[0].ID != tunnels[10].ID {
		t.Fatalf("expected newest tunnel first, got %s want %s", pageOne.Items[0].ID, tunnels[10].ID)
	}

	pageTwo, err := s.ListTunnelsPage(project.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if pageTwo.Total != 11 || len(pageTwo.Items) != 5 || !pageTwo.HasNext || pageTwo.Items[0].ID != tunnels[5].ID {
		t.Fatalf("unexpected second tunnel page: %#v", pageTwo)
	}

	pageThree, err := s.ListTunnelsPage(project.ID, 3)
	if err != nil {
		t.Fatal(err)
	}
	if pageThree.Total != 11 || len(pageThree.Items) != 1 || pageThree.HasNext || pageThree.Items[0].ID != tunnels[0].ID {
		t.Fatalf("unexpected third tunnel page: %#v", pageThree)
	}
	pageBeyondRange, err := s.ListTunnelsPage(project.ID, int(^uint(0)>>1))
	if err != nil {
		t.Fatal(err)
	}
	if pageBeyondRange.Items == nil || len(pageBeyondRange.Items) != 0 || pageBeyondRange.HasNext {
		t.Fatalf("very large out-of-range page should be empty: %#v", pageBeyondRange)
	}

	emptyPage, err := s.ListTunnelsPage("missing-project", 1)
	if err != nil {
		t.Fatal(err)
	}
	if emptyPage.Items == nil || emptyPage.Total != 0 || emptyPage.HasNext {
		t.Fatalf("empty tunnel page should contain [] and no next page: %#v", emptyPage)
	}

	active, err := s.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "active", 4000, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTunnel(active.ID); !errors.Is(err, ErrTunnelActive) {
		t.Fatalf("active tunnel deletion should be rejected, got %v", err)
	}
	if _, err := s.GetTunnel(active.ID); err != nil {
		t.Fatalf("active tunnel should remain after rejected deletion: %v", err)
	}

	closed, err := s.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "closed", 4001, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CloseTunnel(closed.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTunnel(closed.ID); err != nil {
		t.Fatalf("closed tunnel should be deletable: %v", err)
	}
	if _, err := s.GetTunnel(closed.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted closed tunnel should be absent, got %v", err)
	}

	expired, err := s.CreateTunnel(project.ID, mount.ID, enrollment.Luna.ID, "expired", 4002, time.Now().UTC().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteTunnel(expired.ID); err != nil {
		t.Fatalf("expired tunnel should be deletable: %v", err)
	}
	if _, err := s.GetTunnel(expired.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted expired tunnel should be absent, got %v", err)
	}

	if err := s.DeleteTunnel("missing-tunnel"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing tunnel deletion should return sql.ErrNoRows, got %v", err)
	}
}

func TestTunnelReconciliationPreservesFreshAndRunningTargets(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tunnels.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	project, err := s.CreateProject("project")
	if err != nil {
		t.Fatal(err)
	}
	device, err := s.CreateLuna("Luna")
	if err != nil {
		t.Fatal(err)
	}
	mount, err := s.AddMountWithMetadata(project.ID, device.Luna.ID, t.TempDir(), "local", "", true, false, false, false, true)
	if err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-time.Hour)
	for _, test := range []struct {
		process string
		created time.Time
		closed  bool
	}{
		{"running", cutoff.Add(-time.Hour), false},
		{"missing", cutoff.Add(-time.Hour), true},
		{"starting", cutoff.Add(time.Minute), false},
		{"stopped", cutoff.Add(time.Minute), true},
	} {
		tunnel, err := s.CreateTunnel(project.ID, mount.ID, device.Luna.ID, test.process, 1234, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB().Exec("UPDATE tunnels SET created_at=? WHERE id=?", test.created.UTC().Format(time.RFC3339Nano), tunnel.ID); err != nil {
			t.Fatal(err)
		}
		if err := s.ReconcileLunaTunnels(t.Context(), device.Luna.ID, cutoff, []protocol.ProcessInfo{{ID: "running", Running: true}, {ID: "stopped"}}); err != nil {
			t.Fatal(err)
		}
		tunnel, err = s.GetTunnel(tunnel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if (tunnel.ClosedAt != nil) != test.closed {
			t.Errorf("process %s: expected closed %v, got %v", test.process, test.closed, tunnel.ClosedAt)
		}
	}
}
