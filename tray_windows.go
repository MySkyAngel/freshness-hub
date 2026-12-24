//go:build windows

package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

/* ---------- Win32 常量与结构 ---------- */

const (
	wmNull          = 0x0000
	wmClose         = 0x0010
	wmDestroy       = 0x0002
	wmLButtonDblClk = 0x0203
	wmRButtonUp     = 0x0205
	wmContextMenu   = 0x007B
	wmTray          = 0x8001 // WM_APP + 1

	nimAdd    = 0
	nimDelete = 2
	nifMessage = 1
	nifIcon    = 2
	nifTip     = 4

	mfString    = 0x0000
	mfChecked   = 0x0008
	mfSeparator = 0x0800

	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procRegisterClassExW         = user32.NewProc("RegisterClassExW")
	procCreateWindowExW          = user32.NewProc("CreateWindowExW")
	procDefWindowProcW           = user32.NewProc("DefWindowProcW")
	procGetMessageW              = user32.NewProc("GetMessageW")
	procTranslateMessage         = user32.NewProc("TranslateMessage")
	procDispatchMessageW         = user32.NewProc("DispatchMessageW")
	procPostQuitMessage          = user32.NewProc("PostQuitMessage")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procCreatePopupMenu          = user32.NewProc("CreatePopupMenu")
	procAppendMenuW              = user32.NewProc("AppendMenuW")
	procDestroyMenu              = user32.NewProc("DestroyMenu")
	procTrackPopupMenu           = user32.NewProc("TrackPopupMenu")
	procGetCursorPos             = user32.NewProc("GetCursorPos")
	procSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	procLoadIconW                = user32.NewProc("LoadIconW")
	procCreateIconFromResourceEx = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon              = user32.NewProc("DestroyIcon")
	procGetModuleHandleW         = kernel32.NewProc("GetModuleHandleW")
	procShellNotifyIconW         = shell32.NewProc("Shell_NotifyIconW")
)

type wndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     windows.Handle
	hIcon         windows.Handle
	hCursor       windows.Handle
	hbrBackground windows.Handle
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       windows.Handle
}

// notifyIconData 对应 Win32 NOTIFYICONDATAW（x64 下 976 字节）
type notifyIconData struct {
	cbSize           uint32
	hWnd             windows.HWND
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            windows.Handle
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     windows.Handle
}

