//go:build darwin

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 终端窗口托管：从 Terminal.app / iTerm2 直接启动时，浏览器打开后把终端窗口
// 隐藏，程序退出时再把它关掉，避免"程序已退出、终端窗口还留着"的残留。
//
// 判定方式：沿父进程链向上找终端模拟器（最多 6 层），命中即认为本程序由终端
// 托管；tty 用 ps 探测（双击/包装脚本启动时 stdin 未必是终端）。仅当浏览器确实
// 打开成功时才隐藏，`--open=false` 的调试场景不受影响。
// 环境变量：ZEN_TERMINAL_KEEP=1 整体关闭该行为（保留终端看日志用）。
// 诊断日志只在 Debug 构建（_internalFlag=="1"）输出到 stderr 与
// <exe目录>/.zen_terminal_host.log，Release 完全静默。
var terminalHost struct {
	snapOnce   sync.Once
	pid        int
	tty        string
	enabled    bool
	hiddenUint uint32 // atomic: 隐藏经系统确认后为 1
	keepStop   int32  // atomic: 退出时停止看门狗重藏
}

var terminalCloseOnce sync.Once

func terminalDebugf(format string, v ...interface{}) {
	if _internalFlag != "1" {
		return
	}
	line := fmt.Sprintf("[zen-terminal] "+format+"\n", v...)
	fmt.Fprint(os.Stderr, line)
	if exePath, err := os.Executable(); err == nil {
		logPath := filepath.Join(filepath.Dir(exePath), ".zen_terminal_host.log")
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
			f.WriteString(line)
			f.Close()
		}
	}
}

func snapshotTerminalHost() {
	terminalHost.snapOnce.Do(func() {
		if os.Getenv("ZEN_TERMINAL_KEEP") == "1" {
			terminalDebugf("disabled by ZEN_TERMINAL_KEEP")
			return
		}
		pid := os.Getppid()
		for i := 0; i < 6 && pid > 1; i++ {
			out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
			if err != nil {
				break
			}
			base := filepath.Base(strings.TrimSpace(string(out)))
			terminalDebugf("ancestor[%d] pid=%d comm=%s", i, pid, base)
			if base == "Terminal" || strings.Contains(base, "iTerm") {
				terminalHost.pid = pid
				break
			}
			out, err = exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
			if err != nil {
				break
			}
			next, err := strconv.Atoi(strings.TrimSpace(string(out)))
			if err != nil || next <= 1 {
				break
			}
			pid = next
		}
		if terminalHost.pid == 0 {
			terminalDebugf("no terminal emulator in ancestry")
			return
		}
		tty := ""
		if out, err := exec.Command("ps", "-o", "tty=", "-p", strconv.Itoa(os.Getpid())).Output(); err == nil {
			tty = strings.TrimSpace(string(out))
		}
		terminalDebugf("tty probe: ps=%q", tty)
		if tty == "" || tty == "??" || tty == "-" || tty == "??-" {
			if out, err := exec.Command("tty").Output(); err == nil {
				tty = strings.TrimSpace(string(out))
			}
		}
		if tty == "" {
			tty = os.Stdin.Name()
		}
		if strings.HasPrefix(tty, "ttys") {
			tty = "/dev/" + tty
		}
		terminalDebugf("tty resolved: %q", tty)
		if !strings.HasPrefix(tty, "/dev/ttys") {
			return
		}
		terminalHost.tty = tty
		terminalHost.enabled = true
	})
}

// runOSAScript 带超时执行 AppleScript，返回标准输出。
func runOSAScript(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).Output()
	return string(out), err
}

// terminalVisibleQuery 构造查询终端可见性的脚本。
func terminalVisibleQuery() string {
	return fmt.Sprintf(
		"tell application \"System Events\" to get visible of (first process whose unix id is %d)",
		terminalHost.pid,
	)
}

// tryHideTerminal 依次尝试多种隐藏写法并回读确认。
// 返回 executed=osascript 命令本身执行成功（退出码 0），confirmed=系统回读确实已不可见。
// 两者分开是因为个别环境下命令成功但窗口没真藏：此时仍应启动看门狗兜底，
// 且退出时仍要关窗（否则会退回“退出后终端残留”）。
func tryHideTerminal() (executed bool, confirmed bool) {
	methods := []string{
		fmt.Sprintf("tell application \"System Events\" to set visible of (first process whose unix id is %d) to false", terminalHost.pid),
		"tell application \"Terminal\" to set visible to false",
	}
	for i, m := range methods {
		if _, err := runOSAScript(m); err != nil {
			terminalDebugf("hide method[%d] failed: %v", i, err)
			continue
		}
		executed = true
		out, err := runOSAScript(terminalVisibleQuery())
		if err != nil {
			terminalDebugf("hide verify failed: %v", err)
			continue
		}
		vis := strings.TrimSpace(out)
		terminalDebugf("hide method[%d] verify: visible=%s", i, vis)
		if vis == "false" {
			return true, true
		}
	}
	return executed, false
}

