//go:build unix && !tun

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/mythologyli/zju-connect/client/authchallenge"
)

func TestCLIPromptStopsOnFirstSIGTERM(t *testing.T) {
	if os.Getenv("FDU_TEST_CLI_PROMPT") == "1" {
		ctx, stop := startShutdownContext(context.Background(), nil)
		defer stop()
		_, err := authchallenge.DefaultHandlerContext(ctx).HandleCodeChallenge(authchallenge.CodeChallenge{Message: "Code: "})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("prompt returned %v", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCLIPromptStopsOnFirstSIGTERM$")
	cmd.Env = append(os.Environ(), "FDU_TEST_CLI_PROMPT=1", "FDU_CONNECT_GUI=0")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	prompt := make([]byte, len("Code: "))
	if _, err := io.ReadFull(out, prompt); err != nil || string(prompt) != "Code: " {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("prompt %q: %v", prompt, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("prompt did not cancel cleanly on first SIGTERM: %v", err)
	}
}
