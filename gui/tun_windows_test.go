package main

import (
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/mythologyli/zju-connect/gui/internal/sysproc"
)

func TestTUNRestartMode(t *testing.T) {
	if mode, err := tunRestartMode([]string{"--minimized"}); mode != "" || err != nil {
		t.Fatal("ordinary startup requested TUN", mode, err)
	}
	for _, args := range [][]string{
		{enableTUNFlag},
		{enableTUNFlag, "0", "rule"},
		{enableTUNFlag, strconv.Itoa(os.Getpid()), "global"},
		{enableTUNFlag, "123", "invalid"},
	} {
		if _, err := tunRestartMode(args); err == nil {
			t.Fatal("accepted invalid relaunch", args)
		}
	}
	parent := exec.Command(os.Args[0], "-test.run=^$")
	if err := parent.Run(); err != nil {
		t.Fatal(err)
	}
	mode, err := tunRestartMode([]string{enableTUNFlag, strconv.Itoa(parent.Process.Pid), "global"})
	if sysproc.IsAdmin() {
		if mode != "global" || err != nil {
			t.Fatal("failed to resume elevated startup", mode, err)
		}
	} else if err == nil || mode != "" {
		t.Fatal("ordinary process accepted the elevated handoff")
	}
}
