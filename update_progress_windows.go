//go:build windows

package main

import (
	"encoding/binary"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Win32 原生下载进度窗口：标准可拖动标题栏（显示软件图标与标题），窗口内为
// 下载标题、百分比/大小、系统进度条和「取消」按钮。右上角关闭叉号在 Windows 11
// 上无法可靠隐藏，因此同样按取消处理（与 Linux zenity 的取消操作保持一致）。
const (
	progressWindowClass = "GohomoUpdateProgressWindow"

	wmDestroy = 0x0002
	wmClose   = 0x0010
	wmSetFont = 0x0030
	wmCommand = 0x0111

	wmAppClose = 0x8001 // WM_APP + 1，程序化关闭窗口用（不触发取消）

	wmCtlColorStatic = 0x0138
	colorWindow      = 5 // COLOR_WINDOW，与窗口背景一致

	pbmSetPos     = 0x0402 // WM_USER + 2
	pbmSetRange32 = 0x0406 // WM_USER + 6

	iccProgressClass = 0x0020

	wsChild          = 0x40000000
	wsVisible        = 0x10000000
	wsCaption        = 0x00C00000
	wsSysMenu        = 0x00080000
	wsTabStop        = 0x00010000
	wsExTopmost      = 0x00000008
	swShowNoActivate = 4
	colorWindowBrush = 6 // COLOR_WINDOW + 1
	idCancelButton   = 1004

	smCxScreen = 0
	smCyScreen = 1
	smCxIcon   = 11
	smCxSmIcon = 49
	idiAppIcon = 32512
	defaultDPI = 96
	fontQual   = 5 // CLEARTYPE_QUALITY
)

var (
	modUser32Progress   = windows.NewLazySystemDLL("user32.dll")
	modComctl32Progress = windows.NewLazySystemDLL("comctl32.dll")
	modGdi32Progress    = windows.NewLazySystemDLL("gdi32.dll")

	procRegisterClassExW         = modUser32Progress.NewProc("RegisterClassExW")
	procCreateWindowExW          = modUser32Progress.NewProc("CreateWindowExW")
	procShowWindow               = modUser32Progress.NewProc("ShowWindow")
	procUpdateWindow             = modUser32Progress.NewProc("UpdateWindow")
	procGetMessageW              = modUser32Progress.NewProc("GetMessageW")
	procTranslateMessage         = modUser32Progress.NewProc("TranslateMessage")
	procDispatchMessageW         = modUser32Progress.NewProc("DispatchMessageW")
	procDefWindowProcW           = modUser32Progress.NewProc("DefWindowProcW")
	procPostQuitMessage          = modUser32Progress.NewProc("PostQuitMessage")
	procDestroyWindow            = modUser32Progress.NewProc("DestroyWindow")
	procPostMessageW             = modUser32Progress.NewProc("PostMessageW")
	procSendMessageW             = modUser32Progress.NewProc("SendMessageW")
	procSetWindowTextW           = modUser32Progress.NewProc("SetWindowTextW")
	procGetSystemMetrics         = modUser32Progress.NewProc("GetSystemMetrics")
	procGetSysColorBrush         = modUser32Progress.NewProc("GetSysColorBrush")
	procLoadCursorW              = modUser32Progress.NewProc("LoadCursorW")
	procLoadIconW                = modUser32Progress.NewProc("LoadIconW")
	procCreateIconFromResourceEx = modUser32Progress.NewProc("CreateIconFromResourceEx")
	procGetDpiForSystem          = modUser32Progress.NewProc("GetDpiForSystem")
	procAdjustWindowRectExForDpi = modUser32Progress.NewProc("AdjustWindowRectExForDpi")
	procInitCommonControlsEx     = modComctl32Progress.NewProc("InitCommonControlsEx")
	procCreateFontW              = modGdi32Progress.NewProc("CreateFontW")
	procDeleteObject             = modGdi32Progress.NewProc("DeleteObject")
	procGetModuleHandleW         = modKernel32.NewProc("GetModuleHandleW")
)

type wndClassExW struct {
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

type initCommonControlsEx struct {
	dwSize uint32
	dwICC  uint32
}

type winRect struct {
	left, top, right, bottom int32
}

type winMsg struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       struct{ x, y int32 }
	lPrivate uint32
}

// activeWinUpdate 指向当前打开的进度窗口（同一时间只允许一个更新在执行）。
var activeWinUpdate atomic.Pointer[winUpdateProgress]

var progressWndProc = syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch uint32(msg) {
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	case wmCtlColorStatic:
		// 静态文本默认用系统按钮脸背景，会形成与窗口白色背景不一致的灰块；
		// 返回与窗口相同的 COLOR_WINDOW 画刷让文字背景融入窗口。
		brush, _, _ := procGetSysColorBrush.Call(colorWindow)
		return brush
	case wmCommand:
		if uint32(wParam)&0xffff == idCancelButton {
			if ui := activeWinUpdate.Load(); ui != nil {
				ui.cancelUpdate()
			}
			return 0
		}
	case wmClose:
		// 右上角关闭叉号、Alt+F4 等都按取消更新处理，不直接销毁窗口；
		// 下载取消失败后由程序化 Close（wmAppClose）销毁窗口。
		if ui := activeWinUpdate.Load(); ui != nil {
			ui.cancelUpdate()
		}
		return 0
	case wmAppClose:
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return ret
})

