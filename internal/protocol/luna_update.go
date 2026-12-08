package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/mod/semver"
)

const (
	LunaUpdateCapability  = "remote_update"
	TypeLunaUpdate        = "luna_update"
	TypeLunaUpdateFailure = "luna_update_failure"
)

// Only Terra's administrator API can issue this control message. The download
// origin, local executable path and restart method are all chosen by Luna.
type LunaUpdateRequest struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type LunaUpdateFailure struct {
	ID      string `json:"id"`
	Message string `json:"message"`
}

func validUpdateID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}

func (f *LunaUpdateFailure) Valid() bool {
	return f != nil && validUpdateID(f.ID) && len(f.Message) <= 4096 && strings.TrimSpace(f.Message) != ""
}

func (r LunaUpdateRequest) Validate() error {
	if !validUpdateID(r.ID) {
		return errors.New("invalid update ID")
	}
	if _, ok := CompareLunaVersions(r.Version, r.Version); !ok {
		return errors.New("invalid target Luna version")
	}
	if len(r.SHA256) != 2*sha256.Size {
		return errors.New("invalid update SHA-256")
	}
	if _, err := hex.DecodeString(r.SHA256); err != nil {
		return errors.New("invalid update SHA-256")
	}
	return nil
}

// CompareLunaVersions returns a negative value when current is older than target.
func CompareLunaVersions(current, target string) (int, bool) {
	version := func(s string) string { return "v" + strings.TrimPrefix(s, "v") }
	a, b := version(current), version(target)
	if len(a) > 128 || len(b) > 128 || !semver.IsValid(a) || !semver.IsValid(b) {
		return 0, false
	}
	return semver.Compare(a, b), true
}
