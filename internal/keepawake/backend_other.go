//go:build !windows && !darwin

package keepawake

import "io"

func acquire(Mode) (io.Closer, error) {
	return nil, ErrUnsupported
}
