//go:build windows

package main

import (
	"context"
	"fmt"
	"os"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

type serviceHandler struct {
	dataDir string
	addr    string
}

func (h *serviceHandler) Execute(args []string, r <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := startServer(ctx, h.dataDir, h.addr); err != nil {
			fmt.Fprintf(os.Stderr, "服务运行失败: %v\n", err)
		}
	}()

	status <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				<-done
				return false, 0
			}
		case <-done:
			return false, 0
		}
	}
}

func runAsService(dataDir, addr string) error {
	return svc.Run(serviceName, &serviceHandler{dataDir: dataDir, addr: addr})
}

func installService(exe, dataDir string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("无法连接 Windows 服务管理器（请以管理员身份运行终端后重试）: %w", err)
	}
	defer m.Disconnect()

	if s, err := m.OpenService(serviceName); err == nil {
		s.Close()
		return fmt.Errorf("服务 %s 已存在，如需重装请先执行 uninstall", serviceName)
	}

	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "数据新鲜度工作台 (FreshnessHub)",
		Description: "定时查询数据库最新数据时间，并在本机提供数据新鲜度看板",
		StartType:   mgr.StartAutomatic,
	}, "run", "-service", "-data", dataDir)
	if err != nil {
		return fmt.Errorf("创建服务失败（请以管理员身份运行）: %w", err)
	}
	defer s.Close()

	if err := s.Start(); err != nil {
		return fmt.Errorf("服务已创建但启动失败: %w", err)
	}
	return nil
}

func uninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("无法连接 Windows 服务管理器（请以管理员身份运行终端后重试）: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(serviceName)
	if err != nil {
		return fmt.Errorf("服务 %s 不存在或无法打开: %w", serviceName, err)
	}
	defer s.Close()

	_, _ = s.Control(svc.Stop)
	if err := s.Delete(); err != nil {
		return fmt.Errorf("删除服务失败: %w", err)
	}
	return nil
}