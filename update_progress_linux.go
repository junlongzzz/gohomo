//go:build linux

package main

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// zenityUpdateProgress 用 zenity --progress 显示原生 GTK 下载进度窗口；
// 用户点击 Cancel 或关闭窗口会关闭 canceled，下载据此中止。
// 系统没有 zenity 时退回托盘菜单文字进度（返回 noop）。
type zenityUpdateProgress struct {
	stdin      io.WriteCloser
	mu         sync.Mutex
	last       int
	canceled   chan struct{}
	closedByUs atomic.Bool
	completed  atomic.Bool
	cancelOnce sync.Once
}

func startUpdateProgressDialog(version string) updateProgressDialog {
	path, err := exec.LookPath("zenity")
	if err != nil {
		return noopUpdateProgressDialog{}
	}
	args := []string{
		"--progress",
		"--title=" + I.TranSys("msg.info.update_window_title", nil),
		"--text=" + I.TranSys("msg.info.update_progress_heading", map[string]any{"Version": version}),
		"--percentage=0",
		"--auto-close",
		"--width=420",
		"--height=130",
	}
	// 发布包会把 icon.png 放在程序旁边；有就用作窗口图标
	if iconPath := filepath.Join(workDir, "icon.png"); isFileExist(iconPath) {
		args = append(args, "--window-icon="+iconPath)
	}
	cmd := exec.Command(path, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return noopUpdateProgressDialog{}
	}
	if err = cmd.Start(); err != nil {
		return noopUpdateProgressDialog{}
	}
	ui := &zenityUpdateProgress{stdin: stdin, last: -1, canceled: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		// --auto-close 到达 100% 会正常退出；程序化 Close 也不算取消。
		// 其余情况（用户点 Cancel 或关窗）视为用户取消更新。
		if !ui.closedByUs.Load() && !ui.completed.Load() {
			ui.cancelOnce.Do(func() { close(ui.canceled) })
		}
	}()
	return ui
}

func (u *zenityUpdateProgress) Canceled() <-chan struct{} {
	return u.canceled
}

func (u *zenityUpdateProgress) Update(downloaded, total int64) {
	percent := updateProgressPercent(downloaded, total)
	if percent >= 100 {
		u.completed.Store(true)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stdin == nil || percent == u.last {
		return
	}
	u.last = percent
	if _, err := fmt.Fprintf(u.stdin, "%d\n", percent); err != nil {
		// 用户关闭弹窗后 zenity 已退出：停止写入，下载取消逻辑由 Wait goroutine 触发
		_ = u.stdin.Close()
		u.stdin = nil
	}
}

func (u *zenityUpdateProgress) Close() {
	u.closedByUs.Store(true)
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stdin != nil {
		_ = u.stdin.Close()
		u.stdin = nil
	}
}
