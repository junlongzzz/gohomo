//go:build windows

package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const regKeyAutoStart = `SOFTWARE\Microsoft\Windows\CurrentVersion\Run`

// bypassSeparator 是 WinINET 代理例外列表使用的分隔符。
const bypassSeparator = ";"

//go:embed static/icon-close.ico
var trayIcon []byte // 托盘图标：代理关闭（原始青色，Windows 使用 ICO）
//go:embed static/icon-system.ico
var trayIconSystem []byte // 托盘图标：系统代理（原始图标 + 蓝色角标 #3B82F6）
//go:embed static/icon-tun.ico
var trayIconTun []byte // 托盘图标：TUN 模式（原始图标 + 琥珀色角标 #F59E0B）

// defaultBypassHosts 是 Windows 下默认的直连地址列表。
var defaultBypassHosts = []string{
	"localhost",
	"127.*",
	"192.168.*",
	"10.*",
	"172.16.*",
	"172.17.*",
	"172.18.*",
	"172.19.*",
	"172.20.*",
	"172.21.*",
	"172.22.*",
	"172.23.*",
	"172.24.*",
	"172.25.*",
	"172.26.*",
	"172.27.*",
	"172.28.*",
	"172.29.*",
	"172.30.*",
	"172.31.*",
	"<local>",
}

var (
	lockFilePath   string
	lockFileHandle windows.Handle

	modKernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procFreeConsole              = modKernel32.NewProc("FreeConsole")
	procAttachConsole            = modKernel32.NewProc("AttachConsole")
	procSetConsoleCtrlHandler    = modKernel32.NewProc("SetConsoleCtrlHandler")
	procGenerateConsoleCtrlEvent = modKernel32.NewProc("GenerateConsoleCtrlEvent")
)

// acquireInstanceLock 通过独占打开 pid 文件实现单实例。
// acquired=false 且 err=nil 表示已有实例在运行；其他错误由调用方决定是否继续。
func acquireInstanceLock() (acquired bool, err error) {
	lockFilePath = filepath.Join(os.TempDir(), "gohomo.pid")
	pathPtr, _ := windows.UTF16PtrFromString(lockFilePath)

	// 不共享读写：第二个进程打开时会得到共享冲突/拒绝访问
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return false, nil
		}
		return false, err
	}

	lockFileHandle = handle
	return true, nil
}

func releaseInstanceLock() {
	if lockFileHandle == 0 {
		return
	}
	_ = windows.CloseHandle(lockFileHandle)
	lockFileHandle = 0
	if lockFilePath != "" {
		// 句柄已关闭（独占打开时无法删除），此时才能安全清理 pid 文件
		_ = os.Remove(lockFilePath)
	}
}

