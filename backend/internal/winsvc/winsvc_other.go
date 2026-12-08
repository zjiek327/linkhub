//go:build !windows

package winsvc

// HandleCommand 非 Windows 平台无 service 子命令，恒 false
func HandleCommand() bool { return false }
