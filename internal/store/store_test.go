package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnrollmentMountAndBackup(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enrollment, err := s.CreateLuna("Desk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateLuna("desk"); err == nil {
		t.Fatal("expected case-insensitive Luna uniqueness")
	}
	key := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	luna, err := s.EnrollLuna(enrollment.Token, key, "1", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if luna.ID != enrollment.Luna.ID {
		t.Fatalf("enrolled wrong Luna: %s", luna.ID)
	}
	if _, err := s.EnrollLuna(enrollment.Token, key, "1", "linux", "amd64"); err == nil {
		t.Fatal("expected one-time token rejection")
	}
	project, err := s.CreateProject("Work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMount(project.ID, luna.ID, "/tmp/work", true, false, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMount(project.ID, luna.ID, "/tmp/WORK", true, false, false, false); err == nil {
		t.Fatal("expected case-insensitive canonical mount uniqueness")
	}
	backup := filepath.Join(dir, "backup.db")
	if err := s.Backup(backup); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(backup); err != nil || info.Size() == 0 {
		t.Fatalf("backup missing or empty: %v", err)
	}
}

func TestRevokeInvalidatesPendingEnrollment(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.CreateLuna("revoked")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeLuna(enrollment.Luna.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnrollLuna(enrollment.Token, "public-key", "1", "darwin", "arm64"); err == nil {
		t.Fatal("expected revocation to invalidate pending enrollment")
	}
}
