//go:build unix

package authchallenge

import (
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func isBrokenPipeError(err error) bool {
	return errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE)
}

func resolveParentPID(envPID string, currentPPID int) (int, bool) {
	if trimmed := strings.TrimSpace(envPID); trimmed != "" {
		pid, err := strconv.Atoi(trimmed)
		if err == nil && pid > 1 {
			return pid, true
		}
	}
	if currentPPID > 1 {
		return currentPPID, true
	}
	return 0, false
}

func startParentExitWatch(envPID string, stopCh <-chan struct{}, onExit func()) {
	parentPID, ok := resolveParentPID(envPID, os.Getppid())
	if !ok {
		return
	}
	go watchProcessExit(parentPID, true, stopCh, onExit)
}

func processExited(pid int, isParent bool) bool {
	if isParent {
		return os.Getppid() != pid
	}
	return errors.Is(unix.Kill(pid, 0), unix.ESRCH)
}

func pollParentExit(pid int, isParent bool, stopCh <-chan struct{}, onExit func()) {
	if pid <= 1 || onExit == nil {
		return
	}
	if processExited(pid, isParent) {
		onExit()
		return
	}
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			if processExited(pid, isParent) {
				onExit()
				return
			}
		}
	}
}
