//go:build !unix && !windows

package authchallenge

import (
	"errors"
	"io"
)

func isBrokenPipeError(err error) bool {
	return errors.Is(err, io.ErrClosedPipe)
}

func startParentExitWatch(string, <-chan struct{}, func()) {}
