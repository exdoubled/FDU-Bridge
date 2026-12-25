//go:build darwin

package authchallenge

import (
	"errors"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

const parentWatchWakeIdent = 1

func watchProcessExit(pid int, isParent bool, stopCh <-chan struct{}, onExit func()) {
	if pid <= 1 || onExit == nil {
		return
	}
	if processExited(pid, isParent) {
		onExit()
		return
	}

	kq, err := unix.Kqueue()
	if err != nil {
		pollParentExit(pid, isParent, stopCh, onExit)
		return
	}
	unix.CloseOnExec(kq)
	defer func() { _ = unix.Close(kq) }()

	userChange := []unix.Kevent_t{{
		Ident:  parentWatchWakeIdent,
		Filter: unix.EVFILT_USER,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
	}}
	if err := keventRegister(kq, userChange); err != nil {
		pollParentExit(pid, isParent, stopCh, onExit)
		return
	}

	procChange := []unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	if err := keventRegister(kq, procChange); err != nil {
		if errors.Is(err, unix.ESRCH) {
			onExit()
			return
		}
		pollParentExit(pid, isParent, stopCh, onExit)
		return
	}

	// Re-check after registration in case the parent exited and its PID was
	// recycled before EVFILT_PROC attached.
	if isParent && os.Getppid() != pid {
		onExit()
		return
	}

	stopDone := make(chan struct{})
	var wakeWG sync.WaitGroup
	if stopCh != nil {
		wakeWG.Add(1)
		go func() {
			defer wakeWG.Done()
			select {
			case <-stopCh:
				wake := []unix.Kevent_t{{
					Ident:  parentWatchWakeIdent,
					Filter: unix.EVFILT_USER,
					Fflags: unix.NOTE_TRIGGER,
				}}
				_ = keventRegister(kq, wake)
			case <-stopDone:
			}
		}()
	}
	defer func() {
		close(stopDone)
		wakeWG.Wait()
	}()

	events := make([]unix.Kevent_t, 2)
	for {
		if stopCh != nil {
			select {
			case <-stopCh:
				return
			default:
			}
		}
		if isParent && os.Getppid() != pid {
			onExit()
			return
		}
		n, err := unix.Kevent(kq, nil, events, nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			pollParentExit(pid, isParent, stopCh, onExit)
			return
		}
		for i := 0; i < n; i++ {
			ev := events[i]
			if ev.Filter == unix.EVFILT_USER {
				return
			}
			if ev.Filter == unix.EVFILT_PROC && ev.Fflags&unix.NOTE_EXIT != 0 {
				onExit()
				return
			}
		}
	}
}

func keventRegister(kq int, changes []unix.Kevent_t) error {
	for {
		_, err := unix.Kevent(kq, changes, nil, nil)
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}