type winMsg struct {
	hwnd    windows.HWND
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

type trayState struct {
	hwnd    windows.HWND
	icon    windows.Handle
	url     string
	exe     string
	dataDir string
	onQuit  func()
}

var tray *trayState

/* ---------- 托盘窗口过程 ---------- */

func wndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch uint32(msg) {
	case wmTray:
		switch uint32(lParam) {
		case wmRButtonUp, wmContextMenu:
			showTrayMenu()
		case wmLButtonDblClk:
			if tray != nil {
				openBrowserURL(tray.url)
			}
		}
		return 0
	case wmDestroy:
		removeTrayIcon(windows.HWND(hwnd))
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return ret
}

func showTrayMenu() {
	if tray == nil {
		return
	}
	hMenu, _, _ := procCreatePopupMenu.Call()
	add := func(flags, id uintptr, text string) {
		p, err := windows.UTF16PtrFromString(text)
		if err != nil {
			return
		}
		procAppendMenuW.Call(hMenu, flags, id, uintptr(unsafe.Pointer(p)))
		runtime.KeepAlive(p)
	}
	add(mfString, 1, "打开看板")
	autoFlag := uintptr(mfString)
	if isAutostartEnabled() {
		autoFlag |= mfChecked
	}
	add(autoFlag, 2, "开机自启动")
	procAppendMenuW.Call(hMenu, mfSeparator, 0, 0)
	add(mfString, 3, "退出")

	pt := struct{ X, Y int32 }{}
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(uintptr(tray.hwnd))
	cmd, _, _ := procTrackPopupMenu.Call(hMenu,
		tpmReturnCmd|tpmRightButton,
		uintptr(uint32(pt.X)), uintptr(uint32(pt.Y)), 0, uintptr(tray.hwnd), 0)
	procPostMessageW.Call(uintptr(tray.hwnd), wmNull, 0, 0)
	procDestroyMenu.Call(hMenu)

	switch cmd {
	case 1:
		openBrowserURL(tray.url)
	case 2:
		if err := setAutostart(tray.exe, tray.dataDir, !isAutostartEnabled()); err != nil {
			log.Printf("切换开机自启动失败: %v", err)
		}
	case 3:
		if tray.onQuit != nil {
			tray.onQuit()
		}
		procPostMessageW.Call(uintptr(tray.hwnd), wmClose, 0, 0)
	}
}

/* ---------- 托盘图标 ---------- */

//go:embed assets/app.ico
var appICO []byte

// icoEntry 从多尺寸 ICO 里挑出最接近 want 尺寸的条目字节（供 CreateIconFromResourceEx 使用）
func icoEntry(data []byte, want int) ([]byte, bool) {
	if len(data) < 6 || binary.LittleEndian.Uint16(data[0:]) != 0 || binary.LittleEndian.Uint16(data[2:]) != 1 {
		return nil, false
	}
	n := int(binary.LittleEndian.Uint16(data[4:]))
	if len(data) < 6+16*n {
		return nil, false
	}
	bestIdx, bestScore := -1, 1<<30
	for i := 0; i < n; i++ {
		e := data[6+16*i : 6+16*(i+1)]
		w := int(e[0])
		if w == 0 {
			w = 256
		}
		score := w - want
		if score < 0 {
			score = -score * 2 // 宁可偏大，缩放后更清晰
		}
		if score < bestScore {
			bestScore, bestIdx = score, i
		}
	}
	if bestIdx < 0 {
		return nil, false
	}
	e := data[6+16*bestIdx : 6+16*(bestIdx+1)]
	size := int(binary.LittleEndian.Uint32(e[8:]))
	off := int(binary.LittleEndian.Uint32(e[12:]))
	if off < 0 || size <= 0 || off+size > len(data) {
		return nil, false
	}
	return data[off : off+size], true
}

// makeTrayIcon 优先使用嵌入的专属图标（assets/app.ico），失败时退回代码绘制的绿色时钟/系统默认图标
func makeTrayIcon() windows.Handle {
	const sz = 32
	if res, ok := icoEntry(appICO, sz); ok {
		h, _, _ := procCreateIconFromResourceEx.Call(
			uintptr(unsafe.Pointer(&res[0])), uintptr(len(res)), 1, 0x00030000, sz, sz, 0)
		runtime.KeepAlive(res)
		if h != 0 {
			return windows.Handle(h)
		}
	}
	img := image.NewNRGBA(image.Rect(0, 0, sz, sz))
	green := color.NRGBA{0x1f, 0x9d, 0x55, 0xff}
	white := color.NRGBA{0xff, 0xff, 0xff, 0xff}
	cx, cy := 15.5, 15.5
	for y := 0; y < sz; y++ {
		for x := 0; x < sz; x++ {
			dx, dy := float64(x)-cx, float64(y)-cy
			if dx*dx+dy*dy <= 14.5*14.5 {
				img.SetNRGBA(x, y, green)
			}
		}
	}
	line := func(x0, y0, x1, y1 int) {
		const steps = 28
		for i := 0; i <= steps; i++ {
			x := x0 + (x1-x0)*i/steps
			y := y0 + (y1-y0)*i/steps
			for oy := 0; oy <= 1; oy++ {
				for ox := 0; ox <= 1; ox++ {
					px, py := x+ox, y+oy
					if px >= 0 && px < sz && py >= 0 && py < sz {
						img.SetNRGBA(px, py, white)
					}
				}
			}
		}
	}
	line(15, 15, 15, 7)
	line(15, 15, 23, 15)

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return 0
	}
	b := buf.Bytes()
	h, _, _ := procCreateIconFromResourceEx.Call(
		uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), 1, 0x00030000, sz, sz, 0)
	runtime.KeepAlive(b)
	if h == 0 {
		h, _, _ = procLoadIconW.Call(0, 32512) // IDI_APPLICATION
	}
	return windows.Handle(h)
}

