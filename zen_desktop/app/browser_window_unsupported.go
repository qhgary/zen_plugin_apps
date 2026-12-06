//go:build !windows && !darwin

package main

// 其它平台无窗口控制能力，保持空实现，主流程不受影响。
func maximizeAndRaiseBrowserWindow(title, exclude string) {}
