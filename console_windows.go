//go:build windows

package main

import "syscall"

// init 把控制台输出代码页设为 UTF-8(65001)，避免中文输出乱码。
func init() {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	setOutputCP := kernel32.NewProc("SetConsoleOutputCP")
	setOutputCP.Call(uintptr(65001))
}
