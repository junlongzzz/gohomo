//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestMain 让测试二进制同时充当"假核心"：
//   - 带 -v 参数时输出 Mihomo 版本，供 probeCoreVersion 解析；
//   - 设置 GOHOMO_TEST_SLEEP_CORE=1 时挂起，模拟正在运行的核心进程。
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "-v" {
		fmt.Println("Mihomo Meta test")
		os.Exit(0)
	}
	if os.Getenv("GOHOMO_TEST_SLEEP_CORE") == "1" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// buildVFSCaps 构造内核 vfs_cap_data 的字节序列，便于覆盖各 revision。
func buildVFSCaps(revision uint32, effective bool, permittedLow, permittedHigh uint32) []byte {
	magic := revision
	if effective {
		magic |= 0x1
	}
	buf := make([]byte, 4+16)
	binary.NativeEndian.PutUint32(buf[0:4], magic)
	binary.NativeEndian.PutUint32(buf[4:8], permittedLow)
	binary.NativeEndian.PutUint32(buf[12:16], permittedHigh)
	if revision == 0x03000000 {
		buf = append(buf, make([]byte, 4)...) // rootid
	}
	return buf
}

func TestParseCapNetAdmin(t *testing.T) {
	const netAdminBit = uint32(1) << capNetAdmin
	tests := []struct {
		name string
		buf  []byte
		want bool
	}{
		{"rev2 effective with CAP_NET_ADMIN", buildVFSCaps(0x02000000, true, netAdminBit, 0), true},
		{"rev2 effective without CAP_NET_ADMIN", buildVFSCaps(0x02000000, true, 1<<10, 0), false},
		{"rev2 without effective flag", buildVFSCaps(0x02000000, false, netAdminBit, 0), false},
		{"rev1 effective with CAP_NET_ADMIN", buildVFSCaps(0x01000000, true, netAdminBit, 0), true},
		{"rev3 effective with CAP_NET_ADMIN", buildVFSCaps(0x03000000, true, netAdminBit, 0), true},
		{"rev3 effective with high-word cap only", buildVFSCaps(0x03000000, true, 0, netAdminBit), false},
		{"truncated buffer", []byte{0x01, 0x00, 0x00, 0x02, 0x00}, false},
		{"unknown revision", buildVFSCaps(0x04000000, true, netAdminBit, 0), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseCapNetAdmin(tt.buf); got != tt.want {
				t.Fatalf("parseCapNetAdmin() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCoreHasNetAdmin 用真实内核写入的 security.capability 验证读取逻辑。
// 需要外部准备一个带 CAP_NET_ADMIN 的文件并设置 GOHOMO_TEST_CORE，未设置时跳过。
func TestCoreHasNetAdmin(t *testing.T) {
	path := os.Getenv("GOHOMO_TEST_CORE")
	if path == "" {
		t.Skip("GOHOMO_TEST_CORE not set")
	}
	old := corePath
	corePath = path
	defer func() { corePath = old }()

	if !coreHasNetAdmin() {
		t.Fatalf("coreHasNetAdmin(%q) = false, want true", path)
	}
}

// TestWatchCoreBinaryRefreshesVersion 验证核心文件被外部替换后，
// watcher 会主动失效版本缓存并重新探测。
// 新文件特意保持与旧文件相同的 mtime/size：只靠 getCoreFileVersion 的 mtime+size
// 比较不会触发重新探测，必须依赖 watcher 的 invalidate。
func TestWatchCoreBinaryRefreshesVersion(t *testing.T) {
	dir := t.TempDir()
	coreFile := filepath.Join(dir, "mihomo")
	const scriptV1 = "#!/bin/sh\necho \"Mihomo Meta v1\"\n"
	const scriptV2 = "#!/bin/sh\necho \"Mihomo Meta v2\"\n"
	if len(scriptV1) != len(scriptV2) {
		t.Fatal("test scripts must have the same length")
	}
	if err := os.WriteFile(coreFile, []byte(scriptV1), 0755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(coreFile)
	if err != nil {
		t.Fatal(err)
	}
	originalMTime := info.ModTime()

	oldPath := corePath
	corePath = coreFile
	defer func() { corePath = oldPath }()

	coreVersion.mu.Lock()
	coreVersion.Path = ""
	coreVersion.Version = ""
	coreVersion.Valid = false
	coreVersion.MTime = time.Time{}
	coreVersion.Size = 0
	coreVersion.mu.Unlock()

	if v, ok := getCoreFileVersion(); !ok || v != "v1" {
		t.Fatalf("initial version = %q, ok = %v, want v1", v, ok)
	}

	watchCoreBinary()

	tmp := coreFile + ".tmp"
	if err = os.WriteFile(tmp, []byte(scriptV2), 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(tmp, originalMTime, originalMTime); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(tmp, coreFile); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if v, ok := getCoreFileVersion(); ok && v == "v2" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	v, ok := getCoreFileVersion()
	t.Fatalf("version did not refresh, got %q, ok = %v", v, ok)
}

// TestCoreFileVersionUnavailable 验证核心文件缺失、不可执行或不是 Mihomo
// 核心时返回不可用，而不是继续展示上一次的旧版本。
func TestCoreFileVersionUnavailable(t *testing.T) {
	oldPath := corePath
	defer func() { corePath = oldPath }()

	dir := t.TempDir()

	corePath = filepath.Join(dir, "missing")
	coreVersion.invalidate()
	if v, ok := getCoreFileVersion(); ok {
		t.Fatalf("missing file reported version %q", v)
	}

	notExecutable := filepath.Join(dir, "mihomo-noexec")
	if err := os.WriteFile(notExecutable, []byte("not a core"), 0644); err != nil {
		t.Fatal(err)
	}
	corePath = notExecutable
	coreVersion.invalidate()
	if v, ok := getCoreFileVersion(); ok {
		t.Fatalf("non-executable file reported version %q", v)
	}

	invalid := filepath.Join(dir, "mihomo-invalid")
	if err := os.WriteFile(invalid, []byte("not a core"), 0755); err != nil {
		t.Fatal(err)
	}
	corePath = invalid
	coreVersion.invalidate()
	if v, ok := getCoreFileVersion(); ok {
		t.Fatalf("invalid executable reported version %q", v)
	}
}

// TestRunningCoreVersionUsesProcessImage 验证运行中的核心删除/替换磁盘文件后，
// 仍能通过 /proc/<pid>/exe 读取"真正在跑"的版本，而不是磁盘文件的版本。
func TestRunningCoreVersionUsesProcessImage(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	coreFile := filepath.Join(dir, "mihomo")
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(coreFile, data, 0755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(coreFile)
	cmd.Env = append(os.Environ(), "GOHOMO_TEST_SLEEP_CORE=1")
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	oldPath := corePath
	oldPid := coreActivePid.Load()
	corePath = coreFile
	coreActivePid.Store(int32(cmd.Process.Pid))
	defer func() {
		corePath = oldPath
		coreActivePid.Store(oldPid)
	}()
	coreVersion.invalidate()
	coreRunVersion.invalidate()

	if v, ok := getCoreFileVersion(); !ok || v != "test" {
		t.Fatalf("file version = %q, ok = %v, want test", v, ok)
	}
	if v, ok := getRunningCoreVersion(); !ok || v != "test" {
		t.Fatalf("running version = %q, ok = %v, want test", v, ok)
	}

	// 删除磁盘文件：运行中的进程仍在使用原 inode，版本应继续可读
	if err = os.Remove(coreFile); err != nil {
		t.Fatal(err)
	}
	if v, ok := getRunningCoreVersion(); !ok || v != "test" {
		t.Fatalf("running version after delete = %q, ok = %v, want test", v, ok)
	}
	if v, ok := getCoreFileVersion(); ok {
		t.Fatalf("deleted file reported version %q", v)
	}
}

// TestCoreStartVersionFallback 验证启动版本记录的读写与清理。
func TestCoreStartVersionFallback(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	coreFile := filepath.Join(dir, "mihomo")
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(coreFile, data, 0755); err != nil {
		t.Fatal(err)
	}

	oldPath := corePath
	defer func() {
		corePath = oldPath
		clearCoreStartVersion()
	}()
	corePath = coreFile
	coreVersion.invalidate()

	recordCoreStartVersion(12345)
	if v, ok := getCoreStartVersion(12345); !ok || v != "test" {
		t.Fatalf("recorded version = %q, ok = %v, want test", v, ok)
	}
	if _, ok := getCoreStartVersion(54321); ok {
		t.Fatal("record matched a different pid")
	}
	clearCoreStartVersion()
	if _, ok := getCoreStartVersion(12345); ok {
		t.Fatal("record was not cleared")
	}
}

// TestRunningCoreVersionNonDumpable 验证带文件 capability 的核心（non-dumpable，
// /proc/<pid>/exe 不可读）能退回启动时记录的版本。
// 需要外部准备一个带 CAP_NET_ADMIN 的测试二进制副本并设置 GOHOMO_TEST_CAPPED_CORE；
// 未设置或进程仍可读 /proc 时跳过。
func TestRunningCoreVersionNonDumpable(t *testing.T) {
	capped := os.Getenv("GOHOMO_TEST_CAPPED_CORE")
	if capped == "" {
		t.Skip("GOHOMO_TEST_CAPPED_CORE not set")
	}

	cmd := exec.Command(capped)
	cmd.Env = append(os.Environ(), "GOHOMO_TEST_SLEEP_CORE=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()

	pid := int32(cmd.Process.Pid)
	if _, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		t.Skip("process is still dumpable; file capability did not take effect")
	}

	oldPath := corePath
	oldPid := coreActivePid.Load()
	defer func() {
		corePath = oldPath
		coreActivePid.Store(oldPid)
		clearCoreStartVersion()
	}()

	corePath = capped
	coreActivePid.Store(pid)
	coreVersion.invalidate()

	recordCoreStartVersion(pid)
	v, ok := getRunningCoreVersion()
	if !ok || v != "test" {
		t.Fatalf("running version = %q, ok = %v, want test", v, ok)
	}
}
