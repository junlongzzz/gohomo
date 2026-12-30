//go:build linux

package main

import (
	"context"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// bypassSeparator 是 GNOME/KDE 代理例外列表使用的分隔符。
const bypassSeparator = ","

// capNetAdmin 是 Linux capability 编号中的 CAP_NET_ADMIN（创建/配置 TUN、路由表）。
const capNetAdmin = 12

//go:embed static/icon-close.png
var trayIcon []byte // 托盘图标：代理关闭（原始青色，由 Windows 的 ICO 转换而来，保持两端观感一致）
//go:embed static/icon-system.png
var trayIconSystem []byte // 托盘图标：系统代理（原始图标 + 蓝色角标 #3B82F6）
//go:embed static/icon-tun.png
var trayIconTun []byte // 托盘图标：TUN 模式（原始图标 + 琥珀色角标 #F59E0B）

// defaultBypassHosts 是 Linux 下默认的直连地址列表（CIDR 形式）。
var defaultBypassHosts = []string{
	"localhost",
	"127.0.0.0/8",
	"::1",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

var (
	lockFilePath string
	lockFile     *os.File
)

// acquireInstanceLock 通过对 pid 文件加 flock 实现单实例。
// acquired=false 且 err=nil 表示已有实例在运行。
func acquireInstanceLock() (acquired bool, err error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	lockFilePath = filepath.Join(dir, "gohomo.pid")

	f, err := os.OpenFile(lockFilePath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}

	// 记录 pid，方便用户排查；锁本身由 flock 保证
	_ = f.Truncate(0)
	_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	lockFile = f
	return true, nil
}

func releaseInstanceLock() {
	if lockFile == nil {
		return
	}
	// 不删除文件：删除后新实例会锁到另一个 inode，与原实例形成双开窗口
	_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	_ = lockFile.Close()
	lockFile = nil
}

// sendShutdownSignal 向核心发送 SIGTERM，让 mihomo 走正常退出流程。
func sendShutdownSignal(pid int32) error {
	if pid <= 0 {
		return errors.New("pid can not be zero")
	}
	return syscall.Kill(int(pid), syscall.SIGTERM)
}

// prepareNotifications 在 Linux 下无需处理：通知走 D-Bus，不存在 Windows 的 COM 激活器注册。
func prepareNotifications() {}

// shellOpen 用桌面默认程序打开 URL / 文件 / 目录。
func shellOpen(target string) error {
	if path, err := exec.LookPath("xdg-open"); err == nil {
		return startDetached(path, target)
	}
	if path, err := exec.LookPath("gio"); err == nil {
		return startDetached(path, "open", target)
	}
	return errors.New("xdg-open not found: install xdg-utils")
}

// startDetached 启动一个与当前进程脱离的辅助程序。
func startDetached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// messageBox 用 zenity/kdialog 显示消息框；都没有时退化为日志 + stderr。
// 返回值：alert 恒为 true；confirm 为用户是否点击确认。
func messageBox(title, content string, confirm bool) bool {
	if path, err := exec.LookPath("zenity"); err == nil {
		args := []string{"--title", title}
		if confirm {
			args = append(args, "--question", "--text", content)
		} else {
			args = append(args, "--info", "--text", content)
		}
		return exec.Command(path, args...).Run() == nil
	}
	if path, err := exec.LookPath("kdialog"); err == nil {
		args := []string{"--title", title}
		if confirm {
			args = append(args, "--yesno", content)
		} else {
			args = append(args, "--msgbox", content)
		}
		return exec.Command(path, args...).Run() == nil
	}

	log.Printf("[dialog] %s: %s", title, content)
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, content)
	// 没有可用的对话框工具：提示当作已确认，确认框默认取消
	return !confirm
}

// execCommand 创建独立会话的控制台子进程，避免终端关闭时收到 SIGHUP。
func execCommand(name string, arg ...string) *exec.Cmd {
	return execCommandContext(context.Background(), name, arg...)
}

// execCommandContext 与 execCommand 相同，但支持超时/取消。
func execCommandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// isRunAsAdmin 判断当前进程自身是否具备开启 TUN 的权限：
// root，或 Gohomo 自己的二进制被授予了 CAP_NET_ADMIN。
func isRunAsAdmin() bool {
	if os.Geteuid() == 0 {
		return true
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "CapEff:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return false
		}
		caps, err := strconv.ParseUint(fields[1], 16, 64)
		if err != nil {
			return false
		}
		return caps&(1<<capNetAdmin) != 0
	}
	return false
}

