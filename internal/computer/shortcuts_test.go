package computer

import (
	"errors"
	"slices"
	"testing"

	"github.com/LunaDeerTech/mcpc/internal/protocol"
)

func TestShortcutAliases(t *testing.T) {
	for _, tt := range []struct {
		keys []string
		want []string
	}{
		{[]string{"ArrowLeft", "Command", "Option"}, []string{"meta", "alt", "left"}},
		{[]string{"Return", "Control"}, []string{"ctrl", "enter"}},
		{[]string{"Win", "PgDn"}, []string{"meta", "pagedown"}},
		{[]string{"PgUp", "super"}, []string{"meta", "pageup"}},
		{[]string{"Esc"}, []string{"escape"}},
	} {
		a := protocol.ComputerActionRequest{Action: "key", Keys: tt.keys}
		if err := ValidateAction(&a, 0, 0); err != nil || !slices.Equal(a.Keys, tt.want) {
			t.Errorf("%v: got %v (%v), want %v", tt.keys, a.Keys, err, tt.want)
		}
	}
	for _, keys := range [][]string{{"cmd", "Meta"}, {"win", "super"}, {"Left", "ArrowLeft"}} {
		a := protocol.ComputerActionRequest{Action: "key", Keys: keys}
		if err := ValidateAction(&a, 0, 0); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("accepted duplicate physical key: %v", keys)
		}
	}
}
