package main

import (
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

//go:embed icon.ico
var iconData []byte

//go:embed go2rtc.yaml
var defaultConfig []byte

const (
	appName     = "iCSee Bridge"
	appVersion  = "1.0.0"
	publicAddr  = "127.0.0.1:1984"
	internalAPI = "http://127.0.0.1:1985"
	playerURL   = "https://fredytv.github.io/icseeweb/"
	runKey      = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	runValue    = "iCSeeBridge"

	trayMessage = 0x8001
	updateMsg   = 0x8002

	wmDestroy         = 0x0002
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmRButtonUp       = 0x0205
	wmLButtonDblClk   = 0x0203
	wmNull            = 0x0000
	wmContextMenu     = 0x007B

	nimAdd     = 0x00000000
	nimDelete  = 0x00000002
	nimModify  = 0x00000001
	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfChecked   = 0x00000008
	mfSeparator = 0x00000800
	tpmRight    = 0x0002
	tpmReturn   = 0x0100

	idOpen      = 1001
	idAutostart = 1002
	idRestart   = 1003
	idExit      = 1004

	createNoWindow = 0x08000000
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	procLoadImageW             = user32.NewProc("LoadImageW")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW          = shell32.NewProc("ShellExecuteW")
	procMessageBoxW            = user32.NewProc("MessageBoxW")
	procSetProcessDPIAware     = user32.NewProc("SetProcessDPIAware")
	procCreateMutexW           = kernel32.NewProc("CreateMutexW")
	procGetModuleHandleW       = kernel32.NewProc("GetModuleHandleW")
)

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type point struct{ X, Y int32 }

type msgStruct struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
}

type guid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         guid
	HBalloonIcon     uintptr
}

type bridgeProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	log  *os.File
}

var (
	winProcCallback = syscall.NewCallback(wndProc)
	hwnd            uintptr
	tray            notifyIconData
	appDir          string
	mutexHandle     uintptr

	stateMu      sync.Mutex
	bridge       *bridgeProcess
	bridgeError  string
	shuttingDown bool
	proxyServer  *http.Server
)

func main() {
	procSetProcessDPIAware.Call()

	if !acquireSingleInstance() {
		return
	}

	exe, err := os.Executable()
	if err != nil {
		return
	}
	appDir = filepath.Dir(exe)

	if err := ensureConfig(); err != nil {
		bridgeError = "Не удалось создать go2rtc.yaml"
	}

	if !createTrayWindow() {
		return
	}

	if err := startProxy(); err != nil {
		stateMu.Lock()
		bridgeError = "Порт 1984 занят другим приложением"
		stateMu.Unlock()
	}

	startBridge()
	refreshTray()

	var m msgStruct
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func acquireSingleInstance() bool {
	name, _ := syscall.UTF16PtrFromString("Local\\iCSeeBridge_SingleInstance")
	h, _, err := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(name)))
	if h == 0 {
		return false
	}
	mutexHandle = h
	if errors.Is(err, syscall.ERROR_ALREADY_EXISTS) {
		return false
	}
	return true
}

func ensureConfig() error {
	path := filepath.Join(appDir, "go2rtc.yaml")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	return os.WriteFile(path, defaultConfig, 0o644)
}

func extractIcon() (uintptr, error) {
	path := filepath.Join(os.TempDir(), "icseebridge.ico")
	if err := os.WriteFile(path, iconData, 0o600); err != nil {
		return 0, err
	}
	defer os.Remove(path)
	p, _ := syscall.UTF16PtrFromString(path)
	h, _, err := procLoadImageW.Call(0, uintptr(unsafe.Pointer(p)), 1, 32, 32, 0x0010)
	if h == 0 {
		return 0, fmt.Errorf("LoadImage: %w", err)
	}
	return h, nil
}

func createTrayWindow() bool {
	instance, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("iCSeeBridgeTrayWindow")
	wc := wndClassEx{
		Size:      uint32(unsafe.Sizeof(wndClassEx{})),
		WndProc:   winProcCallback,
		Instance:  instance,
		ClassName: className,
	}
	if r, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return false
	}

	title, _ := syscall.UTF16PtrFromString(appName)
	h, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(title)),
		0, 0, 0, 0, 0,
		0, 0, instance, 0,
	)
	if h == 0 {
		return false
	}
	hwnd = h

	icon, err := extractIcon()
	if err != nil {
		return false
	}

	tray = notifyIconData{
		HWnd:             hwnd,
		UID:              1,
		UFlags:           nifMessage | nifIcon | nifTip,
		UCallbackMessage: trayMessage,
		HIcon:            icon,
	}
	tray.CbSize = uint32(unsafe.Sizeof(tray))
	setTrayTip("iCSee Bridge — запуск")
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&tray)))
	return true
}