// canRunTun 判断当前环境能否开启 TUN：
// 进程本身是 root/具备 CAP_NET_ADMIN，或者核心二进制已被授予该 capability。
// 后者是推荐的免 root 方式，核心由本程序 exec 启动，文件 capability 会在 exec 时生效。
func canRunTun() bool {
	return isRunAsAdmin() || coreHasNetAdmin()
}

// coreProcessExecutable 返回运行中核心进程实际执行的镜像路径。
// Linux 下 /proc/<pid>/exe 在可执行文件被替换或删除后仍指向进程启动时的 inode，
// 因此可以用它读取"真正在跑"的版本。
func coreProcessExecutable(pid int32) (string, error) {
	if pid <= 0 {
		return "", errors.New("invalid pid")
	}
	return fmt.Sprintf("/proc/%d/exe", pid), nil
}

// tunPermissionGrantSupported 表示可以在程序内直接给核心授权。
func tunPermissionGrantSupported() bool {
	return true
}

// coreHasNetAdmin 读取核心二进制的 security.capability 扩展属性。
func coreHasNetAdmin() bool {
	if corePath == "" {
		return false
	}
	buf := make([]byte, 64)
	n, err := unix.Getxattr(corePath, "security.capability", buf)
	if err != nil || n <= 0 {
		return false
	}
	return parseCapNetAdmin(buf[:n])
}

// parseCapNetAdmin 解析内核 vfs_cap_data 结构，判断是否包含生效的 CAP_NET_ADMIN。
// 布局见 include/uapi/linux/capability.h：
//
//	__le32 magic_etc;                 // 低 24 位 revision，bit0 为 effective 标志
//	struct { __le32 permitted; __le32 inheritable; } data[2];
//
// revision 3 会在 data[2] 后追加 rootid，但前面的 permitted 位布局不变。
func parseCapNetAdmin(buf []byte) bool {
	if len(buf) < 12 {
		return false
	}
	magic := binary.NativeEndian.Uint32(buf[0:4])
	if magic&0x1 == 0 {
		// 只授予 permitted 而未授予 effective 时，进程执行后不会真正持有该能力
		return false
	}
	var permitted uint64
	switch magic & 0xFF000000 {
	case 0x01000000: // VFS_CAP_REVISION_1
		permitted = uint64(binary.NativeEndian.Uint32(buf[4:8]))
	case 0x02000000, 0x03000000: // VFS_CAP_REVISION_2 / VFS_CAP_REVISION_3
		if len(buf) < 16 {
			return false
		}
		permitted = uint64(binary.NativeEndian.Uint32(buf[4:8])) |
			uint64(binary.NativeEndian.Uint32(buf[12:16]))<<32
	default:
		return false
	}
	return permitted&(1<<capNetAdmin) != 0
}

// firstExistingFile 返回第一个存在的路径；都不存在时返回空串。
func firstExistingFile(paths ...string) string {
	for _, p := range paths {
		if isFileExist(p) {
			return p
		}
	}
	return ""
}

// grantCoreTunPermission 通过 pkexec 弹出系统认证窗口，用 setcap 只给核心
// 添加 TUN 需要的 capability。只修改核心文件，不改变 Gohomo 自身的权限。
func grantCoreTunPermission() error {
	if corePath == "" {
		return errors.New(I.TranSys("msg.error.core.not_found", map[string]any{"Dir": dataDir}))
	}
	manualCommand := fmt.Sprintf(`sudo setcap cap_net_admin,cap_net_raw+ep "%s"`, corePath)

	// 只用固定系统路径，不走 PATH：这两个程序会交给 pkexec 以 root 执行，
	// PATH 中若存在用户可替换的同名文件，等于把提权入口交了出去。
	setcapPath := firstExistingFile("/usr/sbin/setcap", "/usr/bin/setcap", "/sbin/setcap", "/bin/setcap")
	pkexecPath := firstExistingFile("/usr/bin/pkexec", "/bin/pkexec", "/usr/sbin/pkexec")
	if setcapPath == "" || pkexecPath == "" {
		return errors.New(I.TranSys("msg.error.core.config.tun_permission_tool_missing", map[string]any{"Command": manualCommand}))
	}

	out, err := exec.Command(pkexecPath, setcapPath, "cap_net_admin,cap_net_raw+ep", corePath).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return errors.New(I.TranSys("msg.error.core.config.tun_permission_failed", map[string]any{"Error": detail}))
	}
	return nil
}

// tunElevationRestartSupported 表示是否需要以管理员身份重启整个程序。
// Linux 只需要给核心文件加 capability，程序本身保持普通用户运行。
func tunElevationRestartSupported() bool {
	return false
}

