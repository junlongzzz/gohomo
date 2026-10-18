package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/junlongzzz/gohomo/i18n"
	"golang.org/x/sys/windows"
)

var (
	build   string // 编译时的git提交哈希
	version string // 程序版本

	workDir string // 工作目录(程序所在目录)
	dataDir string // 数据目录(所有用户数据集中于此,便于便携迁移)
	logDir  string // 日志目录

	I *i18n.I18n // i18n

	logFilePath    string         // 当前正在写入的日志文件路径，防止被清理
	lockFilePath   string         // 单实例锁文件路径
	lockFileHandle windows.Handle // 锁文件句柄

	// appExiting 标记程序正在退出。退出时的清理（fatal/onExit）不持锁，
	// 后台的订阅刷新据此提前放弃，避免与清理路径交错操作同一个核心进程
	appExiting atomic.Bool
)

func main() {
	// 初始化i18n
	I = i18n.New()
	if err := I.Init(); err != nil {
		fatal("Failed to init i18n:", err)
	}

	// 检查是否为单实例
	checkSingleInstance()
	defer releaseSingleInstanceLock()

	// 获取当前程序的执行所在目录
	executable, err := os.Executable()
	if err != nil {
		fatal("Failed to get executable path:", err)
	}
	workDir = filepath.Dir(executable)
	// 所有用户数据集中到 exe 同级的 data 目录,程序本体留在根目录,便于升级替换时不丢数据
	dataDir = filepath.Join(workDir, "data")
	// 把旧版本散落在 workDir 根目录的数据一次性迁移到 data 目录(幂等)
	// 在日志初始化前执行,迁移日志暂存,待日志就绪后输出
	migrateLogs := migrateLegacyData()

	logDir = filepath.Join(dataDir, "logs")
	if !isFileExist(logDir) {
		// 日志目录不存在则自动创建
		if err = os.MkdirAll(logDir, 0755); err != nil {
			fatal("Failed to create log directory:", err)
		}
	}
	// 使用当天日期作为日志文件名
	logFilePath = filepath.Join(logDir, fmt.Sprintf("%s.log", time.Now().Format("2006-01-02")))
	// 删除7天前的日志文件
	go delOutdatedLogs(7 * 24 * time.Hour)
	logFile, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		fatal("Failed to open log file:", err)
	}
	defer logFile.Close()
	// 将日志输出重定向到文件
	log.SetOutput(logFile)

	// 会话分隔行:日志文件以 O_APPEND 追加写入,同一天多次启动会累积在同一个文件里,
	// 用一行装饰分隔标记本次启动的起点,便于区分是哪一次启动产生的日志
	log.Println(strings.Repeat("-", 30))

	defer func() {
		// 捕获panic
		if r := recover(); r != nil {
			panicMsg := fmt.Sprintf("Panic: %v", r)
			log.Println(panicMsg)
			log.Println("Stack trace:\n", string(debug.Stack()))
			fatal(panicMsg)
		}
	}()

	log.Printf("Version: %s (%s)\n", version, build)
	log.Println("Work directory:", workDir)
	log.Println("Data directory:", dataDir)
	for _, l := range migrateLogs {
		log.Println(l)
	}

	// 初始化应用配置
	initAppConfig()
	// 确定核心程序与配置文件路径（订阅需要在此之前决定配置来源）
	initCorePaths()
	// 决定核心配置来源；返回值表示核心就绪后是否还需刷新一次订阅
	refreshAfterCoreStart := initSubscription()
	// 初始化核心
	initCore()
	// 核心已就绪（含端口），此时发起订阅刷新才不会再撞上"代理指向未监听的端口"。
	// 自动刷新不弹错误框：订阅源不可用不该每次启动都打扰用户，失败仅记日志
	if refreshAfterCoreStart {
		go refreshSubscription(false)
	}
	// 系统托盘
	initSystray()
}

// 发生错误退出程序时的提示，避免无法看到错误消息
func fatal(v ...any) {
	log.Println(v...)
	// 置位后等待在途的订阅刷新让路，再开始清理，避免两条路径交错操作同一个核心进程
	appExiting.Store(true)
	if lockFileHandle != 0 {
		// 文件锁已经初始化表示程序已正常运行，退出需要清理。
		// 经 coreMutex 与在途的 restartCore 串行，避免刚停掉的核心又被拉起
		shutdownCore()
	}
	releaseSingleInstanceLock()
	messageBoxAlert(AppName, fmt.Sprintln(v...))
	// 错误退出码，方便外部脚本/调度器判断
	os.Exit(1)
}

// 检查是否为单实例
func checkSingleInstance() {
	lockFilePath = filepath.Join(os.TempDir(), "gohomo.pid")
	// 将路径转换为 UTF16
	pathPtr, _ := windows.UTF16PtrFromString(lockFilePath)

	// 尝试创建/打开文件
	// FILE_SHARE_READ: 允许别人读
	// 但不给 FILE_SHARE_WRITE 或 FILE_SHARE_DELETE，这样第二个进程尝试打开时就会失败
	handle, err := windows.CreateFile(
		pathPtr,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // 0 表示不共享：第二个进程尝试打开会报 "Access is denied"
		nil,
		windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)

	if err != nil {
		// 如果报错是“拒绝访问”或“文件被占用”，说明已有实例
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			fatal(I.TranSys("msg.error.already_running", nil))
		}
		return
	}

	// 成功获取句柄，将其存入全局变量防止被 GC 回收
	lockFileHandle = handle
}

