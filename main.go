package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const serviceName = "FreshnessHub"

var version = "1.3.1"

func defaultDataDir() string {
	exe, err := os.Executable()
	if err == nil {
		return filepath.Join(filepath.Dir(exe), "data")
	}
	return "data"
}

func main() {
	args := os.Args[1:]
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}
	autoSub := ""
	if cmd == "autostart" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		autoSub = args[0]
		args = args[1:]
	}

	fs := flag.NewFlagSet("freshness-hub", flag.ExitOnError)
	dataDir := fs.String("data", defaultDataDir(), "数据目录（存放 config.json 与密钥）")
	addr := fs.String("addr", "", "监听地址，默认取配置里的 127.0.0.1:17080")
	serviceMode := fs.Bool("service", false, "内部参数：以系统服务方式运行")
	showVersion := fs.Bool("version", false, "显示版本号")
	_ = fs.Parse(args)

	if *showVersion || cmd == "version" {
		fmt.Printf("freshness-hub %s\n", version)
		return
	}

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		absData = *dataDir
	}

	switch cmd {
	case "run":
		if *serviceMode {
			if err := runAsService(absData, *addr); err != nil {
				log.Fatalf("服务运行失败: %v", err)
			}
			return
		}
		if err := runInteractive(absData, *addr); err != nil {
			log.Fatalf("启动失败: %v", err)
		}
	case "autostart":
		exe, err := os.Executable()
		if err != nil {
			log.Fatalf("无法获取程序路径: %v", err)
		}
		if abs, err := filepath.Abs(exe); err == nil {
			exe = abs
		}
		switch autoSub {
		case "on":
			if err := setAutostart(exe, absData, true); err != nil {
				log.Fatalf("开启开机自启动失败: %v", err)
			}
			fmt.Println("已开启开机自启动")
		case "off":
			if err := setAutostart(exe, absData, false); err != nil {
				log.Fatalf("关闭开机自启动失败: %v", err)
			}
			fmt.Println("已关闭开机自启动")
		default:
			if isAutostartEnabled() {
				fmt.Println("开机自启动：已开启")
			} else {
				fmt.Println("开机自启动：未开启")
			}
		}
	case "install":
		exe, err := os.Executable()
		if err != nil {
			log.Fatalf("无法获取程序路径: %v", err)
		}
		if err := installService(exe, absData); err != nil {
			log.Fatalf("安装开机自启失败: %v", err)
		}
		fmt.Printf("已安装开机自启服务 %s，数据目录: %s\n", serviceName, absData)
	case "uninstall":
		if err := uninstallService(); err != nil {
			log.Fatalf("卸载开机自启失败: %v", err)
		}
		fmt.Printf("已卸载开机自启服务 %s\n", serviceName)
	default:
		fmt.Printf("用法: %s [run|autostart on|off|install|uninstall|version] [-data 目录] [-addr 监听地址]\n", filepath.Base(os.Args[0]))
		os.Exit(2)
	}
}

func runConsole(dataDir, addrOverride string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return startServer(ctx, dataDir, addrOverride)
}

func startServer(ctx context.Context, dataDir, addrOverride string) error {
	store, err := NewStore(dataDir)
	if err != nil {
		return err
	}
	checker := NewChecker(store)
	checkCtx, cancelCheck := context.WithCancel(context.Background())
	defer cancelCheck()
	go checker.Start(checkCtx)

	handler := NewServer(store, checker).Handler()
	lastGood := ""
	for {
		listen := store.Settings().Listen
		if addrOverride != "" {
			listen = addrOverride
		}
		if listen == "" {
			listen = "127.0.0.1:17080"
		}
		ln, lerr := net.Listen("tcp", listen)
		if lerr != nil && lastGood != "" && listen != lastGood {
			// 新监听地址绑定失败（如端口被占）：回退到上一个可用地址继续服务
			log.Printf("监听地址 %s 启动失败（%v），回退到 %s", listen, lerr, lastGood)
			listen = lastGood
			ln, lerr = net.Listen("tcp", listen)
		}
		if lerr != nil {
			return fmt.Errorf("监听 %s 失败: %w", listen, lerr)
		}
		lastGood = listen

		srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		errCh := make(chan error, 1)
		go func() {
			log.Printf("数据新鲜度工作台已启动: http://%s （数据目录: %s）", listen, dataDir)
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
			close(errCh)
		}()

		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
			return nil
		case err := <-errCh:
			if err != nil {
				return err
			}
			return nil
		case <-store.ListenChanged():
			if addrOverride != "" {
				continue // 命令行 -addr 优先
			}
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = srv.Shutdown(shutdownCtx)
			cancel()
			<-errCh // 等旧监听完全退出释放端口
			log.Printf("监听地址已变更，正在切换到新地址…")
		}
	}
}
