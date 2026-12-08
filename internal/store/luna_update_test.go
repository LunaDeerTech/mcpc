package store

import (
	"crypto/ed25519"
	"encoding/base64"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLunaUpdateConcurrentClaimsPersistThroughRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updates.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	enroll, err := s.CreateLuna("test")
	if err != nil {
		t.Fatal(err)
	}
	id, ctx := enroll.Luna.ID, t.Context()
	if _, err := s.EnrollLuna(enroll.Token, base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.PublicKeySize)), "1.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLunaRuntime(id, "1.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			ok, err := s.TryStartLunaUpdate(ctx, id, "1.0.0", "", string(rune('A'+i)), "2.0.0")
			if err != nil {
				t.Error(err)
			} else if ok {
				accepted.Add(1)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("%d dispatch claims for one device", accepted.Load())
	}
	u, err := s.LastLunaUpdate(ctx, id)
	if err != nil || u.ID == "" || u.State != "updating" {
		t.Fatalf("missing claim: %+v %v", u, err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLunaRuntime(id, "1.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishLunaUpdate(ctx, id, "different request", "failed", "old failure"); err != nil {
		t.Fatal(err)
	}
	out, err := s.LastLunaUpdate(ctx, id)
	if err != nil || out.ID != u.ID || out.State != "updating" {
		t.Fatalf("update changed before confirmation: %+v %v", out, err)
	}
	if err := s.FinishLunaUpdate(ctx, id, u.ID, "unconfirmed", "timed out"); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateLunaRuntime(id, "2.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	out, err = s.LastLunaUpdate(ctx, id)
	if err != nil || out.State != "succeeded" || out.Message != "" {
		t.Fatalf("late authenticated confirmation lost: %+v %v", out, err)
	}
	if ok, err := s.TryStartLunaUpdate(ctx, id, "1.0.0", u.ID, "stale", "2.0.0"); err != nil || ok {
		t.Fatalf("stale device version accepted: %v %v", ok, err)
	}
	if err := s.ReportLunaUpdateFailure(ctx, id, u.ID, "1.0.0", "stale failure"); err != nil {
		t.Fatal(err)
	}
	out, err = s.LastLunaUpdate(ctx, id)
	if err != nil || out.State != "succeeded" {
		t.Fatalf("a stale receipt from another connection erased confirmation: %+v %v", out, err)
	}
	if err := s.UpdateLunaRuntime(id, "1.0.0", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportLunaUpdateFailure(ctx, id, u.ID, "1.0.0", "rolled back"); err != nil {
		t.Fatal(err)
	}
	out, err = s.LastLunaUpdate(ctx, id)
	if err != nil || out.State != "failed" || out.Message != "rolled back" {
		t.Fatalf("matching rollback failure not recorded: %+v %v", out, err)
	}
	if err := s.RevokeLuna(id); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.TryStartLunaUpdate(ctx, id, "1.0.0", u.ID, "revoked", "3.0.0"); err != nil || ok {
		t.Fatalf("revoked device accepted: %v %v", ok, err)
	}
}
