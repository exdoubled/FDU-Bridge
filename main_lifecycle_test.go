//go:build !tun

package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGUIToolCancelsHandshakeOnEOF(t *testing.T) {
	if tool := os.Getenv("FDU_TEST_GUI_TOOL"); tool != "" {
		os.Args = []string{os.Args[0], "-config", "test.toml", "-" + tool}
		main()
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"auth-info", "trust-device", "untrust-device"} {
		t.Run(tool, func(t *testing.T) {
			ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			dir := t.TempDir()
			config := fmt.Sprintf("protocol='atrust'\nserver_address='127.0.0.1'\nserver_port=%d\nauto_detect_interface=false\nclient_data_file='client.json'\n", ln.Addr().(*net.TCPAddr).Port)
			if err := os.WriteFile(filepath.Join(dir, "test.toml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestGUIToolCancelsHandshakeOnEOF$")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "FDU_CONNECT_GUI=1", fmt.Sprintf("FDU_CONNECT_GUI_PID=%d", os.Getpid()), "FDU_TEST_GUI_TOOL="+tool)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ln.SetDeadline(time.Now().Add(4 * time.Second))
			conn, err := ln.Accept()
			if err != nil {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatalf("accept: %v, stderr: %s", err, stderr.String())
			}
			defer conn.Close()
			// Keep TLS pending so the request can only finish via cancellation.
			in.Close()
			if err := cmd.Wait(); ctx.Err() != nil || !strings.Contains(stderr.String(), context.Canceled.Error()) {
				t.Fatalf("expected canceled request on EOF, wait=%v, stderr: %s", err, stderr.String())
			}
		})
	}
}

func TestWatchShutdownSignalsStopsOnGUIStopAndReleasesSignals(t *testing.T) {
	sigCh := make(chan os.Signal, 1)
	guiStop := make(chan struct{})
	var stopCount atomic.Int32

	ctx, cleanup := watchShutdownSignals(context.Background(), sigCh, guiStop, func() {
		stopCount.Add(1)
	})
	defer cleanup()

	close(guiStop)
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("shutdown context did not cancel when GUI stop closed")
	}
	if got := stopCount.Load(); got != 1 {
		t.Fatalf("signal.Stop call count = %d, want 1 immediately on GUI stop", got)
	}
	cleanup()
	if got := stopCount.Load(); got != 1 {
		t.Fatalf("signal.Stop call count after cleanup = %d, want 1", got)
	}
}

func TestWatchShutdownSignalsStopsOnSignalAndReleasesOnce(t *testing.T) {
	sigCh := make(chan os.Signal, 1)
	guiStop := make(chan struct{})
	var stopCount atomic.Int32

	ctx, cleanup := watchShutdownSignals(context.Background(), sigCh, guiStop, func() {
		stopCount.Add(1)
	})
	defer cleanup()

	sigCh <- os.Interrupt
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("shutdown context did not cancel on OS signal")
	}
	if got := stopCount.Load(); got != 1 {
		t.Fatalf("signal.Stop call count = %d, want 1 immediately on first signal", got)
	}
	cleanup()
	if got := stopCount.Load(); got != 1 {
		t.Fatalf("signal.Stop call count after cleanup = %d, want 1", got)
	}
}

func TestWatchShutdownSignalsParentCancelReleasesSignals(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 1)
	guiStop := make(chan struct{})
	var stopCount atomic.Int32

	ctx, cleanup := watchShutdownSignals(parent, sigCh, guiStop, func() {
		stopCount.Add(1)
	})

	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("shutdown context did not cancel when parent context canceled")
	}
	cleanup()
	if got := stopCount.Load(); got != 1 {
		t.Fatalf("signal.Stop call count = %d, want 1", got)
	}
}
