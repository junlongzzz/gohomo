package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/junlongzzz/gohomo/i18n"
)

// 启动参数。Windows 从托盘切换 TUN 需要整个进程提权时，会以管理员身份
// 重新启动自己并传入这两个参数。
const (
	argEnableTun    = "--enable-tun"    // 新实例启动后把代理模式切到 TUN
	argWaitInstance = "--wait-instance" // 等待旧实例退出并释放单实例锁
)

var (
	build   string // 编译时的git提交哈希
	version string // 程序版本

	workDir string // 工作目录(程序所在目录)
	dataDir string // 数据目录(所有用户数据集中于此,便于便携迁移)
	logDir  string // 日志目录
	tempDir string // 临时文件目录(data/tmp)

	I *i18n.I18n // i18n

	logFilePath    string // 当前正在写入的日志文件路径，防止被清理
	instanceLocked bool   // 是否已持有单实例锁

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

	// 初始化临时文件目录并清理上次运行遗留的临时文件
	initTempDir()
	// 清理上次自更新可能遗留的未完成文件与旧版本备份
	cleanupUpdateLeftovers()
	go cleanupUpdateBackup()
	// 初始化应用配置
	initAppConfig()
	// 修正通知激活器注册信息（Windows 下避免与同机其他 go-toast 程序冲突）
	prepareNotifications()
	// 应用一次性启动参数（Windows 提权重启后切换 TUN）
	applyStartupOptions()
	// 确定核心程序与配置文件路径（订阅需要在此之前决定配置来源）
	initCorePaths()
	// 决定核心配置来源；返回值表示核心就绪后是否还需刷新一次订阅
	refreshAfterCoreStart := initSubscription()
	// 初始化核心；返回 false 表示当前进程即将退出，由提权重启的新实例接管
	if !initCore() {
		return
	}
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
	if instanceLocked {
		// 单实例锁已获取表示程序已正常运行，退出需要清理。
		// 经 coreMutex 与在途的 restartCore 串行，避免刚停掉的核心又被拉起
		shutdownCore()
	}
	releaseSingleInstanceLock()
	cleanupPreviewFiles()
	messageBoxAlert(AppName, fmt.Sprintln(v...))
	// 错误退出码，方便外部脚本/调度器判断
	os.Exit(1)
}

// hasCommandLineFlag 判断启动参数中是否包含指定开关。
func hasCommandLineFlag(flag string) bool {
	for _, arg := range os.Args[1:] {
		if arg == flag {
			return true
		}
	}
	return false
}

// 检查是否为单实例
func checkSingleInstance() {
	acquired, err := acquireInstanceLock()
	if err != nil {
		// 无法创建/锁定文件时不阻止启动，只记录日志
		log.Println("Failed to acquire single instance lock:", err)
		return
	}
	// 提权重启时旧实例还在做退出清理，新实例需要等它释放锁再接管
	if !acquired && hasCommandLineFlag(argWaitInstance) {
		deadline := time.Now().Add(30 * time.Second)
		for !acquired && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
			acquired, err = acquireInstanceLock()
			if err != nil {
				log.Println("Failed to acquire single instance lock:", err)
				return
			}
		}
	}
	if !acquired {
		fatal(I.TranSys("msg.error.already_running", nil))
	}
	instanceLocked = true
}

// releaseSingleInstanceLock 释放单实例锁，可重复调用
func releaseSingleInstanceLock() {
	if !instanceLocked {
		// 未持有锁（例如第二个实例启动失败走 fatal 路径），不能去动属于其他实例的锁文件
		return
	}
	instanceLocked = false
	releaseInstanceLock()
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