var (
	progressClassOnce sync.Once
	progressIconBig   uintptr
	progressIconSmall uintptr
)

// iconEntryForSize 从 ICO 文件字节中挑出尺寸最接近 desired 的图标数据。
func iconEntryForSize(data []byte, desired int) ([]byte, bool) {
	if len(data) < 6 || binary.LittleEndian.Uint16(data[0:2]) != 0 ||
		binary.LittleEndian.Uint16(data[2:4]) != 1 {
		return nil, false
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count <= 0 || len(data) < 6+16*count {
		return nil, false
	}
	bestDiff := 1 << 30
	var best []byte
	for i := 0; i < count; i++ {
		off := 6 + 16*i
		w := int(data[off])
		if w == 0 {
			w = 256
		}
		size := int(binary.LittleEndian.Uint32(data[off+8 : off+12]))
		imgOff := int(binary.LittleEndian.Uint32(data[off+12 : off+16]))
		if size <= 0 || imgOff < 0 || imgOff+size > len(data) {
			continue
		}
		diff := w - desired
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			bestDiff = diff
			best = data[imgOff : imgOff+size]
		}
	}
	return best, best != nil
}

// loadAppIcon 把内嵌 ICO 转成 HICON；失败时退回系统默认应用图标。
func loadAppIcon(desired int) uintptr {
	if img, ok := iconEntryForSize(trayIcon, desired); ok {
		ptr := uintptr(unsafe.Pointer(&img[0]))
		h, _, _ := procCreateIconFromResourceEx.Call(
			ptr, uintptr(len(img)), 1, 0x00030000,
			uintptr(desired), uintptr(desired), 0,
		)
		runtime.KeepAlive(img)
		if h != 0 {
			return h
		}
	}
	h, _, _ := procLoadIconW.Call(0, idiAppIcon)
	return h
}

func registerProgressWindowClass() {
	progressClassOnce.Do(func() {
		className, _ := windows.UTF16PtrFromString(progressWindowClass)
		hInstance, _, _ := procGetModuleHandleW.Call(0)
		cursor, _, _ := procLoadCursorW.Call(0, 32512)
		bigW, _, _ := procGetSystemMetrics.Call(smCxIcon)
		smallW, _, _ := procGetSystemMetrics.Call(smCxSmIcon)
		if bigW == 0 {
			bigW = 32
		}
		if smallW == 0 {
			smallW = 16
		}
		progressIconBig = loadAppIcon(int(bigW))
		progressIconSmall = loadAppIcon(int(smallW))
		wc := wndClassExW{
			cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
			style:         0x0003, // CS_HREDRAW | CS_VREDRAW
			lpfnWndProc:   progressWndProc,
			hInstance:     windows.Handle(hInstance),
			hIcon:         windows.Handle(progressIconBig),
			hCursor:       windows.Handle(cursor),
			hbrBackground: windows.Handle(colorWindowBrush),
			lpszClassName: className,
			hIconSm:       windows.Handle(progressIconSmall),
		}
		// 注册失败（如窗口类已存在）时由 CreateWindowExW 的返回值兜底
		_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})
}

