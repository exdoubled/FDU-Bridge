//go:build !windows

package main

import "errors"

func requestTUNRestart(_, _ string) error {
	return errors.New("开启 TUN 需要 root 权限，请用 sudo 重新启动本程序")
}

func tunRestartMode(_ []string) (string, error) { return "", nil }