func setTrayTip(text string) {
	for i := range tray.SzTip {
		tray.SzTip[i] = 0
	}
	u := syscall.StringToUTF16(text)
	copy(tray.SzTip[:len(tray.SzTip)-1], u)
}

func wndProc(h, msg, wParam, lParam uintptr) uintptr {
	switch uint32(msg) {
	case trayMessage:
		event := uint32(lParam) & 0xFFFF
		switch event {
		case wmRButtonUp, wmContextMenu:
			showMenu(h)
		case wmLButtonDblClk:
			openPlayer()
		}
		return 0
	case updateMsg:
		updateTrayStatus()
		return 0
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 {
			quit()
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	default:
		r, _, _ := procDefWindowProcW.Call(h, msg, wParam, lParam)
		return r
	}
}

func stateSnapshot() (running bool, detail string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	return bridge != nil, bridgeError
}

func refreshTray() {
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, updateMsg, 0, 0)
	}
}

func updateTrayStatus() {
	running, detail := stateSnapshot()
	if running {
		setTrayTip(fmt.Sprintf("iCSee Bridge — работает\nВеб-плеер: %s", playerURL))
	} else if detail != "" {
		setTrayTip("iCSee Bridge — остановлен\n" + detail)
	} else {
		setTrayTip("iCSee Bridge — остановлен")
	}
	tray.UFlags = nifTip
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&tray)))
	tray.UFlags = nifMessage | nifIcon | nifTip
}

func appendMenuItem(menu uintptr, flags, id uintptr, label string) {
	p, _ := syscall.UTF16PtrFromString(label)
	procAppendMenuW.Call(menu, flags, id, uintptr(unsafe.Pointer(p)))
}

func showMenu(h uintptr) {
	running, detail := stateSnapshot()
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)

	appendMenuItem(menu, mfString|mfGrayed, 0, fmt.Sprintf("iCSee Bridge %s", appVersion))
	if running {
		appendMenuItem(menu, mfString|mfGrayed, 0, "Статус: работает")
	} else {
		appendMenuItem(menu, mfString|mfGrayed, 0, "Статус: остановлен")
	}
	if detail != "" && !running {
		d := detail
		if len([]rune(d)) > 52 {
			d = string([]rune(d)[:52]) + "…"
		}
		appendMenuItem(menu, mfString|mfGrayed, 0, d)
	}
	appendMenuItem(menu, mfSeparator, 0, "")
	appendMenuItem(menu, mfString, idOpen, "Открыть веб-плеер")
	flags := uintptr(mfString)
	if autostartEnabled() {
		flags |= mfChecked
	}
	appendMenuItem(menu, flags, idAutostart, "Автозагрузка с Windows")
	appendMenuItem(menu, mfString, idRestart, "Перезапустить мост")
	appendMenuItem(menu, mfSeparator, 0, "")
	appendMenuItem(menu, mfString, idExit, "Выход")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(h)
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRight|tpmReturn, uintptr(pt.X), uintptr(pt.Y), 0, h, 0)
	procPostMessageW.Call(h, wmNull, 0, 0)

	switch cmd {
	case idOpen:
		openPlayer()
	case idAutostart:
		if err := toggleAutostart(); err != nil {
			showError("Не удалось изменить автозагрузку", err.Error())
		}
		refreshTray()
	case idRestart:
		go func() {
			stopBridge()
			startBridge()
			refreshTray()
		}()
	case idExit:
		quit()
	}
}

func autostartCommand() string {
	return fmt.Sprintf(`"%s" --autostart`, filepath.Join(appDir, "iCSeeBridge.exe"))
}

func autostartEnabled() bool {
	cmd := hiddenCmd("reg", "query", runKey, "/v", runValue)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), filepath.Join(appDir, "iCSeeBridge.exe"))
}

func toggleAutostart() error {
	if autostartEnabled() {
		cmd := hiddenCmd("reg", "delete", runKey, "/v", runValue, "/f")
		return cmd.Run()
	}
	cmd := hiddenCmd("reg", "add", runKey, "/v", runValue, "/t", "REG_SZ", "/d", autostartCommand(), "/f")
	return cmd.Run()
}

func hiddenCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	return cmd
}

func openPlayer() {
	verb, _ := syscall.UTF16PtrFromString("open")
	u, _ := syscall.UTF16PtrFromString(playerURL)
	r, _, _ := procShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(u)), 0, 0, 1)
	if r <= 32 {
		showError("Не удалось открыть веб-плеер", playerURL)
	}
}