// isTerminalVisible 静默查询终端当前可见性（供看门狗判断是否需要补藏）。
func isTerminalVisible() (bool, bool) {
	out, err := runOSAScript(terminalVisibleQuery())
	if err != nil {
		return false, false
	}
	v := strings.TrimSpace(out)
	if v == "false" {
		return false, true
	}
	return true, true
}

// keepTerminalHidden 看门狗：每 2 秒复查终端是否又被系统/用户恢复显示，
// 若被恢复则立刻补藏。某些环境下 AppleScript 报成功但窗口并未真正隐藏，
// 有它在程序运行期间会持续兜底，直到退出前才停。
func keepTerminalHidden() {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if atomic.LoadInt32(&terminalHost.keepStop) != 0 {
				return
			}
			vis, ok := isTerminalVisible()
			if !ok || !vis {
				continue
			}
			terminalDebugf("watchdog: terminal became visible again, re-hiding")
			executed, confirmed := tryHideTerminal()
			if executed || confirmed {
				atomic.StoreUint32(&terminalHost.hiddenUint, 1)
			}
		}
	}()
}

// hideHostTerminalWindow 把启动本程序的终端模拟器窗口隐藏（只藏窗口，不退出）。
// 必须先确认浏览器已打开，否则调试时终端被藏起来会看不到日志。
// 第一次同步尝试；失败或系统未立即生效时在后台重试 ~10 秒。
func hideHostTerminalWindow() {
	snapshotTerminalHost()
	if !terminalHost.enabled {
		return
	}
	// 命令执行成功即视为"藏过"，保证退出时仍会关窗；confirmed 才启动看门狗。
	if executed, confirmed := tryHideTerminal(); executed {
		atomic.StoreUint32(&terminalHost.hiddenUint, 1)
		terminalDebugf("hide accepted (confirmed=%v): pid=%d tty=%s", confirmed, terminalHost.pid, terminalHost.tty)
		keepTerminalHidden()
		return
	}
	go func() {
		for i := 0; i < 20; i++ {
			if executed, confirmed := tryHideTerminal(); executed {
				atomic.StoreUint32(&terminalHost.hiddenUint, 1)
				terminalDebugf("hide accepted after %d retries (confirmed=%v): pid=%d tty=%s",
					i+1, confirmed, terminalHost.pid, terminalHost.tty)
				keepTerminalHidden()
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		terminalDebugf("hide gave up after retries")
	}()
}

// closeHostTerminalWindow 退出前关掉承载本程序的终端窗口。
// 直接关窗会因"窗口里还有运行中的进程"弹确认框，所以派生一个脱离本会话的
// 看护进程：等本进程结束后再关窗（那时标签页里只剩 shell，关窗是干净的）。
// 仅在隐藏成功过时执行——没藏过就不关，避免误伤 `--open=false` 的调试终端。
func closeHostTerminalWindow() {
	terminalCloseOnce.Do(func() {
		atomic.StoreInt32(&terminalHost.keepStop, 1)
		if atomic.LoadUint32(&terminalHost.hiddenUint) == 0 {
			terminalDebugf("skip close: terminal was never hidden")
			return
		}
		// 只关「独占整个窗口」的会话：多标签窗口里还挂着别人的工作，
		// 整窗关掉会误伤，宁可留着不关。任何一步取不到就跳过（fail-safe）。
		inner := fmt.Sprintf(
			"tell application \"Terminal\"\n"+
				"try\n"+
				"set hit to (first window whose tty is \"%s\")\n"+
				"if (count of tabs of hit) is 1 then close hit saving no\n"+
				"end try\n"+
				"end tell",
			terminalHost.tty,
		)
		fallback := fmt.Sprintf(
			"tell application \"Terminal\"\n"+
				"try\n"+
				"set hit to (first window whose tty is \"%s\")\n"+
				"if (count of tabs of hit) is 1 then close hit\n"+
				"end try\n"+
				"end tell",
			terminalHost.tty,
		)
		// 最多等 30 秒，避免 PID 复用导致看护进程一直挂着
		line := fmt.Sprintf(
			`n=0; while kill -0 %d 2>/dev/null && [ $n -lt 150 ]; do sleep 0.2; n=$((n+1)); done; osascript -e '%s' 2>/dev/null || osascript -e '%s'`,
			os.Getpid(), inner, fallback,
		)
		cmd := exec.Command("bash", "-c", line)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			terminalDebugf("spawn closer failed: %v", err)
			return
		}
		terminalDebugf("closer spawned: tty=%s", terminalHost.tty)
	})
}