func systemDPI() int {
	if err := procGetDpiForSystem.Find(); err == nil {
		if dpi, _, _ := procGetDpiForSystem.Call(); dpi > 0 {
			return int(dpi)
		}
	}
	return defaultDPI
}

func scaleValue(v, dpi int) int {
	return (v*dpi + defaultDPI/2) / defaultDPI
}

func outerWindowSize(clientW, clientH int, style, exStyle uint32, dpi int) (int, int) {
	rect := winRect{0, 0, int32(clientW), int32(clientH)}
	if err := procAdjustWindowRectExForDpi.Find(); err == nil {
		_, _, _ = procAdjustWindowRectExForDpi.Call(
			uintptr(unsafe.Pointer(&rect)), uintptr(style), 0, uintptr(exStyle), uintptr(dpi),
		)
		return int(rect.right - rect.left), int(rect.bottom - rect.top)
	}
	return clientW + 16, clientH + 40
}

func createUIFont(pointSize, weight, dpi int) uintptr {
	height := -((pointSize*dpi + 36) / 72)
	face, _ := windows.UTF16PtrFromString("Segoe UI")
	h, _, _ := procCreateFontW.Call(
		uintptr(uint32(int32(height))), 0, 0, 0,
		uintptr(weight), 0, 0, 0,
		1, // DEFAULT_CHARSET
		0, 0,
		fontQual,
		0,
		uintptr(unsafe.Pointer(face)),
	)
	runtime.KeepAlive(face)
	return h
}

type winUpdateProgress struct {
	hwnd        uintptr
	heading     uintptr
	detail      uintptr
	bar         uintptr
	button      uintptr
	headingFont uintptr
	detailFont  uintptr
	done        chan struct{}
	canceled    chan struct{}
	closed      atomic.Bool
	closeOnce   sync.Once
	cancelOnce  sync.Once
}

func createProgressWindow(ui *winUpdateProgress, version string) (ok bool) {
	registerProgressWindowClass()
	icc := initCommonControlsEx{
		dwSize: uint32(unsafe.Sizeof(initCommonControlsEx{})),
		dwICC:  iccProgressClass,
	}
	_, _, _ = procInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))

	dpi := systemDPI()
	const (
		logicalClientW = 440
		logicalClientH = 166
		logicalMargin  = 24
	)
	clientW := scaleValue(logicalClientW, dpi)
	clientH := scaleValue(logicalClientH, dpi)
	style := uint32(wsCaption | wsSysMenu)
	outerW, outerH := outerWindowSize(clientW, clientH, style, wsExTopmost, dpi)

	screenW, _, _ := procGetSystemMetrics.Call(smCxScreen)
	screenH, _, _ := procGetSystemMetrics.Call(smCyScreen)
	x := (int(screenW) - outerW) / 2
	y := (int(screenH) - outerH) / 2

	className, _ := windows.UTF16PtrFromString(progressWindowClass)
	windowTitle, _ := windows.UTF16PtrFromString(I.TranSys("msg.info.update_window_title", nil))
	hInstance, _, _ := procGetModuleHandleW.Call(0)

	hwnd, _, _ := procCreateWindowExW.Call(
		wsExTopmost,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowTitle)),
		uintptr(style|wsVisible),
		uintptr(x), uintptr(y), uintptr(outerW), uintptr(outerH),
		0, 0, hInstance, 0,
	)
	if hwnd == 0 {
		return false
	}

	margin := scaleValue(logicalMargin, dpi)
	contentW := clientW - 2*margin
	headingFont := createUIFont(11, 600, dpi)
	detailFont := createUIFont(9, 400, dpi)

	staticClass, _ := windows.UTF16PtrFromString("STATIC")
	createStatic := func(text string, x, y, w, h int, font uintptr, id uintptr) uintptr {
		textPtr, _ := windows.UTF16PtrFromString(text)
		ctrl, _, _ := procCreateWindowExW.Call(
			0, uintptr(unsafe.Pointer(staticClass)), uintptr(unsafe.Pointer(textPtr)),
			uintptr(wsChild|wsVisible), uintptr(x), uintptr(y), uintptr(w), uintptr(h),
			hwnd, id, hInstance, 0,
		)
		if ctrl != 0 && font != 0 {
			_, _, _ = procSendMessageW.Call(ctrl, wmSetFont, font, 1)
		}
		return ctrl
	}

	heading := createStatic(I.TranSys("msg.info.update_progress_heading", map[string]any{"Version": version}),
		margin, scaleValue(20, dpi), contentW, scaleValue(28, dpi), headingFont, 1002)
	detail := createStatic(I.TranSys("msg.info.update_preparing", nil),
		margin, scaleValue(52, dpi), contentW, scaleValue(22, dpi), detailFont, 1003)

	progressClass, _ := windows.UTF16PtrFromString("msctls_progress32")
	bar, _, _ := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(progressClass)), 0,
		uintptr(wsChild|wsVisible), uintptr(margin), uintptr(scaleValue(84, dpi)), uintptr(contentW), uintptr(scaleValue(20, dpi)),
		hwnd, 1005, hInstance, 0,
	)
	if bar != 0 {
		_, _, _ = procSendMessageW.Call(bar, pbmSetRange32, 0, 100)
		_, _, _ = procSendMessageW.Call(bar, pbmSetPos, 0, 0)
	}

	buttonClass, _ := windows.UTF16PtrFromString("BUTTON")
	buttonText, _ := windows.UTF16PtrFromString(I.TranSys("msg.info.update_cancel", nil))
	btnW := scaleValue(88, dpi)
	btnH := scaleValue(32, dpi)
	btnX := clientW - margin - btnW
	btnY := clientH - scaleValue(20, dpi) - btnH
	button, _, _ := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(buttonClass)), uintptr(unsafe.Pointer(buttonText)),
		uintptr(wsChild|wsVisible|wsTabStop), uintptr(btnX), uintptr(btnY), uintptr(btnW), uintptr(btnH),
		hwnd, idCancelButton, hInstance, 0,
	)
	if button != 0 && detailFont != 0 {
		_, _, _ = procSendMessageW.Call(button, wmSetFont, detailFont, 1)
	}

	ui.hwnd = hwnd
	ui.heading = heading
	ui.detail = detail
	ui.bar = bar
	ui.button = button
	ui.headingFont = headingFont
	ui.detailFont = detailFont

	_, _, _ = procShowWindow.Call(hwnd, swShowNoActivate)
	_, _, _ = procUpdateWindow.Call(hwnd)
	return true
}