func showError(caption, text string) {
	c, _ := syscall.UTF16PtrFromString(caption)
	t, _ := syscall.UTF16PtrFromString(text)
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), 0x00000010)
}

func startProxy() error {
	stateMu.Lock()
	if proxyServer != nil {
		stateMu.Unlock()
		return nil
	}
	stateMu.Unlock()

	target, _ := url.Parse(internalAPI)
	rp := httputil.NewSingleHostReverseProxy(target)
	original := rp.Director
	rp.Director = func(r *http.Request) {
		original(r)
		r.Host = target.Host
	}
	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		writeCORS(w)
		http.Error(w, "Локальный мост ещё запускается", http.StatusBadGateway)
	}
	rp.ModifyResponse = func(res *http.Response) error {
		writeCORSHeaders(res.Header)
		return nil
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			writeCORS(w)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rp.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", publicAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              publicAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	stateMu.Lock()
	proxyServer = srv
	stateMu.Unlock()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			stateMu.Lock()
			if proxyServer == srv {
				proxyServer = nil
				bridgeError = "Локальный HTTP-прокси остановлен"
			}
			stateMu.Unlock()
			refreshTray()
		}
	}()
	return nil
}

func writeCORS(w http.ResponseWriter) {
	writeCORSHeaders(w.Header())
}

func writeCORSHeaders(h http.Header) {
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Range")
	h.Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Type")
	h.Set("Access-Control-Allow-Private-Network", "true")
	h.Set("Access-Control-Max-Age", "86400")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
}

func startBridge() {
	stateMu.Lock()
	if bridge != nil {
		stateMu.Unlock()
		return
	}
	if proxyServer == nil {
		stateMu.Unlock()
		if err := startProxy(); err != nil {
			stateMu.Lock()
			bridgeError = "Порт 1984 занят другим приложением"
			stateMu.Unlock()
			refreshTray()
			return
		}
		stateMu.Lock()
	}

	go2rtc := filepath.Join(appDir, "go2rtc.exe")
	if _, err := os.Stat(go2rtc); err != nil {
		bridgeError = "go2rtc.exe не найден рядом с лаунчером"
		stateMu.Unlock()
		refreshTray()
		return
	}
	if err := ensureConfig(); err != nil {
		bridgeError = "Не удалось создать go2rtc.yaml"
		stateMu.Unlock()
		refreshTray()
		return
	}

	logFile := openLog()
	cmd := exec.Command(go2rtc, "-c", filepath.Join(appDir, "go2rtc.yaml"))
	cmd.Dir = appDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		bridgeError = "Не удалось запустить go2rtc.exe"
		stateMu.Unlock()
		refreshTray()
		return
	}

	bp := &bridgeProcess{cmd: cmd, done: make(chan struct{}), log: logFile}
	bridge = bp
	bridgeError = ""
	stateMu.Unlock()
	refreshTray()

	go func() {
		err := cmd.Wait()
		close(bp.done)
		if bp.log != nil {
			bp.log.Close()
		}
		stateMu.Lock()
		if bridge == bp {
			bridge = nil
			if !shuttingDown {
				if err != nil {
					bridgeError = "go2rtc неожиданно завершился"
				} else {
					bridgeError = "go2rtc остановлен"
				}
			}
		}
		stateMu.Unlock()
		refreshTray()
	}()
}

func openLog() *os.File {
	path := filepath.Join(appDir, "go2rtc.log")
	if st, err := os.Stat(path); err == nil && st.Size() > 2*1024*1024 {
		old := path + ".old"
		_ = os.Remove(old)
		_ = os.Rename(path, old)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil
	}
	return f
}

func stopBridge() {
	stateMu.Lock()
	bp := bridge
	bridge = nil
	stateMu.Unlock()
	if bp == nil {
		return
	}

	client := &http.Client{Timeout: 1200 * time.Millisecond}
	if req, err := http.NewRequest(http.MethodPost, internalAPI+"/api/exit?code=0", nil); err == nil {
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}

	select {
	case <-bp.done:
	case <-time.After(2 * time.Second):
		_ = bp.cmd.Process.Kill()
		select {
		case <-bp.done:
		case <-time.After(2 * time.Second):
		}
	}
}

func quit() {
	stateMu.Lock()
	if shuttingDown {
		stateMu.Unlock()
		return
	}
	shuttingDown = true
	srv := proxyServer
	proxyServer = nil
	stateMu.Unlock()

	stopBridge()
	if srv != nil {
		_ = srv.Close()
	}
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&tray)))
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmDestroy, 0, 0)
	}
}
