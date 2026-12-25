//go:build !windows

package core

import (
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func ignoreTerminateSignal() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
}

func TestStopAllowsSlowCleanupAfterProtocolStop(t *testing.T) {
	r, rec, config := newRuntime(t, false)
	r.Env = append(r.Env, "FDU_FAKE_CORE_SLOW_STOP=1")
	if err := r.Start(config, nil, "auth-info"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Kill() })
	waitFor(t, rec.connected, "connected state")
	started := make(chan struct{}, 1)
	r.mu.Lock()
	r.stdin = &observedWrite{r.stdin, started}
	r.mu.Unlock()
	result := make(chan bool, 1)
	go func() {
		stopped, err := r.Stop(12 * time.Second)
		result <- stopped && err == nil
	}()
	waitFor(t, started, "stop request")
	if stopped, err := r.Stop(100 * time.Millisecond); stopped || err != nil {
		t.Fatalf("concurrent stop: stopped=%v err=%v", stopped, err)
	}
	if !<-result {
		t.Fatal("first stop failed")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(config), "stopped.marker")); err != nil {
		t.Fatalf("cleanup interrupted: %v", r.cmd.ProcessState)
	}
}

func TestStopEscalatesToSIGTERMWhenChildIgnoresProtocol(t *testing.T) {
	r, rec, config := newRuntime(t, false)
	r.Env = append(r.Env, "FDU_FAKE_CORE_IGNORE_STOP=1")
	if err := r.Start(config, nil, "auth-info"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Kill() })
	waitFor(t, rec.connected, "connected state")

	stopped, err := r.Stop(3 * time.Second)
	if err != nil || !stopped {
		t.Fatalf("Stop did not escalate to SIGTERM: stopped=%v err=%v", stopped, err)
	}
	if r.Running() {
		t.Fatal("child still marked running after Stop succeeded")
	}
}

func TestKillTerminatesChildIgnoringSIGTERMAndReapsWithoutDeadlock(t *testing.T) {
	r, rec, config := newRuntime(t, false)
	r.Env = append(r.Env, "FDU_FAKE_CORE_IGNORE_STOP=1", "FDU_FAKE_CORE_IGNORE_TERM=1")
	if err := r.Start(config, nil, "auth-info"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Kill() })
	waitFor(t, rec.connected, "connected state")

	stopped, err := r.Stop(400 * time.Millisecond)
	if err != nil || stopped {
		t.Fatalf("Stop unexpectedly succeeded on SIGTERM-ignoring child: stopped=%v err=%v", stopped, err)
	}
	if !r.Running() {
		t.Fatal("expected child to still be running before Kill")
	}

	if err := r.Kill(); err != nil {
		t.Fatalf("Kill failed: %v", err)
	}
	if r.Running() {
		t.Fatal("child still marked running after Kill returned")
	}
}

// A closed control pipe only means that Stop was attempted.
func TestRepeatedStopRequiresReapedChild(t *testing.T) {
	r, rec, config := newRuntime(t, false)
	r.Env = append(r.Env, "FDU_FAKE_CORE_IGNORE_STOP=1", "FDU_FAKE_CORE_IGNORE_TERM=1")
	if err := r.Start(config, nil, "auth-info"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Kill() })
	waitFor(t, rec.connected, "connected state")
	pid := r.PID()
	for i := 1; i <= 2; i++ {
		stopped, err := r.Stop(150 * time.Millisecond)
		if err != nil || stopped || pid == 0 || r.PID() != pid {
			t.Fatalf("Stop #%d: stopped=%t err=%v pid=%d, want live pid %d", i, stopped, err, r.PID(), pid)
		}
	}
}

type observedWrite struct {
	io.WriteCloser
	started chan struct{}
}

func (w *observedWrite) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	return w.WriteCloser.Write(p)
}

func TestStopAndKillBypassBlockedStdin(t *testing.T) {
	r, rec, config := newRuntime(t, false)
	if err := r.Start(config, nil, "auth-info"); err != nil {
		t.Fatal(err)
	}
	// Freeze the reader and fill its actual OS pipe. Cleanup must work even
	// when testing a broken Kill implementation.
	p := r.cmd.Process
	t.Cleanup(func() { _ = p.Kill(); r.Wait() })
	waitFor(t, rec.connected, "connected state")
	if err := p.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	r.mu.Lock()
	r.stdin = &observedWrite{r.stdin, started}
	r.mu.Unlock()
	response := make(chan error, 1)
	go func() { response <- r.Respond(map[string]any{"code": strings.Repeat("a", 512*1024)}) }()
	waitFor(t, started, "blocked write")
	select {
	case err := <-response:
		t.Fatalf("expected blocked response, got %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	stop := make(chan bool, 1)
	go func() { stopped, _ := r.Stop(100 * time.Millisecond); stop <- stopped }()
	select {
	case stopped := <-stop:
		if stopped {
			t.Error("Stop reported a frozen child as reaped")
		}
	case <-time.After(time.Second):
		t.Error("Stop did not include the pipe write in its timeout")
	}
	kill := make(chan error, 1)
	go func() { kill <- r.Kill() }()
	select {
	case err := <-kill:
		if err != nil || r.Running() {
			t.Fatalf("Kill: running=%t err=%v", r.Running(), err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("Kill blocked behind the stalled response")
	}
	select {
	case <-response:
	case <-time.After(time.Second):
		t.Fatal("response writer survived child exit")
	}
}