// releaseSingleInstanceLock 释放单实例锁句柄并清理 pid 文件，可重复调用
func releaseSingleInstanceLock() {
	if lockFileHandle == 0 {
		// 未持有锁（例如第二个实例启动失败走 fatal 路径），不能去动属于其他实例的 pid 文件
		return
	}
	_ = windows.CloseHandle(lockFileHandle)
	lockFileHandle = 0
	if lockFilePath != "" {
		// 句柄已关闭（独占打开时无法删除），此时才能安全清理 pid 文件
		_ = os.Remove(lockFilePath)
	}
}

// 删除清理指定过期时长的日志文件
func delOutdatedLogs(age time.Duration) {
	_ = filepath.WalkDir(logDir, func(path string, info os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() && path != logDir {
			// 跳过子目录
			return filepath.SkipDir
		}
		// 判断文件名是否以.log结尾
		if !strings.HasSuffix(info.Name(), ".log") {
			return nil
		}
		// 跳过当前正在使用的日志文件
		if logFilePath != "" && strings.EqualFold(path, logFilePath) {
			return nil
		}
		// 获取文件修改时间
		fileInfo, err := info.Info()
		if err != nil {
			return err
		}
		fileAge := time.Since(fileInfo.ModTime())
		if fileAge > age {
			// 删除过期文件
			_ = os.Remove(path)
		}
		return nil
	})
}

// migrateMarkerName 迁移完成标记,位于 data 目录内。存在即表示旧数据迁移已成功执行过。
const migrateMarkerName = ".migrate-done"

// migrateLegacyData 把旧版本散落在 exe 同级目录的数据一次性迁移到 data 目录。
// 幂等性以 data/.migrate-done 标记文件为准,仅在本次迁移全部成功后写入;
// 全新安装(无任何旧数据)时写入标记并跳过。仅移动数据文件,绝不触碰 gohomo.exe 本体。
// 返回迁移日志,由调用方在日志初始化后输出(本函数在日志初始化前执行)。
func migrateLegacyData() []string {
	markerPath := filepath.Join(dataDir, migrateMarkerName)

	// 幂等锚点:标记文件存在说明迁移已成功执行过,直接跳过。
	// 此处必须用标记文件而非 isFileExist(dataDir) 判断——日志目录(见 main)与 Scoop 的
	// persist 目录都可能先于迁移创建 data 目录,用目录存在性判断会把这类情况误判成
	// "已迁移"而整体跳过,导致旧配置永久滞留原地、核心以空配置启动并静默重建。
	if isFileExist(markerPath) {
		return nil
	}

	// 收集 workDir 根目录下需要迁移的旧数据项
	type moveItem struct{ src, dst string }
	var items []moveItem
	add := func(name string) {
		src := filepath.Join(workDir, name)
		if isFileExist(src) {
			items = append(items, moveItem{src, filepath.Join(dataDir, name)})
		}
	}
	add("gohomo.yaml")
	add("config.yaml")
	add("config.yml")
	add("logs")
	add("core")
	add("meta-backup")

	// mihomo*.exe:在 workDir 根目录查找(跳过子目录,与启动时的查找逻辑一致)
	for _, p := range findCoreExes(workDir) {
		items = append(items, moveItem{p, filepath.Join(dataDir, filepath.Base(p))})
	}

	var logs []string

	// data 目录已存在却仍有旧数据散落在 exe 同级,属于布局混杂或上次迁移不完整。
	// 明确告警:此时同名目标不会被覆盖,冲突项会逐个失败,绝不静默吞掉这种情况。
	if len(items) > 0 && isFileExist(dataDir) {
		logs = append(logs, fmt.Sprintf(
			"%s already exists but legacy data is still beside the executable; conflicting files will not be moved",
			dataDir))
	}

	if err := os.MkdirAll(dataDir, 0755); err != nil {
		// 目录都建不出来,不写标记,留待下次启动重试
		return append(logs, fmt.Sprintf("Failed to create data directory: %v", err))
	}

	if len(items) == 0 {
		logs = append(logs, "No legacy data to migrate")
	} else {
		logs = append(logs, fmt.Sprintf("Migrating %d legacy item(s) into %s", len(items), dataDir))
	}

	failed := false
	for _, it := range items {
		// 目标已存在时绝不能继续:Rename 在 Windows 上底层是 MoveFileEx +
		// MOVEFILE_REPLACE_EXISTING,会直接覆盖同名文件。若 data 目录里已有用户
		// 正在用的配置,覆盖就等于用旧数据顶掉新数据,属于静默数据丢失。
		// 因此这里跳过并告警,把"哪份为准"交给用户决定。
		if isFileExist(it.dst) {
			failed = true
			logs = append(logs, fmt.Sprintf("Skip %s: destination %s already exists", it.src, it.dst))
			continue
		}
		// 同盘 Rename 为原子移动,零拷贝
		if err := os.Rename(it.src, it.dst); err != nil {
			failed = true
			logs = append(logs, fmt.Sprintf("Failed to migrate %s: %v", it.src, err))
		}
	}

	// 仅在所有项都成功迁移时落标记;有冲突或失败则不落,让下次启动继续提醒
	if !failed {
		if err := os.WriteFile(markerPath, nil, 0644); err != nil {
			logs = append(logs, fmt.Sprintf("Failed to write migration marker: %v", err))
		}
	}
	return logs
}
