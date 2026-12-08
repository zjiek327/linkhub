// Package input 平台输入注入（纯 syscall/协议，无 cgo）
package input

// Injector 平台输入注入器
type Injector interface {
	// MouseMove 绝对坐标移动（屏幕像素）
	MouseMove(x, y int) error
	// MouseButton 按下/释放（button: 1左 2中 3右 4滚上 5滚下）
	MouseButton(button int, down bool) error
	// Wheel 滚轮（dy>0 向下）
	Wheel(dy int) error
	// Key 按键（keysym，见 keysyms.go）
	Key(keysym uint32, down bool) error
	// TextCommit 本机输入法提交的文本整段注入（P3：IME composition 结果，
	// 绕过 keysym 逐键映射无法输入中文/CJK 的局限）
	TextCommit(text string) error
	// ReleaseAll 释放全部修饰键（会话开始/结束时调用，防修饰键卡按下态）
	ReleaseAll() error
	// Close 释放
	Close()
}

// Open 打开平台注入器（失败返回 ok=false → 该会话只读）
func Open() (Injector, bool) { return open() }
