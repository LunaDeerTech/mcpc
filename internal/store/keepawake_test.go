package store

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestLunaKeepAwakePersistsThroughLifecycle(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "power.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.CreateLuna("Power policy")
	if err != nil {
		t.Fatal(err)
	}
	if enrollment.Luna.KeepAwakeMode != "display" || enrollment.Luna.KeepAwakeRevision != 1 {
		t.Fatalf("new Luna policy: %+v", enrollment.Luna)
	}
	for i, mode := range []string{"system", "display", "off", "off"} {
		luna, err := s.SetLunaKeepAwake(enrollment.Luna.ID, mode)
		if err != nil || luna.KeepAwakeMode != mode || luna.KeepAwakeRevision != int64(i+2) {
			t.Fatalf("save %q: %+v, %v", mode, luna, err)
		}
	}
	rotated, err := s.RotateLunaToken(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Luna.KeepAwakeMode != "off" || rotated.Luna.KeepAwakeRevision != 5 {
		t.Fatalf("rotation changed policy: %+v", rotated.Luna)
	}
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	luna, err := s.EnrollLuna(rotated.Token, base64.RawURLEncoding.EncodeToString(public), "next", "windows", "amd64")
	if err != nil || luna.KeepAwakeMode != "off" || luna.KeepAwakeRevision != 5 {
		t.Fatalf("enrollment changed policy: %+v, %v", luna, err)
	}
	if err := s.UpdateLunaRuntime(luna.ID, "newer", "windows", "arm64"); err != nil {
		t.Fatal(err)
	}
	listed, err := s.ListLunas()
	if err != nil || len(listed) != 1 || listed[0].KeepAwakeMode != "off" || listed[0].KeepAwakeRevision != 5 {
		t.Fatalf("runtime update/list changed policy: %+v, %v", listed, err)
	}
}

func TestLunaKeepAwakeRejectsInvalidMissingAndRevoked(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "power.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.CreateLuna("Power policy")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", "wrong", "DISPLAY", " off "} {
		if _, err := s.SetLunaKeepAwake(enrollment.Luna.ID, mode); !errors.Is(err, ErrInvalidKeepAwakeMode) {
			t.Fatalf("accepted invalid mode %q: %v", mode, err)
		}
	}
	if _, err := s.SetLunaKeepAwake("missing", "off"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing device: %v", err)
	}
	if err := s.RevokeLuna(enrollment.Luna.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLunaKeepAwake(enrollment.Luna.ID, "off"); !errors.Is(err, ErrLunaRevoked) {
		t.Fatalf("revoked device: %v", err)
	}
	luna, err := s.GetLuna(enrollment.Luna.ID)
	if err != nil || luna.KeepAwakeMode != "display" || luna.KeepAwakeRevision != 1 {
		t.Fatalf("rejected update changed policy: %+v, %v", luna, err)
	}
}

func TestLunaKeepAwakeConcurrentRetriesAdvanceRevision(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "power.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enrollment, err := s.CreateLuna("Power policy")
	if err != nil {
		t.Fatal(err)
	}
	const requests = 12
	var workers sync.WaitGroup
	revisions := make(chan int64, requests)
	for range requests {
		workers.Go(func() {
			luna, err := s.SetLunaKeepAwake(enrollment.Luna.ID, "off")
			if err != nil {
				t.Error(err)
				return
			}
			revisions <- luna.KeepAwakeRevision
		})
	}
	workers.Wait()
	close(revisions)
	seen := make(map[int64]bool)
	for revision := range revisions {
		seen[revision] = true
	}
	for revision := int64(2); revision <= requests+1; revision++ {
		if !seen[revision] {
			t.Fatalf("lost concurrent revision %d: %v", revision, seen)
		}
	}
	luna, err := s.GetLuna(enrollment.Luna.ID)
	if err != nil || luna.KeepAwakeRevision != requests+1 {
		t.Fatalf("lost concurrent update: %+v, %v", luna, err)
	}
}

func TestLunaKeepAwakeMigrationPreservesSavedPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE lunas (
		id TEXT PRIMARY KEY, name TEXT NOT NULL, public_key TEXT NOT NULL DEFAULT '',
		version TEXT NOT NULL DEFAULT '', os TEXT NOT NULL DEFAULT '', arch TEXT NOT NULL DEFAULT '',
		revoked INTEGER NOT NULL DEFAULT 0, last_seen TEXT NOT NULL DEFAULT '');
		INSERT INTO lunas(id,name) VALUES('legacy','Legacy Luna');`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	luna, err := s.GetLuna("legacy")
	if err != nil || luna.KeepAwakeMode != "display" || luna.KeepAwakeRevision != 1 {
		s.Close()
		t.Fatalf("legacy default: %+v, %v", luna, err)
	}
	if _, err := s.SetLunaKeepAwake("legacy", "off"); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	luna, err = s.GetLuna("legacy")
	if err != nil || luna.KeepAwakeMode != "off" || luna.KeepAwakeRevision != 2 {
		t.Fatalf("reopening overwrote saved policy: %+v, %v", luna, err)
	}
	var markers int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version=11`).Scan(&markers); err != nil || markers != 1 {
		t.Fatalf("migration marker: %d, %v", markers, err)
	}
}
