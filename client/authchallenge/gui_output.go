package authchallenge

import (
	"context"
	"io"
	"os"
	"sync"
	"time"
)

// BindGUIOutput routes logs and protocol messages through the same pipe.
// Call once at startup, before starting the proxy or authentication.
func BindGUIOutput(ctx context.Context) io.Writer {
	h := guiSession()
	if h == nil {
		return os.Stdout
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	h.output = &guiOutput{dst: h.output, shutdown: ctx.Done(), onBroken: h.triggerStop}
	return h.output
}

// An inherited stdout may be a blocking pipe without deadline support. Keep
// at most one write in flight. After shutdown allow one short flush, then
// abandon the pipe for the rest of this process, even if its reader survives.
type guiOutput struct {
	mu       sync.Mutex
	dst      io.Writer
	shutdown <-chan struct{}
	onBroken func()
}

func (w *guiOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dst == nil {
		return 0, io.ErrClosedPipe
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	// Write can return before the OS call does. Never retain the caller's buffer.
	buf := append([]byte(nil), p...)
	go func(dst io.Writer) {
		n, err := dst.Write(buf)
		done <- result{n, err}
	}(w.dst)
	var r result
	select {
	case r = <-done:
	case <-w.shutdown:
		select {
		case r = <-done:
		case <-time.After(250 * time.Millisecond):
			w.dst = nil
			return 0, io.ErrClosedPipe
		}
	}
	if isBrokenPipeError(r.err) {
		w.dst = nil
		w.onBroken()
	}
	return r.n, r.err
}
