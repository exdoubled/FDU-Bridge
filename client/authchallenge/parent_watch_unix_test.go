//go:build unix

package authchallenge

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestParentWatchHelperProcess(t *testing.T) {
	if os.Getenv("FDU_PARENT_WATCH_TEST_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func startParentWatchHelper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestParentWatchHelperProcess$")
	cmd.Env = append(os.Environ(), "FDU_PARENT_WATCH_TEST_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	return cmd
}

func TestGUIEmitEPIPETriggersStop(t *testing.T) {
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()

	pipeErr := &os.PathError{Op: "write", Path: "/dev/stdout", Err: syscall.EPIPE}
	h := newGUIHandler(input, guiErrorWriter{err: pipeErr})
	if err := h.emit(map[string]any{"kind": "traffic", "data": map[string]any{}}); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("emit error = %v, want EPIPE", err)
	}
	select {
	case <-h.stop:
	case <-time.After(time.Second):
		t.Fatal("EPIPE write did not close GUI stop channel")
	}
}

func TestResolveParentPID(t *testing.T) {
	tests := []struct {
		name        string
		envPID      string
		currentPPID int
		wantPID     int
		wantOK      bool
	}{
		{name: "explicit env pid overrides init ppid", envPID: "12345", currentPPID: 1, wantPID: 12345, wantOK: true},
		{name: "fallback to current ppid", envPID: "", currentPPID: 4321, wantPID: 4321, wantOK: true},
		{name: "skip init ppid when env unset", envPID: "", currentPPID: 1, wantPID: 0, wantOK: false},
		{name: "ignore init env pid", envPID: "1", currentPPID: 1, wantPID: 0, wantOK: false},
		{name: "invalid env falls back to ppid", envPID: "invalid", currentPPID: 4321, wantPID: 4321, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPID, gotOK := resolveParentPID(tc.envPID, tc.currentPPID)
			if gotPID != tc.wantPID || gotOK != tc.wantOK {
				t.Fatalf("resolveParentPID(%q, %d) = (%d, %v), want (%d, %v)", tc.envPID, tc.currentPPID, gotPID, gotOK, tc.wantPID, tc.wantOK)
			}
		})
	}
}

func TestWatchProcessExitNotifiesWhenTargetExits(t *testing.T) {
	cmd := startParentWatchHelper(t)
	stopCh := make(chan struct{})
	defer close(stopCh)

	exited := make(chan struct{})
	var exitedOnce sync.Once
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		watchProcessExit(cmd.Process.Pid, false, stopCh, func() {
			exitedOnce.Do(func() { close(exited) })
		})
	}()

	select {
	case <-exited:
		t.Fatal("watcher triggered while target process was still alive")
	case <-time.After(50 * time.Millisecond):
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper process: %v", err)
	}
	_ = cmd.Wait()

	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not trigger after target process exited")
	}
	select {
	case <-watchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher goroutine did not exit after triggering")
	}
}

func TestWatchProcessExitAlreadyDeadNotifiesImmediately(t *testing.T) {
	cmd := startParentWatchHelper(t)
	pid := cmd.Process.Pid
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper process: %v", err)
	}
	_ = cmd.Wait()

	exited := make(chan struct{})
	var exitedOnce sync.Once
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		watchProcessExit(pid, false, nil, func() {
			exitedOnce.Do(func() { close(exited) })
		})
	}()

	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not notify for already-exited PID")
	}
	select {
	case <-watchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not exit after notifying")
	}
}

func TestWatchProcessExitCancelsCleanlyOnStop(t *testing.T) {
	cmd := startParentWatchHelper(t)
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	stopCh := make(chan struct{})
	exited := make(chan struct{})
	var exitedOnce sync.Once
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		watchProcessExit(cmd.Process.Pid, false, stopCh, func() {
			exitedOnce.Do(func() { close(exited) })
		})
	}()

	time.Sleep(50 * time.Millisecond)
	close(stopCh)

	select {
	case <-watchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not exit when stopCh closed")
	}
	select {
	case <-exited:
		t.Fatal("watcher triggered onExit after being stopped")
	default:
	}
}