// restartElevatedForTun 在 Linux 下不使用。
func restartElevatedForTun() (bool, error) {
	return false, errors.New("restarting as administrator is not used on Linux")
}

// startUpdatedInstance 启动刚替换好的新版本；--wait-instance 让新实例等待
// 当前实例释放单实例锁后接管。过滤掉旧进程的代理环境变量，避免重启瞬间连错端口。
func startUpdatedInstance(exePath string) error {
	cmd := exec.Command(exePath, argWaitInstance)
	cmd.Dir = filepath.Dir(exePath)
	cmd.Env = updateRestartEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// installUpdateAndRestart 用校验过的新二进制替换当前程序并启动新实例。
// Linux 允许替换/删除运行中的可执行文件：先把旧文件改名为 .old，再把 .new
// 改名到原路径；启动新实例成功后直接删除 .old（旧进程仍持有已删除 inode），
// 任一步失败都回滚。
func installUpdateAndRestart(exePath, newPath string) error {
	backupPath := exePath + updateBackupSuffix
	if err := os.Remove(backupPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove old backup: %w", err)
	}
	if err := os.Rename(exePath, backupPath); err != nil {
		return fmt.Errorf("backup current executable: %w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		_ = os.Rename(backupPath, exePath)
		return fmt.Errorf("replace executable: %w", err)
	}
	if err := os.Chmod(exePath, 0755); err != nil {
		_ = os.Remove(exePath)
		_ = os.Rename(backupPath, exePath)
		return fmt.Errorf("set executable permission: %w", err)
	}
	if err := startUpdatedInstance(exePath); err != nil {
		_ = os.Remove(exePath)
		_ = os.Rename(backupPath, exePath)
		return fmt.Errorf("start new version: %w", err)
	}
	_ = os.Remove(backupPath)
	return nil
}

// autoStartFilePath 返回 XDG autostart 目录下的桌面入口文件路径。
func autoStartFilePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "autostart", "gohomo.desktop"), nil
}

func setAutoStart(enable bool) error {
	path, err := autoStartFilePath()
	if err != nil {
		return err
	}

	if !enable {
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}

	var b strings.Builder
	b.WriteString("[Desktop Entry]\n")
	b.WriteString("Type=Application\n")
	fmt.Fprintf(&b, "Name=%s\n", AppName)
	b.WriteString("Comment=System tray wrapper for Mihomo\n")
	fmt.Fprintf(&b, "Exec=\"%s\"\n", exePath)
	// 自启动管理器（GNOME Tweaks、KDE 自启动等）会显示这个图标。
	// 发布包里 icon.png 与程序同目录；自己编译没带图标时跳过该行。
	iconPath := filepath.Join(filepath.Dir(exePath), "icon.png")
	if isFileExist(iconPath) {
		fmt.Fprintf(&b, "Icon=%s\n", iconPath)
	}
	b.WriteString("Terminal=false\n")
	b.WriteString("X-GNOME-Autostart-enabled=true\n")
	return os.WriteFile(path, []byte(b.String()), 0644)
}

func isAutoStartEnabled() bool {
	path, err := autoStartFilePath()
	if err != nil {
		return false
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	exePath, err := os.Executable()
	if err != nil {
		return false
	}
	return strings.Contains(string(content), fmt.Sprintf(`Exec="%s"`, exePath))
}

// findProcessId 按进程名查找进程 id，未找到返回 0。
func findProcessId(processName string) int32 {
	if processName == "" {
		return 0
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		pid, err := strconv.ParseInt(entry.Name(), 10, 32)
		if err != nil || pid <= 0 {
			continue
		}
		if processNameMatches(int32(pid), processName) {
			return int32(pid)
		}
	}
	return 0
}

// isPidAlive 检查指定 pid 的进程是否还存活。
func isPidAlive(pid int32) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(int(pid), 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

// processNameMatches 判断指定 pid 的进程是否就是核心进程。
// Linux 的 comm 会被截断到 15 字节，优先用 /proc/<pid>/exe 的 basename 比较。
func processNameMatches(pid int32, name string) bool {
	if pid <= 0 || name == "" {
		return false
	}
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err == nil && exe != "" {
		exe = strings.TrimSuffix(exe, " (deleted)")
		return filepath.Base(exe) == name
	}
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false
	}
	commStr := strings.TrimSpace(string(comm))
	if len(commStr) >= 15 {
		return strings.HasPrefix(name, commStr)
	}
	return commStr == name
}

// coreBinaryMatches 判断文件名是否是可用的核心程序：
// mihomo 前缀、普通文件、且带可执行位。
func coreBinaryMatches(name string, info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() {
		return false
	}
	if !strings.HasPrefix(strings.ToLower(name), strings.ToLower(CoreShowName)) {
		return false
	}
	return info.Mode().Perm()&0111 != 0
}

// trayClickSupported 表示托盘库是否支持通过点击回调主动弹出菜单。
// Linux 的 StatusNotifierItem 由桌面环境负责弹出菜单，库的右键回调是空实现，
// 左键回调传入的 IMenu 为 nil，无法使用 ShowMenu。
func trayClickSupported() bool {
	return false
}

// terminalCandidates 返回按优先级排列、实际存在于 PATH 中的终端启动项。
func terminalCandidates() []terminalCommand {
	names := []string{
		"x-terminal-emulator",
		"ptyxis",
		"gnome-terminal",
		"kgx",
		"konsole",
		"xfce4-terminal",
		"mate-terminal",
		"tilix",
		"terminator",
		"alacritty",
		"kitty",
		"foot",
		"xterm",
		"urxvt",
		"xdg-terminal-exec",
	}
	if term := strings.TrimSpace(os.Getenv("TERMINAL")); term != "" {
		names = append([]string{term}, names...)
	}
	var out []terminalCommand
	seen := make(map[string]bool)
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil || seen[path] {
			continue
		}
		seen[path] = true
		out = append(out, terminalCommand{LabelKey: "tray.open.options.terminal", Name: path})
	}
	return out
}

