//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
)

const systemdUnitPath = "/etc/systemd/system/freshness-hub.service"

func runAsService(dataDir, addr string) error {
	return errors.New("Linux 下请通过 systemd 运行: 执行 install 子命令")
}

func installService(exe, dataDir string) error {
	unit := fmt.Sprintf(`[Unit]
Description=Freshness Hub - database data freshness monitor
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s run -data %s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, exe, dataDir)
	if err := os.WriteFile(systemdUnitPath, []byte(unit), 0o644); err != nil {
		return fmt.Errorf("写入 systemd 服务文件失败（请用 root 运行）: %w", err)
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload 失败: %v %s", err, string(out))
	}
	if out, err := exec.Command("systemctl", "enable", "--now", "freshness-hub").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable 失败: %v %s", err, string(out))
	}
	return nil
}

func uninstallService() error {
	_, _ = exec.Command("systemctl", "disable", "--now", "freshness-hub").CombinedOutput()
	if err := os.Remove(systemdUnitPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除 systemd 服务文件失败（请用 root 运行）: %w", err)
	}
	_, _ = exec.Command("systemctl", "daemon-reload").CombinedOutput()
	return nil
}