//go:build !windows

package main

import "errors"

// runInteractive 非 Windows 平台保持控制台/服务方式运行
func runInteractive(dataDir, addrOverride string) error {
	return runConsole(dataDir, addrOverride)
}

func setAutostart(exe, dataDir string, on bool) error {
	return errors.New("Linux 下请使用 install / uninstall 子命令（systemd）管理开机自启")
}

func isAutostartEnabled() bool { return false }