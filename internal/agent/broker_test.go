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
