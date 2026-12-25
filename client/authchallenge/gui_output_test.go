package authchallenge

import (
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestGUIOutputAbandonsOnlyOneBlockedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		stop := make(chan struct{})
		out := &guiOutput{dst: writer, shutdown: stop, onBroken: func() { t.Error("unexpected broken pipe") }}
		data := []byte("first")
		result := make(chan error, 1)
		go func() { _, err := out.Write(data); result <- err }()
		synctest.Wait()
		// Slow readers are allowed while the GUI still owns the core.
		time.Sleep(time.Minute)
		if len(result) != 0 {
			t.Fatal("write timed out before shutdown")
		}
		start := time.Now()
		close(stop)
		if err := <-result; !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("shutdown write: %v", err)
		}
		if _, err := out.Write([]byte("second")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("write after timeout: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("writers waited for separate timeouts: %v", elapsed)
		}
		// A late reader must see the original bytes even after Write returns.
		data[0] = 'X'
		buf := make([]byte, len(data))
		if _, err := io.ReadFull(reader, buf); err != nil || string(buf) != "first" {
			t.Fatalf("late read: %q, %v", buf, err)
		}
	})
}

func TestGUIOutputBrokenLogStopsSession(t *testing.T) {
	stopped := make(chan struct{})
	out := &guiOutput{dst: guiErrorWriter{err: io.ErrClosedPipe}, shutdown: stopped, onBroken: func() { close(stopped) }}
	for range 2 {
		if _, err := out.Write([]byte("log")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("write: %v", err)
		}
	}
	select {
	case <-stopped:
	default:
		t.Fatal("broken log pipe did not stop session")
	}
}