func startUpdateProgressDialog(version string) updateProgressDialog {
	ui := &winUpdateProgress{done: make(chan struct{}), canceled: make(chan struct{})}
	activeWinUpdate.Store(ui)
	ready := make(chan bool, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		if !createProgressWindow(ui, version) {
			activeWinUpdate.CompareAndSwap(ui, nil)
			ready <- false
			close(ui.done)
			return
		}
		ready <- true

		var msg winMsg
		for {
			ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(ret) <= 0 {
				break
			}
			_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
		activeWinUpdate.CompareAndSwap(ui, nil)
		ui.closed.Store(true)
		for _, font := range []uintptr{ui.headingFont, ui.detailFont} {
			if font != 0 {
				_, _, _ = procDeleteObject.Call(font)
			}
		}
		close(ui.done)
	}()

	if ok := <-ready; !ok {
		return noopUpdateProgressDialog{}
	}
	return ui
}

func (u *winUpdateProgress) cancelUpdate() {
	u.cancelOnce.Do(func() { close(u.canceled) })
}

func (u *winUpdateProgress) Canceled() <-chan struct{} {
	return u.canceled
}

func (u *winUpdateProgress) Update(downloaded, total int64) {
	if u.closed.Load() || u.hwnd == 0 || u.detail == 0 || u.bar == 0 {
		return
	}
	percent, text := updateProgressDetail(downloaded, total)
	textPtr, _ := windows.UTF16PtrFromString(text)
	_, _, _ = procSetWindowTextW.Call(u.detail, uintptr(unsafe.Pointer(textPtr)))
	_, _, _ = procSendMessageW.Call(u.bar, pbmSetPos, uintptr(percent), 0)
}

func (u *winUpdateProgress) Close() {
	u.closeOnce.Do(func() {
		if u.hwnd != 0 {
			_, _, _ = procPostMessageW.Call(u.hwnd, wmAppClose, 0, 0)
		}
	})
	select {
	case <-u.done:
	case <-time.After(2 * time.Second):
	}
}
