package services

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mythologyli/zju-connect/routing"
)

// Exercise the same executable and inherited pipes as the macOS GUI. All
// configuration, authentication and listeners are local to the test.
func TestManagedCoreLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and launches the standalone core")
	}
	// The Darwin startup hook removes these legacy resolvers even without TUN.
	for _, name := range []string{"/etc/resolver/zju.edu.cn", "/etc/resolver/cc98.org"} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Skipf("refusing to run the startup hook with %s present or inaccessible", name)
		}
	}
	core := filepath.Join(t.TempDir(), "fdu-connect")
	build := exec.Command("go", "build", "-mod=readonly", "-o", core, ".")
	build.Dir = "../.."
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build core: %v\n%s", err, out)
	}
	for _, protocol := range []string{"atrust", "easyconnect"} {
		t.Run(protocol, func(t *testing.T) { testBackendShutdown(t, core, protocol) })
	}
	for _, mode := range []string{"broken-stdout", "full-stdout-eof", "full-stdout-sigterm", "full-stdout-parent"} {
		t.Run(mode, func(t *testing.T) { testCorePipeShutdown(t, core, mode) })
	}
}

func managedCoreFixture(t *testing.T, protocol string) (string, *net.TCPListener, []string) {
	t.Helper()
	dir := t.TempDir()
	var listeners []*net.TCPListener
	for i := 0; i < 3; i++ {
		l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		listeners = append(listeners, l)
	}
	addrs := []string{listeners[1].Addr().String(), listeners[2].Addr().String()}
	raw := fmt.Sprintf(`protocol = %q
server_address = "127.0.0.1"
server_port = %d
auth_type = "auth/psw"
username = "fixture"
password = "fixture"
bind_interface = "lo0"
socks_bind = %q
http_bind = %q
tun_mode = false
add_route = false
dns_hijack = false
fake_ip = false
client_data_file = ""
dns_server_bind = ""
[routing]
enabled = %t
upstream_proxy = "direct"
rules_file = "rules.json"
`, protocol, listeners[0].Addr().(*net.TCPAddr).Port, addrs[0], addrs[1], protocol == "atrust")
	if err := os.WriteFile(filepath.Join(dir, "client.toml"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	rules := `{"version":1,"domains":[],"domain_suffixes":[],"ip_cidrs":[]}`
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), []byte(rules), 0600); err != nil {
		t.Fatal(err)
	}
	listeners[1].Close()
	listeners[2].Close()
	return dir, listeners[0], addrs
}

func testBackendShutdown(t *testing.T, core, protocol string) {
	dir, listener, addrs := managedCoreFixture(t, protocol)
	b, err := NewBackend(dir, filepath.Join(dir, "FDU Connect"))
	if err != nil {
		t.Fatal(err)
	}
	b.runtime.FindCores = func(uint32) []uint32 { return nil }
	b.runtime.Core = core
	if err := b.runtime.Start(filepath.Join(dir, "client.toml"), nil, ""); err != nil {
		t.Fatal(err)
	}
	defer b.runtime.Kill()
	pid := int(b.runtime.PID())
	if pid <= 1 {
		t.Fatal("core exited early")
	}
	if group, err := syscall.Getpgid(pid); err != nil || group != pid {
		t.Fatalf("pid=%d pgid=%d err=%v", pid, group, err)
	}
	// Hold a real TLS handshake open while the GUI requests shutdown.
	listener.SetDeadline(time.Now().Add(4 * time.Second))
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	b.Shutdown()
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Errorf("shutdown took %v during handshake", elapsed)
	}
	if b.runtime.Running() || syscall.Kill(pid, 0) != syscall.ESRCH {
		t.Fatalf("pid %d survived", pid)
	}
	for _, addr := range addrs {
		l, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatal(err)
		}
		l.Close()
	}
}

func testCorePipeShutdown(t *testing.T, core, mode string) {
	dir, listener, _ := managedCoreFixture(t, "atrust")
	listener.Close() // Authentication fails locally, both proxies stay up.
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	defer wr.Close()
	cmd := exec.Command(core, "-config", "client.toml")
	parentExit := mode == "full-stdout-parent"
	if parentExit {
		// The shell must stay alive as the real owner of the core. Keep the
		// test end of both pipes open when terminating only that shell.
		cmd = exec.Command("/bin/sh", "-c", `export FDU_CONNECT_GUI_PID=$$; "$1" -config client.toml; exit $?`, "parent", core)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	cmd.Dir = dir
	cmd.Env = []string{"FDU_CONNECT_GUI=1", fmt.Sprintf("FDU_CONNECT_GUI_PID=%d", os.Getpid()), "HOME=" + dir, "PATH=/usr/bin:/bin"}
	cmd.Stdout = wr
	input, stdin, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	cmd.Stdin = input
	err = cmd.Start()
	input.Close()
	if err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	defer func() {
		if parentExit && t.Failed() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		_ = cmd.Process.Kill()
		<-exited
	}()
	ready := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(rd)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "Campus VPN unavailable") {
				close(ready)
				return
			}
		}
	}()
	select {
	case <-ready:
	case <-exited:
		t.Fatalf("core exited early: %v", cmd.ProcessState)
	case <-time.After(4 * time.Second):
		t.Fatal("timed out awaiting local proxy")
	}
	readStatus := func() routing.RuleFileStatus {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "rules.json.status.json"))
		var status routing.RuleFileStatus
		if err != nil || json.Unmarshal(data, &status) != nil || status.PID <= 1 {
			t.Fatalf("invalid rule status: %s (read error %v)", data, err)
		}
		return status
	}
	pid := readStatus().PID
	if parentExit {
		if group, err := syscall.Getpgid(pid); pid == cmd.Process.Pid || group != cmd.Process.Pid || err != nil {
			t.Fatalf("wrong child pid=%d pgid=%d owner=%d err=%v", pid, group, cmd.Process.Pid, err)
		}
	} else if pid != cmd.Process.Pid {
		t.Fatalf("rule status is for pid %d, want %d", pid, cmd.Process.Pid)
	}
	if mode == "broken-stdout" {
		wr.Close()
		rd.Close() // Keep stdin open. The write failure must initiate cleanup.
	} else {
		fillCorePipe(t, wr)
		wr.Close()
		// Let the periodic traffic write block before requesting shutdown.
		time.Sleep(1200 * time.Millisecond)
		switch mode {
		case "full-stdout-eof":
			err = stdin.Close()
		case "full-stdout-sigterm":
			err = cmd.Process.Signal(syscall.SIGTERM)
		case "full-stdout-parent":
			err = cmd.Process.Kill()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-exited:
		if !parentExit && !cmd.ProcessState.Success() {
			t.Fatalf("unclean exit: %v", cmd.ProcessState)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("core still alive after shutdown")
	}
	if parentExit {
		deadline := time.Now().Add(3 * time.Second)
		for syscall.Kill(pid, 0) != syscall.ESRCH {
			if time.Now().After(deadline) {
				t.Fatalf("orphan %d survived its parent", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if status := readStatus(); status.PID != pid || status.Running {
		t.Fatalf("missing terminal rule status for pid %d: %+v", pid, status)
	}
}

func fillCorePipe(t *testing.T, wr *os.File) {
	t.Helper()
	fd := int(wr.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{4096, 256, 1} {
		buf := make([]byte, size)
		for {
			_, err := syscall.Write(fd, buf)
			if err == syscall.EAGAIN {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
}