// terminalCommands 返回托盘菜单里的终端入口（只显示第一个候选）。
func terminalCommands() []terminalCommand {
	if candidates := terminalCandidates(); len(candidates) > 0 {
		return candidates[:1]
	}
	return nil
}

// buildTerminalCommand 构造终端启动命令，并尽量让它在指定目录打开。
func buildTerminalCommand(tc terminalCommand, dir string) *exec.Cmd {
	cmd := exec.Command(tc.Name)
	cmd.Dir = dir
	cmd.Env = os.Environ()

	// 解析软链，x-terminal-emulator 在部分发行版上指向 gnome-terminal.wrapper
	resolved := tc.Name
	if p, err := filepath.EvalSymlinks(tc.Name); err == nil {
		resolved = p
	}
	base := filepath.Base(resolved)
	switch {
	case strings.Contains(base, "gnome-terminal"):
		// 从已有终端里启动时，gnome-terminal 默认会复用窗口开新标签页，
		// 看起来像“没反应”；强制开新窗口。
		cmd.Args = append(cmd.Args, "--window", "--working-directory="+dir)
	case strings.Contains(base, "ptyxis"):
		// Ubuntu 新版默认终端（x-terminal-emulator 常指向它）。
		// 不加 --new-window 时会在已打开的窗口里开标签页。
		cmd.Args = append(cmd.Args, "--new-window", "--working-directory="+dir)
	case strings.Contains(base, "xfce4-terminal"),
		strings.Contains(base, "tilix"):
		cmd.Args = append(cmd.Args, "--working-directory="+dir)
	case strings.Contains(base, "konsole"):
		cmd.Args = append(cmd.Args, "--workdir", dir)
	case strings.Contains(base, "terminator"):
		cmd.Args = append(cmd.Args, "--working-directory="+dir)
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// openTerminalCommand 在指定目录打开终端窗口。
// 第一个候选启动失败或立即异常退出时，自动尝试 PATH 中的其他终端。
func openTerminalCommand(tc terminalCommand, dir string) error {
	candidates := []terminalCommand{tc}
	for _, c := range terminalCandidates() {
		if c.Name != tc.Name {
			candidates = append(candidates, c)
		}
	}

	var lastErr error
	for _, cand := range candidates {
		cmd := buildTerminalCommand(cand, dir)
		if err := cmd.Start(); err != nil {
			lastErr = err
			log.Printf("Failed to start terminal %s: %v", cand.Name, err)
			continue
		}

		// 启动器很快退出且报错时换下一个候选；正常常驻则视为成功。
		// gnome-terminal/ptyxis 这类客户端会把窗口交给后台 server 后立刻以 0 退出。
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err == nil {
				return nil
			}
			lastErr = err
			log.Printf("Terminal %s exited early: %v", cand.Name, err)
		case <-time.After(700 * time.Millisecond):
			go func() { <-done }()
			return nil
		}
	}

	if lastErr == nil {
		lastErr = errors.New("no terminal emulator found")
	}
	return fmt.Errorf("tried %d terminal launcher(s): %w", len(candidates), lastErr)
}