func addTrayIcon(hwnd windows.HWND, hIcon windows.Handle) {
	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = nifMessage | nifIcon | nifTip
	nid.uCallbackMessage = wmTray
	nid.hIcon = hIcon
	copy(nid.szTip[:], windows.StringToUTF16("数据新鲜度工作台"))
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

func removeTrayIcon(hwnd windows.HWND) {
	var nid notifyIconData
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	runtime.KeepAlive(&nid)
}

func runTray(url, exe, dataDir string, onQuit func()) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, err := windows.UTF16PtrFromString("FreshnessHubTrayWindow")
	if err != nil {
		return err
	}
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   windows.NewCallback(wndProc),
		hInstance:     windows.Handle(hInst),
		lpszClassName: className,
	}
	ok, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	if ok == 0 {
		return errors.New("注册托盘窗口类失败")
	}

	hwnd, _, _ := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(className)),
		0, 0, 0, 0, 0, 0, 0, hInst, 0)
	if hwnd == 0 {
		return errors.New("创建托盘窗口失败")
	}
	icon := makeTrayIcon()
	tray = &trayState{
		hwnd:    windows.HWND(hwnd),
		icon:    icon,
		url:     url,
		exe:     exe,
		dataDir: dataDir,
		onQuit:  onQuit,
	}
	addTrayIcon(windows.HWND(hwnd), icon)

	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	if tray != nil && tray.icon != 0 {
		procDestroyIcon.Call(uintptr(tray.icon))
	}
	return nil
}

/* ---------- 打开浏览器 ---------- */

func openBrowserURL(u string) {
	// 监听 0.0.0.0 时本机浏览器用 127.0.0.1 打开
	u = strings.Replace(u, "://0.0.0.0", "://127.0.0.1", 1)
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	_ = cmd.Start()
}

/* ---------- 开机自启动（当前用户 Run 注册表项，无需管理员权限） ---------- */

const (
	runKeyPath   = `Software\Microsoft\Windows\CurrentVersion\Run`
	runValueName = "FreshnessHub"
)

func setAutostart(exe, dataDir string, on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if on {
		cmd := `"` + exe + `" run -data "` + dataDir + `"`
		return k.SetStringValue(runValueName, cmd)
	}
	if err := k.DeleteValue(runValueName); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

func isAutostartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(runValueName)
	return err == nil && strings.TrimSpace(v) != ""
}

/* ---------- 托盘模式主入口 ---------- */

func runInteractive(dataDir, addrOverride string) error {
	// 无控制台窗口：日志写到数据目录 app.log
	if err := os.MkdirAll(dataDir, 0o755); err == nil {
		if f, err := os.OpenFile(filepath.Join(dataDir, "app.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			log.SetOutput(f)
			defer f.Close()
		}
	}

	listen := addrOverride
	if listen == "" {
		if st, err := NewStore(dataDir); err == nil {
			listen = st.Settings().Listen
		}
	}
	if listen == "" {
		listen = "127.0.0.1:17080"
	}
	url := "http://" + listen

	// 单实例：端口已被占用说明前一个实例在运行，直接打开看板后退出
	if ln, err := net.Listen("tcp", listen); err != nil {
		openBrowserURL(url)
		return nil
	} else {
		_ = ln.Close()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() { srvDone <- startServer(ctx, dataDir, addrOverride) }()

	exe, _ := os.Executable()
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}

	if err := runTray(url, exe, dataDir, cancel); err != nil {
		cancel()
		return err
	}
	cancel()
	select {
	case err := <-srvDone:
		return err
	case <-time.After(2 * time.Second):
		return nil
	}
}