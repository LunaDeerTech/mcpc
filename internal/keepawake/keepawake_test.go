package keepawake

import (
	"errors"
	"testing"
)

func TestModesAndDefault(t *testing.T) {
	for _, tc := range []struct{ input, want Mode }{
		{"", Display}, {Off, Off}, {System, System}, {Display, Display},
	} {
		got, err := Resolve(tc.input)
		if err != nil || got != tc.want {
			t.Fatalf("Resolve(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
		}
	}
	for _, mode := range []Mode{"invalid", "false", "screen"} {
		if guard, err := Acquire(mode); err == nil || guard != nil {
			t.Fatalf("invalid mode %q acquired an assertion: %v, %v", mode, guard, err)
		}
	}
}

func TestOffWorksOnEveryPlatform(t *testing.T) {
	guard, err := Acquire(Off)
	if err != nil || guard == nil {
		t.Fatalf("off must work without native support: %v", err)
	}
	for range 2 {
		if err := guard.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnsupportedReportsFailureInsteadOfClaimingAwake(t *testing.T) {
	if Supported() {
		t.Skip("native backend is available")
	}
	for _, mode := range []Mode{System, Display} {
		guard, err := Acquire(mode)
		if guard != nil || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("unsupported platform must return no assertion: %v, %v", guard, err)
		}
	}
}
