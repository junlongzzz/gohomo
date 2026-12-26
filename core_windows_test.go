//go:build windows

package main

import "testing"

// TestWindowsRunningVersionPrefersStartVersion 验证 Windows 下优先使用启动时记录的版本：
// 核心文件被替换后，process.Exe() 指向的路径已经是磁盘新文件，不能再据此当作运行版本。
func TestWindowsRunningVersionPrefersStartVersion(t *testing.T) {
	oldPid := coreActivePid.Load()
	t.Cleanup(func() {
		coreActivePid.Store(oldPid)
		clearCoreStartVersion()
	})

	const pid int32 = 12345
	coreActivePid.Store(pid)
	coreStartVersion.mu.Lock()
	coreStartVersion.PID = pid
	coreStartVersion.Version = "v1.0.0"
	coreStartVersion.Valid = true
	coreStartVersion.mu.Unlock()

	v, ok := getRunningCoreVersion()
	if !ok || v != "v1.0.0" {
		t.Fatalf("getRunningCoreVersion() = %q, %v; want v1.0.0, true", v, ok)
	}
}
