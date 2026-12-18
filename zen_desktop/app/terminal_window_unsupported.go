//go:build !darwin

package main

// 非 macOS 无终端窗口控制能力，保持空实现，主流程不受影响。
func hideHostTerminalWindow() {}

func closeHostTerminalWindow() {}