// sendShutdownSignal 向核心发送优雅退出信号。
// Windows 没有 SIGTERM，用控制台 CTRL_BREAK 让 mihomo 走正常退出流程。
func sendShutdownSignal(pid int32) error {
	if pid <= 0 {
		return errors.New("pid can not be zero")
	}
	// 先脱离当前 console；GUI 进程本身没有 console，ERROR_INVALID_HANDLE 是正常的
	ret, _, err := procFreeConsole.Call()
	if ret == 0 && !errors.Is(err, windows.ERROR_INVALID_HANDLE) {
		return err
	}

	// 恢复父控制台
	defer procAttachConsole.Call(uintptr(^uint32(0)))

	// 尝试附加到目标进程的控制台
	ret, _, err = procAttachConsole.Call(uintptr(pid))
	if ret == 0 {
		// ERROR_INVALID_HANDLE：目标进程没有控制台，无法发送 Ctrl 事件，需要走 force kill
		// ERROR_ACCESS_DENIED：已有控制台，可能是权限问题，仍然尝试发送
		if errors.Is(err, windows.ERROR_INVALID_HANDLE) {
			return fmt.Errorf("target process %d has no console: %w", pid, windows.ERROR_INVALID_HANDLE)
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
	}

	// 尝试设置控制台处理程序，让当前进程忽略 Ctrl 事件（防止误伤自己）
	ret, _, err = procSetConsoleCtrlHandler.Call(0, 1)
	if ret == 0 {
		return err
	}
	// 恢复当前进程对 Ctrl 事件的响应
	defer procSetConsoleCtrlHandler.Call(0, 0)

	// 发送 CTRL_BREAK_EVENT 事件，因为 windows 不支持信号
	ret, _, err = procGenerateConsoleCtrlEvent.Call(windows.CTRL_BREAK_EVENT, uintptr(pid))
	if ret == 0 {
		return err
	}

	return nil
}

// toastActivatorGUID 是 Gohomo 通知专用的 COM 激活器 GUID。
// beeep 底层 go-toast v1 硬编码了库级默认 GUID {0F82E845-CB89-4039-BDBF-67CA33254C76}，
// 同机其他基于 go-toast 的程序（本机是 Magpie）会把该 CLSID 的 LocalServer32
// 注册成自己的 exe。若 Gohomo 通知继续指向默认 GUID，点击通知就会拉起那个程序。
// 这里固定使用 Gohomo 自己的 GUID：点击通知找不到 COM 服务，保持无动作。
const toastActivatorGUID = "{6E1D5A39-4B7C-4F2A-9C8E-2D3B7A1F5E90}"

// prepareNotifications 在发送通知前修正通知激活器注册信息。
// go-toast 的写入带"值已存在则跳过"逻辑，因此旧的冲突 GUID 必须在这里主动覆盖；
// 同时清掉旧版本遗留的失效 IconUri，让本次通知重新写入当前图标路径。
func prepareNotifications() {
	key, _, err := registry.CreateKey(registry.CURRENT_USER,
		`SOFTWARE\Classes\AppUserModelId\`+AppName,
		registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		log.Println("Failed to prepare notification registration:", err)
		return
	}
	defer key.Close()

	current, _, err := key.GetStringValue("CustomActivator")
	if err != nil || !strings.EqualFold(current, toastActivatorGUID) {
		if err = key.SetStringValue("CustomActivator", toastActivatorGUID); err != nil {
			log.Println("Failed to set notification activator GUID:", err)
		}
	}
	// 旧版本可能把 IconUri 写成临时文件；go-toast 不会覆盖已有值，删掉后由通知逻辑重写
	_ = key.DeleteValue("IconUri")
}

// shellOpen 用系统默认关联程序打开 URL / 文件 / 目录
func shellOpen(target string) error {
	verb, _ := windows.UTF16PtrFromString("open")
	file, _ := windows.UTF16PtrFromString(target)
	return windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}

// messageBox 显示消息框；confirm 为 true 时带确认/取消按钮。
// 返回值：alert 恒为 true；confirm 为用户是否点击确认。
func messageBox(title, content string, confirm bool) bool {
	captionPtr, _ := windows.UTF16PtrFromString(title)
	textPtr, _ := windows.UTF16PtrFromString(content)
	flags := uint32(windows.MB_OK | windows.MB_ICONINFORMATION)
	if confirm {
		flags = windows.MB_OKCANCEL | windows.MB_ICONQUESTION
	}
	ret, _ := windows.MessageBox(0, textPtr, captionPtr, flags)
	return ret == 1
}

// execCommand 创建不显示控制台窗口的控制台子进程。
func execCommand(name string, arg ...string) *exec.Cmd {
	return execCommandContext(context.Background(), name, arg...)
}

// execCommandContext 与 execCommand 相同，但支持超时/取消。
func execCommandContext(ctx context.Context, name string, arg ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, arg...)
	cmd.SysProcAttr = &windows.SysProcAttr{
		// CREATE_NO_WINDOW: 控制台子进程不分配可见的 conhost 窗口
		// CREATE_NEW_PROCESS_GROUP: 让子进程接收 Ctrl+Break 信号以优雅退出
		CreationFlags: windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
	return cmd
}

// isRunAsAdmin 判断当前进程是否以管理员权限运行。
func isRunAsAdmin() bool {
	var token windows.Token
	err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token)
	if err != nil {
		return false
	}
	defer token.Close()

	var elevated uint32
	var outLen uint32

	err = windows.GetTokenInformation(
		token,
		windows.TokenElevation,
		(*byte)(unsafe.Pointer(&elevated)),
		uint32(unsafe.Sizeof(elevated)),
		&outLen,
	)
	if err != nil {
		return false
	}

	return elevated != 0
}

// canRunTun 判断当前进程是否具备开启 TUN 的权限。
func canRunTun() bool {
	return isRunAsAdmin()
}

// coreProcessExecutable 返回运行中核心进程的可执行文件路径。
func coreProcessExecutable(pid int32) (string, error) {
	return processExecutable(pid)
}

// tunPermissionGrantSupported 表示是否支持在程序内直接授予权限。
// Windows 需要通过 UAC 以管理员身份重新启动程序，不走此流程。
func tunPermissionGrantSupported() bool {
	return false
}

// grantCoreTunPermission 在 Windows 下不支持：没有文件 capability，
// TUN 必须让整个进程以管理员身份运行。
func grantCoreTunPermission() error {
	return errors.New("granting TUN permission from the app is not supported on Windows")
}

// tunElevationRestartSupported 表示需要以管理员身份重新启动整个程序来开启 TUN。
func tunElevationRestartSupported() bool {
	return true
}

// restartElevatedForTun 通过 UAC 以管理员身份重新启动自己，新实例会等待
// 当前进程释放单实例锁后接管，并应用 --enable-tun。
// launched=false 表示用户在 UAC 中取消，不是错误。
func restartElevatedForTun() (launched bool, err error) {
	exePath, err := os.Executable()
	if err != nil {
		return false, err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exePath)
	args, _ := windows.UTF16PtrFromString(argEnableTun + " " + argWaitInstance)
	cwd, _ := windows.UTF16PtrFromString(filepath.Dir(exePath))
	err = windows.ShellExecute(0, verb, file, args, cwd, windows.SW_SHOWNORMAL)
	if err != nil {
		if errors.Is(err, windows.ERROR_CANCELLED) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// startUpdatedInstance 启动刚替换好的新版本；--wait-instance 让新实例等待
// 当前实例释放单实例锁后接管。过滤掉旧进程的代理环境变量，避免重启瞬间连错端口。
func startUpdatedInstance(exePath string) error {
	cmd := exec.Command(exePath, argWaitInstance)
	cmd.Dir = filepath.Dir(exePath)
	cmd.Env = updateRestartEnv()
	cmd.SysProcAttr = &windows.SysProcAttr{
		CreationFlags: windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// installUpdateAndRestart 用校验过的新二进制替换当前程序并启动新实例。
// Windows 不能覆盖正在运行的 exe，但可以改名：先把 gohomo.exe 改名为 .old，
// 再把 .new 改名为 gohomo.exe；任一步失败都回滚，避免留下坏主程序。
// 运行中的 .old 无法自删，由新版本启动后的 cleanupUpdateBackup 清理。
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
	if err := startUpdatedInstance(exePath); err != nil {
		_ = os.Remove(exePath)
		_ = os.Rename(backupPath, exePath)
		return fmt.Errorf("start new version: %w", err)
	}
	return nil
}

func setAutoStart(enable bool) error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}

	key, err := registry.OpenKey(registry.CURRENT_USER, regKeyAutoStart, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()

	if enable {
		if err = key.SetStringValue(AppName, fmt.Sprintf(`"%s"`, exePath)); err != nil {
			return err
		}
	} else {
		if err = key.DeleteValue(AppName); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
	}

	return nil
}

func isAutoStartEnabled() bool {
	exePath, err := os.Executable()
	if err != nil {
		return false
	}

	key, err := registry.OpenKey(registry.CURRENT_USER, regKeyAutoStart, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()

	val, _, err := key.GetStringValue(AppName)
	if err != nil {
		return false
	}

	expected := fmt.Sprintf(`"%s"`, exePath)

	return strings.EqualFold(val, expected)
}

// findProcessId 按进程名查找进程 id（不区分大小写），未找到返回 0。
func findProcessId(processName string) int32 {
	if processName == "" {
		return 0
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), processName) {
			return int32(entry.ProcessID)
		}
	}
	return 0
}

// isPidAlive 检查指定 pid 的进程是否还存活。
func isPidAlive(pid int32) bool {
	if pid <= 0 {
		return false
	}
	// PROCESS_QUERY_LIMITED_INFORMATION 权限最低，普通权限进程也能查询
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// 拒绝访问说明进程存在，只是当前权限不足以打开
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err = windows.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	// 259 = STILL_ACTIVE
	return code == 259
}

// processExecutable 返回指定 pid 进程的可执行文件完整路径。
func processExecutable(pid int32) (string, error) {
	if pid <= 0 {
		return "", errors.New("invalid pid")
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err = windows.QueryFullProcessImageName(handle, 0, &buf[0], &size); err != nil {
		return "", err
	}
	return windows.UTF16ToString(buf[:size]), nil
}

// processNameMatches 判断指定 pid 的进程是否就是核心进程。
func processNameMatches(pid int32, name string) bool {
	if pid <= 0 || name == "" {
		return false
	}
	exe, err := processExecutable(pid)
	if err != nil {
		return false
	}
	return strings.EqualFold(filepath.Base(exe), name)
}

// coreBinaryMatches 判断文件名是否是可用的核心程序。
func coreBinaryMatches(name string, _ os.FileInfo) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, strings.ToLower(CoreShowName)) && strings.HasSuffix(lower, ".exe")
}

// trayClickSupported 表示托盘库是否支持通过点击回调主动弹出菜单。
// Windows 支持 SetOnClick/SetOnRClick + ShowMenu。
func trayClickSupported() bool {
	return true
}

// terminalCommands 返回 Windows 下可用的终端启动项。
func terminalCommands() []terminalCommand {
	ps := "pwsh.exe"
	// 先判断 pwsh.exe 是否在环境变量内存在
	if _, err := exec.LookPath(ps); err != nil {
		ps = "powershell.exe"
	}
	return []terminalCommand{
		{LabelKey: "tray.open.options.powershell", Name: ps},
		{LabelKey: "tray.open.options.cmd", Name: "cmd.exe"},
	}
}

// openTerminalCommand 在指定目录打开终端窗口。
// 注意：不能删掉 Stdin/Stdout/Stderr = os.Std*。GUI 进程没有控制台，
// 但赋值后 Go 不会为子进程打开 NUL 设备；配合 CREATE_NEW_CONSOLE，
// 子进程才能正确附着到新控制台。
func openTerminalCommand(tc terminalCommand, dir string) error {
	cmd := exec.Command(tc.Name)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &windows.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_CONSOLE | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP,
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Start()
}
