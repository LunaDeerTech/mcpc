package agent

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/LunaDeerTech/mcpc/internal/store"
)

func TestChallengeIsSingleUse(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	enrollment, err := db.CreateLuna("Desk")
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(public), "1", "darwin", "arm64"); err != nil {
		t.Fatal(err)
	}
	broker := NewBroker(db)
	nonce, _, err := broker.IssueChallenge(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := base64.RawURLEncoding.EncodeToString(ed25519.Sign(private, []byte(nonce+"|"+timestamp+"|"+enrollment.Luna.ID)))
	if err := broker.VerifyChallenge(enrollment.Luna.ID, nonce, signature, timestamp); err != nil {
		t.Fatal(err)
	}
	if err := broker.VerifyChallenge(enrollment.Luna.ID, nonce, signature, timestamp); err == nil {
		t.Fatal("expected challenge replay rejection")
	}
}

func TestCredentialRotationInvalidatesPendingChallenge(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "mcpc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	enrollment, err := db.CreateLuna("Rotate Desk")
	if err != nil {
		t.Fatal(err)
	}
	oldPublic, oldPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnrollLuna(enrollment.Token, base64.RawURLEncoding.EncodeToString(oldPublic), "1", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	broker := NewBroker(db)
	nonce, _, err := broker.IssueChallenge(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature := base64.RawURLEncoding.EncodeToString(ed25519.Sign(oldPrivate, []byte(nonce+"|"+timestamp+"|"+enrollment.Luna.ID)))

	rotated, err := db.RotateLunaToken(enrollment.Luna.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.VerifyChallenge(enrollment.Luna.ID, nonce, signature, timestamp); err == nil {
		t.Fatal("challenge issued before credential rotation must not authenticate afterward")
	}
	if _, _, err := broker.IssueChallenge(enrollment.Luna.ID); err == nil {
		t.Fatal("credential-less Luna should not receive a new challenge")
	}

	newPublic, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnrollLuna(rotated.Token, base64.RawURLEncoding.EncodeToString(newPublic), "2", "linux", "amd64"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := broker.IssueChallenge(enrollment.Luna.ID); err != nil {
		t.Fatalf("re-enrolled Luna should receive challenges again: %v", err)
	}
}
