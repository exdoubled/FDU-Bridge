package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/mythologyli/zju-connect/gui/internal/sysproc"
	"golang.org/x/sys/windows"
)

const enableTUNFlag = "--enable-tun"

func requestTUNRestart(executable, mode string) error {
	file, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	dir, _ := windows.UTF16PtrFromString(filepath.Dir(executable))
	args, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{enableTUNFlag, strconv.Itoa(os.Getpid()), mode}))
	if err != nil {
		return err
	}
	err = windows.ShellExecute(0, verb, file, args, dir, windows.SW_SHOWNORMAL)
	if errors.Is(err, windows.ERROR_CANCELLED) {
		return errors.New("已取消管理员授权，TUN 保持关闭")
	}
	if err != nil {
		return fmt.Errorf("无法以管理员身份重新打开 FDU Connect：%w", err)
	}
	return nil
}

func tunRestartMode(args []string) (string, error) {
	if len(args) == 0 || args[0] != enableTUNFlag {
		return "", nil
	}
	if len(args) != 3 || (args[2] != "rule" && args[2] != "global") {
		return "", errors.New("无效的 TUN 启动参数")
	}
	pid, err := strconv.ParseUint(args[1], 10, 32)
	if err != nil || pid == 0 || pid == uint64(os.Getpid()) {
		return "", errors.New("无效的原窗口进程号")
	}
	if !sysproc.IsAdmin() {
		return "", errors.New("开启 TUN 需要管理员权限")
	}
	// Wait for the old GUI to release Wails' single-instance lock before startup.
	parent, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return args[2], nil // The old GUI already exited.
	}
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(parent)
	event, err := windows.WaitForSingleObject(parent, 30000)
	if err != nil {
		return "", err
	}
	if event != windows.WAIT_OBJECT_0 {
		return "", errors.New("等待原窗口退出超时，TUN 未开启")
	}
	return args[2], nil
}
