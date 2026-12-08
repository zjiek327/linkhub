//go:build windows

// Package windesk 输入桌面跟随：把调用线程附着到当前活动输入桌面。
//
// 锁屏（Win+L）/登录前，输入桌面在 Default ↔ Winlogon 间切换。
// SYSTEM 进程下 GDI BitBlt 与 SetCursorPos/SendInput 只有在附着对应桌面后
// 才对锁屏页生效——不附着则采到黑帧、注入被安全桌面静默拒绝（返回 FALSE
// 且不设错误码）。这是远程解锁密码页（P0 服务模式）的采集/输入侧前提。
//
// 线程亲和性：SetThreadDesktop 是 per-OS-thread 的，而 Go goroutine 会在
// OS 线程间迁移——调用方必须 runtime.LockOSThread（采集循环与输入循环已锁）。
package windesk

import (
	"log"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32                     = windows.NewLazySystemDLL("user32.dll")
	pOpenInputDesktop          = user32.NewProc("OpenInputDesktop")
	pSetThreadDesktop          = user32.NewProc("SetThreadDesktop")
	pCloseDesktop              = user32.NewProc("CloseDesktop")
	pGetUserObjectInformationW = user32.NewProc("GetUserObjectInformationW")
)

const (
	desktopSwitchDesktop = 0x0100
	uoiName              = 2
)

var (
	deskMu   sync.Mutex
	lastDesk string // 已附着的桌面名（OpenInputDesktop 句柄值不稳定，按名字判变化）
)

// EnsureInputDesktop 把调用线程附着到当前输入桌面；已在目标桌面则零开销返回。
// 失败静默（非 SYSTEM/无权限时维持原行为，错误由采集/注入路径既有日志承载）
func EnsureInputDesktop() {
	h, _, _ := pOpenInputDesktop.Call(0, 0, desktopSwitchDesktop)
	if h == 0 {
		return
	}
	defer pCloseDesktop.Call(h)
	name := desktopName(h)
	if name == "" {
		return
	}
	deskMu.Lock()
	changed := name != lastDesk
	deskMu.Unlock()
	if !changed {
		return
	}
	if r, _, _ := pSetThreadDesktop.Call(h); r != 0 {
		deskMu.Lock()
		lastDesk = name
		deskMu.Unlock()
		log.Printf("[desktop] 线程附着输入桌面 → %s", name)
	}
}

// desktopName 读桌面对象名（"Default"/"Winlogon"/"Screensaver"）
func desktopName(h uintptr) string {
	var n uint32
	pGetUserObjectInformationW.Call(h, uoiName, 0, 0, uintptr(unsafe.Pointer(&n)))
	if n == 0 || n > 256 {
		return ""
	}
	buf := make([]uint16, n/2+1)
	r, _, _ := pGetUserObjectInformationW.Call(h, uoiName,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(n*2), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return ""
	}
	return windows.UTF16ToString(buf)
}
