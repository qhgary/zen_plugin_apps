//go:build windows

package main

import (
	"strings"
	"syscall"
	"unsafe"
)

// 本文件仿制通达信 DLL（lib_tdx.rs）的协议浏览器窗口处理：
// EnumWindows 按标题找窗口 -> 先摘除再置顶 -> ShowWindow(SW_MAXIMIZE) -> SetForegroundWindow。

var user32DLL = syscall.NewLazyDLL("user32.dll")

var (
	procEnumWindows         = user32DLL.NewProc("EnumWindows")
	procGetWindowTextW      = user32DLL.NewProc("GetWindowTextW")
	procGetForegroundWindow = user32DLL.NewProc("GetForegroundWindow")
	procSetWindowPos        = user32DLL.NewProc("SetWindowPos")
	procShowWindow          = user32DLL.NewProc("ShowWindow")
	procSetForegroundWindow = user32DLL.NewProc("SetForegroundWindow")
)

const (
	swMaximize    = 3
	swpNoSize     = 0x0001
	swpNoMove     = 0x0002
	swpShowWindow = 0x0040
)

var (
	hwndTopmost    = ^uintptr(0) // -1
	hwndNotTopmost = ^uintptr(1) // -2
)

func findBrowserWindowByTitle(title, exclude string) syscall.Handle {
	var found syscall.Handle
	callback := syscall.NewCallback(func(hwnd syscall.Handle, _ uintptr) uintptr {
		var buf [512]uint16
		n, _, _ := procGetWindowTextW.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n == 0 {
			return 1
		}
		text := syscall.UTF16ToString(buf[:int(n)])
		if strings.Contains(text, title) && (exclude == "" || !strings.Contains(text, exclude)) {
			found = hwnd
			return 0
		}
		return 1
	})
	_, _, _ = procEnumWindows.Call(callback, 0)
	return found
}

// maximizeAndRaiseBrowserWindow 找到标题匹配的浏览器窗口并最大化、置顶、抢前台。
// 与 DLL 一致：若该窗口已是前台则不重复操作；未决策期间由调用方周期重试。
func maximizeAndRaiseBrowserWindow(title, exclude string) {
	target := findBrowserWindowByTitle(title, exclude)
	if target == 0 {
		return
	}
	fg, _, _ := procGetForegroundWindow.Call()
	if fg == uintptr(target) {
		return
	}
	// 先摘除置顶再重新置顶，强制回到 topmost 波段最上方，
	// 随后最大化并尝试抢占前台焦点（前台锁拒绝时无害）。
	_, _, _ = procSetWindowPos.Call(uintptr(target), hwndNotTopmost, 0, 0, 0, 0, swpNoSize|swpNoMove|swpShowWindow)
	_, _, _ = procSetWindowPos.Call(uintptr(target), hwndTopmost, 0, 0, 0, 0, swpNoSize|swpNoMove|swpShowWindow)
	_, _, _ = procShowWindow.Call(uintptr(target), swMaximize)
	_, _, _ = procSetForegroundWindow.Call(uintptr(target))
}
