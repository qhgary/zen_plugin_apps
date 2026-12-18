//go:build darwin

package main

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

// maximizeAndRaiseBrowserWindow 找到标题匹配的浏览器窗口并最大化（macOS 绿色
// 按钮的 zoomed）、前置。对应 DLL 里 ShowWindow(SW_MAXIMIZE)+SetForegroundWindow
// 的语义；osascript 没有 SW_MAXIMIZE，故用标准 zoomed 属性模拟。
func maximizeAndRaiseBrowserWindow(title, exclude string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	notContains := ""
	if exclude != "" {
		notContains = fmt.Sprintf(" and name of w does not contain %q", exclude)
	}
	script := fmt.Sprintf("tell application \"System Events\"\n"+
		"repeat with p in (every process whose background only is false)\n"+
		"repeat with w in windows of p\n"+
		"try\n"+
		"if name of w contains %q%s then\n"+
		"set frontmost of p to true\n"+
		"perform action \"AXRaise\" of w\n"+
		"try\n"+
		"set zoomed of w to true\n"+
		"end try\n"+
		"return\n"+
		"end if\n"+
		"end try\n"+
		"end repeat\n"+
		"end repeat\n"+
		"end tell", title, notContains)
	if err := exec.CommandContext(ctx, "osascript", "-e", script).Run(); err != nil {
		logger("最大化/前置协议浏览器窗口失败: %v", err)
	}
}
