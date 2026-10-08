// Package keepawake holds temporary operating-system power assertions for the
// lifetime of Luna. It never changes the user's persistent power settings.
package keepawake

import (
	"errors"
	"fmt"
	"io"
	"runtime"
)

type Mode string

const (
	Off     Mode = "off"
	System  Mode = "system"
	Display Mode = "display"
)

var ErrUnsupported = errors.New("keep-awake is supported on Windows and macOS only")

// Resolve gives old configuration files the default display-and-system mode.
func Resolve(mode Mode) (Mode, error) {
	if mode == "" {
		return Display, nil
	}
	switch mode {
	case Off, System, Display:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid keep-awake mode %q: use off, system, or display", mode)
	}
}

func Supported() bool {
	return runtime.GOOS == "windows" || runtime.GOOS == "darwin"
}

// Acquire requests a temporary power assertion. The caller must Close it when
// Luna stops. Supported backends also release their assertion if Luna crashes.
// Off succeeds on every platform without consulting any operating-system API.
func Acquire(mode Mode) (io.Closer, error) {
	mode, err := Resolve(mode)
	if err != nil {
		return nil, err
	}
	if mode == Off {
		return noAssertion{}, nil
	}
	return acquire(mode)
}

type noAssertion struct{}

func (noAssertion) Close() error { return nil }
