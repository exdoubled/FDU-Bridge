//go:build !windows

package core

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

func ignoreTerminateSignal() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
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
