//go:build !tun

package main

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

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
