package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"
)

// CoreConfig core配置信息
type CoreConfig struct {
	// 本程序需要的一些配置字段
	Port               int
	MixedPort          int
	ExternalController string
	Secret             string
	ExternalUi         string
	ExternalUiName     string

	// 额外自定义字段，不在yaml配置文件中
	ApiEnabled      bool   // 是否启用外部控制api
	ExternalUiAddr  string // 外部ui地址
	OfficialUiAddr  string // 官方ui地址
	YACDUiAddr      string // YACD 面板地址（该项目自身名为 "Yet Another Clash Dashboard"）
	ZashBoardUiAddr string // zashboard ui地址
	HttpProxyPort   int    // http代理端口
	AllowLan        bool   // allow-lan：决定 bind-address 是否真的参与监听
	BindAddress     string // 配置里的 bind-address，端口就绪探测要据此选地址
}

const (
	// coreStartGracePeriod 无法探测端口时（TUN 模式）判定启动成功的等待时长
	coreStartGracePeriod = 500 * time.Millisecond
	// coreReadyTimeout 等待核心 http 端口就绪的上限
	coreReadyTimeout = 10 * time.Second
	// coreReadyPollInterval 端口就绪的轮询间隔
	coreReadyPollInterval = 100 * time.Millisecond
	// coreVersionProbeTimeout 执行核心 -v 探测版本的上限
	coreVersionProbeTimeout = 3 * time.Second
)

// coreVersionCache 可执行文件版本缓存。
// 用 path+mtime+size 判断是否需要重新执行 -v；自带 mu 防止并发场景下重复 fork。
type coreVersionCache struct {
	mu      sync.Mutex
	Path    string
	Version string
	Valid   bool
	MTime   time.Time
	Size    int64
}

// invalidate 丢弃版本缓存，下次读取时重新探测。
func (c *coreVersionCache) invalidate() {
	c.mu.Lock()
	c.MTime = time.Time{}
	c.Size = 0
	c.mu.Unlock()
}

// coreStartVersionRecord 记录本次核心启动时磁盘文件的版本。
// 带文件 capability 的核心进程是 non-dumpable，普通用户读不到 /proc/<pid>/exe；
// 这时用启动时记录的版本兜底（文件未变化时它就是实际运行的版本）。
type coreStartVersionRecord struct {
	mu      sync.Mutex
	PID     int32
	Version string
	Valid   bool
}

var (
	coreDir           string // core工作目录
	coreName          string // core程序名称
	corePath          string // core程序路径
	coreConfigPath    string // core配置文件路径
	coreRunConfigPath string // core实际运行配置文件路径

	coreConfig atomic.Pointer[CoreConfig] // core配置信息

	coreMutex     sync.Mutex    // 互斥锁，保护核心进程操作 + 配置读取
	coreLogWriter *SwitchWriter // 日志输出

	coreActivePid    atomic.Int32           // 当前活动的核心进程 PID，0 表示未运行
	coreVersion      coreVersionCache       // 磁盘上核心文件的版本缓存
	coreRunVersion   coreVersionCache       // 运行中核心进程所用镜像的版本缓存
	coreStartVersion coreStartVersionRecord // 本次启动时记录的核心文件版本

	proxyEnvVars = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} // 代理环境变量

	// programProxy 本程序自己设置的代理地址（未设置时为 nil），每次请求时现读。
	// 不能依赖 http.ProxyFromEnvironment：它在首次调用后就把环境变量缓存进 envProxyOnce，
	// 之后再 Setenv/Unsetenv 都不生效，system → tun 切走时请求仍会打向已停的 Core 端口
	programProxy atomic.Pointer[string]
)

// initCorePaths 在核心初始化之前确定核心程序、工作目录与配置文件路径。
// 拆出此步骤是为了让订阅功能能在 initCore 之前拿到 coreDir/coreConfigPath，
// 从而在核心启动前就决定好配置来源（订阅产物 or 手工 config.yaml）
func initCorePaths() {
	coreDir = filepath.Join(dataDir, "core")
	if !isFileExist(coreDir) {
		// core目录不存在则自动创建
		if err := os.MkdirAll(coreDir, 0755); err != nil {
			fatal("Failed to create core directory:", err)
		}
	}

	// 查找数据目录下是否存在文件名以 mihomo 开头，以 .exe 结尾的文件
	if paths := findCoreExes(dataDir); len(paths) > 0 {
		corePath = paths[0]
		log.Println("Found core:", corePath)
	}
	if corePath == "" {
		if messageBoxConfirm(AppName, I.TranSys("msg.error.core.confirm_download", nil)) {
			_ = shellOpen(fmt.Sprintf("%s/releases/latest", CoreGitHubRepo))
			// 用户主动去下载核心：核心尚未启动、系统代理也未设置，只需释放单实例锁再退出
			releaseSingleInstanceLock()
			os.Exit(0)
		}
		fatal(I.TranSys("msg.error.core.not_found", map[string]any{"Dir": dataDir}))
	} else {
		// 获取core文件名
		coreName = filepath.Base(corePath)
	}

	// 运行配置文件路径
	coreRunConfigPath = filepath.Join(coreDir, "config.auto-gen")

	// 初始化配置对象
	coreConfig.Store(&CoreConfig{})

	// 只定位，不创建：创建兜底配置必须晚于订阅拉取，
	// 否则 initSubscription 会把刚生成的兜底文件误判为"已有可用配置"而跳过同步拉取
	resolveCoreConfigPath()
}

// coreConfigSearchPaths 核心配置文件搜索路径，首选订阅产物的落盘位置
func coreConfigSearchPaths() []string {
	return []string{
		filepath.Join(dataDir, coreConfigFileName),
		filepath.Join(dataDir, "config.yml"),
		filepath.Join(coreDir, coreConfigFileName),
		filepath.Join(coreDir, "config.yml"),
	}
}

// resolveCoreConfigPath 定位核心配置文件，返回是否找到。
// 供 initCorePaths 与订阅更新后复用：订阅会写入 data/config.yaml，
// 若此前定位到的是 core/config.yaml 兜底文件，需要重新定位才能让订阅生效。
// 只定位不创建，已有文件一律原地保留，不删除用户数据
func resolveCoreConfigPath() bool {
	for _, path := range coreConfigSearchPaths() {
		if isFileExist(path) {
			coreConfigPath = path
			return true
		}
	}
	coreConfigPath = ""
	return false
}

// currentCoreConfigPath 读取当前生效的核心配置文件路径。
// resolveCoreConfigPath 会在订阅刷新时（持 appConfigMutex）改写该值，
// 托盘等无锁场景必须经由本函数读取，否则与写入构成数据竞争
func currentCoreConfigPath() string {
	appConfigMutex.Lock()
	defer appConfigMutex.Unlock()
	return coreConfigPath
}

// ensureCoreConfigPath 确保存在可用的核心配置文件；都没有时创建最小初始配置。
// 订阅产物会先落盘，因此启用订阅时这里通常不会真的创建文件
func ensureCoreConfigPath() {
	if resolveCoreConfigPath() {
		return
	}

	log.Println("Can't find core config, create a initial config file")
	coreConfigPath = coreConfigSearchPaths()[0]
	if err := os.WriteFile(coreConfigPath, []byte(`mixed-port: 7890`), 0644); err != nil {
		// 创建初始配置失败时直接抛错提示
		fatal(I.TranSys("msg.error.core.config.not_found", map[string]any{
			"Dir1": dataDir,
			"Dir2": coreDir,
		}))
	}
}

// initCore 加载核心配置并启动核心进程。
// 返回 false 表示当前进程即将退出，由提权重启的新实例接管。
func initCore() bool {
	// 订阅产物或手工配置此时都应已就位，兜底创建必须在此刻之前完成
	ensureCoreConfigPath()

	// 启动时先处理 TUN 权限，避免配置是 TUN 却直接退出。
	// Linux：核心文件被替换（更新核心）后 capability 会丢失，可原地用 pkexec 重新授权；
	// Windows：TUN 必须整个进程提权，询问后以管理员身份重启自己。
	// 取消授权/重启则本次运行退回系统代理，用户可稍后从托盘重新切换。
	if getAppConfig().ProxyMode == ProxyModeTun && !canRunTun() {
		switch {
		case tunElevationRestartSupported():
			if messageBoxConfirm(AppName, I.TranSys("msg.info.tun_restart_as_admin", nil)) {
				launched, err := restartElevatedForTun()
				if err != nil {
					messageBoxAlert(AppName, I.TranSys("msg.error.core.config.tun_restart_failed", map[string]any{"Error": err}))
				} else if launched {
					return false // 新实例会等待单实例锁后接管，并应用配置里的 TUN
				}
			}
		case tunPermissionGrantSupported():
			if messageBoxConfirm(AppName, I.TranSys("msg.info.tun_grant_permission", nil)) {
				if grantErr := grantCoreTunPermission(); grantErr != nil {
					log.Println("Failed to grant TUN permission:", grantErr)
					messageBoxAlert(AppName, fmt.Sprint(grantErr))
				}
			}
		}
		if !canRunTun() {
			cfg := *getAppConfig()
			cfg.ProxyMode = ProxyModeSystem
			appConfig.Store(&cfg)
			log.Println("TUN permission missing, falling back to system proxy")
			sendNotification(I.TranSys("msg.info.tun_permission_fallback", nil))
		}
	}

	// 加载核心配置
	if err := loadCoreConfig(); err != nil {
		fatal(err)
	}

	// 初始化日志输出
	coreLogWriter = NewSwitchWriter(log.Writer(), getAppConfig().CoreLogEnabled)

	if startCore() {
		if getAppConfig().ProxyMode == ProxyModeSystem {
			// 设置系统代理
			setCoreProxy()
		}
	} else {
		fatal(I.TranSys("msg.error.core.start_failed", nil))
	}
	return true
}

// buildCoreConfig 把原始核心配置与应用配置合并成最终配置，并校验其可用性。
// 只做纯计算，不读盘、不写盘、不取锁：订阅落盘前要先跑一遍同样的校验，
// 避免把一份"能解析但不能用"的配置写进 data/config.yaml 后就没法启动。
// 刻意不检查管理员权限——那是运行环境的属性，不是配置内容的问题，
// 由 loadCoreConfig 在真正启动前判断
func buildCoreConfig(baseConfig map[string]any, tempAppConfig *AppConfig) (map[string]any, *CoreConfig, error) {
	// CoreOverride 是尚未迁移的旧版内联写法（正常启动时会被迁移到独立文件），
	// 保留它优先于独立文件的合并顺序以兼容旧配置
	mergedConfig := deepMerge(baseConfig, tempAppConfig.CoreOverride)
	// 独立覆写文件 config.override.yaml 后合并：同名键以文件为准。
	// 两层都支持 ! / + / <> 语义，并按顺序逐层作用
	mergedConfig = deepMerge(mergedConfig, tempAppConfig.CoreOverrideFile)
	// 覆写运行模式
	mergedConfig["mode"] = tempAppConfig.CoreRunMode
	// 覆写tun配置
	tun, _ := mergedConfig["tun"].(map[string]any)
	// 设置是否启用tun。必须先拷贝：覆写使用 `tun!` 时 mergedConfig["tun"]
	// 会直接引用配置快照里的 map，就地写入会污染快照（影响后续 DeepEqual 判断，
	// 甚至让程序把 enable 写回用户的覆写内容）
	tun = maps.Clone(tun)
	if tun == nil {
		// 不存在 or 类型不对 → 新建
		tun = make(map[string]any)
	}
	tunEnabled := tempAppConfig.ProxyMode == ProxyModeTun
	tun["enable"] = tunEnabled
	mergedConfig["tun"] = tun

	tempConfig := &CoreConfig{}

	if mixedPort := cast.ToInt(mergedConfig["mixed-port"]); mixedPort != 0 {
		tempConfig.MixedPort = mixedPort
		tempConfig.HttpProxyPort = mixedPort
	} else if port := cast.ToInt(mergedConfig["port"]); port != 0 {
		tempConfig.Port = port
		tempConfig.HttpProxyPort = port
	}
	// TUN 模式不依赖 http/mixed 代理端口；仅在需要 http 代理（system/close）时缺端口才视为错误
	if tempConfig.HttpProxyPort == 0 && !tunEnabled {
		return nil, nil, errors.New(I.TranSys("msg.error.core.config.missing_port", nil))
	}

	tempConfig.AllowLan = cast.ToBool(mergedConfig["allow-lan"])
	tempConfig.BindAddress = cast.ToString(mergedConfig["bind-address"])
	tempConfig.ExternalController = cast.ToString(mergedConfig["external-controller"])
	return mergedConfig, tempConfig, nil
}

// validateCoreConfigContent 用运行时同一套规则校验一份尚未落盘的核心配置。
// 订阅内容通过校验才允许覆盖 data/config.yaml，否则一份缺 mixed-port 的配置
// 会顶掉用户原本能用的文件，下次启动直接 fatal 且没有托盘可救
func validateCoreConfigContent(content []byte) error {
	parsed := make(map[string]any)
	if err := yaml.Unmarshal(content, &parsed); err != nil {
		return errors.New(I.TranSys("msg.subscription.invalid_file", nil))
	}
	_, _, err := buildCoreConfig(parsed, getAppConfig())
	return err
}

// 加载配置文件
func loadCoreConfig() error {
	coreMutex.Lock()
	defer coreMutex.Unlock()

	// 直接读取原始配置文件并解析为 map，保留 key 的大小写。
	// 不走 viper.AllSettings()：viper 大小写不敏感会把 proxy-providers / rule-providers 等
	// 自定义名称小写化，而 proxy-groups 的 use、rules 里的引用是原样字符串，会导致 provider 引用断链。
	raw, err := os.ReadFile(coreConfigPath)
	if err != nil {
		return errors.New(I.TranSys("msg.error.core.config.read_failed", map[string]any{"Error": err}))
	}
	baseConfig := make(map[string]any)
	if err = yaml.Unmarshal(raw, &baseConfig); err != nil {
		return errors.New(I.TranSys("msg.error.core.config.read_failed", map[string]any{"Error": err}))
	}

	mergedConfig, tempConfig, err := buildCoreConfig(baseConfig, getAppConfig())
	if err != nil {
		return err
	}
	// TUN 需要核心创建虚拟网卡：进程本身有 root/CAP_NET_ADMIN，或核心文件被授予了
	// CAP_NET_ADMIN 才起得来。这项检查留在运行时而非 buildCoreConfig：
	// 订阅落盘前的校验只看内容本身
	if getAppConfig().ProxyMode == ProxyModeTun && !canRunTun() {
		return errors.New(I.TranSys("msg.error.core.config.tun_without_admin", nil))
	}
	tempConfig.Secret = cast.ToString(mergedConfig["secret"])
	tempConfig.ExternalUi = cast.ToString(mergedConfig["external-ui"])
	tempConfig.ExternalUiName = cast.ToString(mergedConfig["external-ui-name"])

	if host, port, err := net.SplitHostPort(tempConfig.ExternalController); err == nil {
		// 需要配置了外部控制器API时才能使用控制面板
		tempConfig.ApiEnabled = true

		if host == "" || host == "0.0.0.0" || host == "::" {
			// 形如 :9090 的格式，监听的是所有地址，管理面板就默认使用本地地址
			host = "127.0.0.1"
		}

		// secret 可能含 &/#/+ 等 query 关键字符，必须编码
		escapedSecret := url.QueryEscape(tempConfig.Secret)
		escapedHost := url.QueryEscape(host)
		escapedPort := url.QueryEscape(port)

		if tempConfig.ExternalUi != "" {
			// 配置了本地外部用户UI
			uiUrlPath := "/ui"
			if tempConfig.ExternalUiName != "" {
				// 去除开头/末尾的斜杠
				uiUrlPath += "/" + strings.Trim(tempConfig.ExternalUiName, "/")
			}
			// 本地面板地址
			tempConfig.ExternalUiAddr = fmt.Sprintf("http://%s%s/#/setup?http=true&hostname=%s&port=%s&secret=%s",
				net.JoinHostPort(host, port), uiUrlPath, escapedHost, escapedPort, escapedSecret)
		}

		// 官方面板地址
		tempConfig.OfficialUiAddr = fmt.Sprintf("https://metacubex.github.io/metacubexd/#/setup?http=true&hostname=%s&port=%s&secret=%s",
			escapedHost, escapedPort, escapedSecret)
		// YACD 面板
		tempConfig.YACDUiAddr = fmt.Sprintf("https://yacd.metacubex.one/?hostname=%s&port=%s&secret=%s",
			escapedHost, escapedPort, escapedSecret)
		// zashboard
		tempConfig.ZashBoardUiAddr = fmt.Sprintf("https://board.zash.run.place/#/setup?http=true&hostname=%s&port=%s&secret=%s",
			escapedHost, escapedPort, escapedSecret)
	}

	// 保存到运行配置文件
	if err := func() error {
		out, err := yaml.Marshal(mergedConfig)
		if err != nil {
			return err
		}
		// 头部声明此文件是程序生成产物，避免用户误编辑后下次 reload 被静默覆盖
		header := fmt.Sprintf("# AUTO-GENERATED — DO NOT EDIT\n# Generated from: %s\n# Manual edits will be silently overwritten on next reload.\n\n", coreConfigPath)
		return os.WriteFile(coreRunConfigPath, append([]byte(header), out...), 0644)
	}(); err != nil {
		return errors.New(I.TranSys("msg.error.core.config.write_running_failed", map[string]any{"Error": err}))
	}

	// 配置解析校验成功，临时配置提交给正式配置
	coreConfig.Store(tempConfig)
	notifyTrayRuntimeChanged()
	log.Println("Core config loaded:", coreConfigPath)
	return nil
}

// startCore 启动核心进程
func startCore() bool {
	// 兜底：restartCore 的检查与真正 spawn 之间隔着一次完整的 stopCore（可能耗时数秒），
	// 这段窗口里用户完全可能点了退出。此处再确认一次，避免为正在退出的程序拉起新进程
	if appExiting.Load() {
		log.Println("Application is exiting, skip starting core")
		return false
	}
	if isCoreRunning() {
		log.Println("Core is already running")
		// 复用已存在的核心（例如上次异常退出留下的进程）时也要建立版本兜底；
		// 无法读 /proc 的 non-dumpable 核心至少能显示磁盘文件的版本
		if pid := coreActivePid.Load(); pid > 0 {
			recordCoreStartVersion(pid)
		}
		return true
	}

	// 启动core程序
	cmd := execCommand(corePath, "-d", coreDir, "-f", coreRunConfigPath)
	// 重定向输出到log
	cmd.Stdout = coreLogWriter
	cmd.Stderr = coreLogWriter
	//cmd.Stdin = nil
	if err := cmd.Start(); err != nil {
		log.Println("Failed to start core:", err)
		return false
	}

	pid := int32(cmd.Process.Pid)
	coreActivePid.Store(pid)
	// 记录启动时的文件版本：带文件 capability 的核心是 non-dumpable，
	// 后续读不到 /proc/<pid>/exe 时用它作为运行版本兜底
	recordCoreStartVersion(pid)
	notifyTrayRuntimeChanged()

	// 同时异步等待进程退出，在退出时清空 PID，避免后续操作误用已退出的 PID
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if coreActivePid.CompareAndSwap(pid, 0) {
			clearCoreStartVersion()
		}
		// 核心自行退出（崩溃/被杀）时立即刷新托盘状态
		notifyTrayRuntimeChanged()
		exited <- err
	}()
	if !waitCoreReady(pid, exited) {
		return false
	}
	log.Println("Core started, pid:", pid)
	return true
}

// coreProcessGone 判断核心进程是否确已消失。
// 先非阻塞读一次 exited，再用 PID 存活探测兜底：非阻塞 select 可能抢在等待
// goroutine 发送之前跑完 default 分支，只看 channel 会把刚崩溃的核心判成"还活着"
func coreProcessGone(pid int32, exited <-chan error) bool {
	select {
	case <-exited:
		return true
	default:
	}
	if coreActivePid.Load() == 0 {
		return true
	}
	return pid > 0 && !isPidAlive(pid)
}

// waitCoreReady 等待核心真正可用后返回。
//
// 进程活着不等于服务可用：mihomo 先读配置，在 ApplyConfig 里才创建监听器。
// 而此刻系统代理环境变量已指向该端口（setCoreProxy），过早发起的请求会被拒，
// 订阅的启动后台刷新正是撞在这上面。TUN 模式下核心不监听 http 端口，无从探测，退回固定等待。
//
// 端口始终未就绪但进程仍活着时返回 true 而非 false：核心进程确实活着，判失败会让 initCore
// 走 fatal 把正常运行的核心杀掉，那比"订阅拉取失败一次"严重得多。进程确已消失则是另一回事，
// 按失败返回，避免把一个已崩溃的核心报成启动成功
func waitCoreReady(pid int32, exited <-chan error) bool {
	port := getCoreConfig().HttpProxyPort
	if port <= 0 {
		select {
		case err := <-exited:
			log.Println("Core exited during startup:", err)
			return false
		case <-time.After(coreStartGracePeriod):
		}
		if coreProcessGone(pid, exited) {
			log.Println("Core is gone before startup grace period ended")
			return false
		}
		return true
	}

	// 探测地址要跟随 bind-address，但**仅在 allow-lan 开启时**：mihomo 的 genAddr 在
	// allow-lan 为 false 时无条件返回 127.0.0.1:port，bind-address 整个被忽略。
	// 若这里不判断，一份"写了 bind-address、没开 allow-lan"的配置会让每次重启都
	// 白等满 10 秒超时（见 listener.go 的 genAddr）
	probeBindAddress := ""
	if coreCfg := getCoreConfig(); coreCfg.AllowLan {
		probeBindAddress = coreCfg.BindAddress
	}
	addr := net.JoinHostPort(coreProbeHost(probeBindAddress), fmt.Sprintf("%d", port))
	deadline := time.Now().Add(coreReadyTimeout)
	for time.Now().Before(deadline) {
		// 程序开始退出就立即结束等待，否则用户点"退出"后还要干等满 10 秒超时。
		// 本函数在 restartCore 里持 coreMutex 被调用，而退出清理（shutdownCore）也在这把锁上，
		// 两边严格串行：核心是健康就按成功返回，交给随后持同一把锁的清理去摘代理；
		// 进程已消失则如实返回失败
		if appExiting.Load() {
			gone := coreProcessGone(pid, exited)
			log.Println("Application is exiting, stop waiting for core readiness")
			return !gone
		}

		select {
		case err := <-exited:
			log.Println("Core exited during startup:", err)
			return false
		case <-time.After(coreReadyPollInterval):
		}

		conn, err := net.DialTimeout("tcp", addr, coreReadyPollInterval)
		if err == nil {
			_ = conn.Close()
			log.Println("Core proxy port is ready:", addr)
			return true
		}
	}

	// 超时前最后确认一次进程是否还活着：等待窗口从 500ms 拉长到 10s 后，
	// "核心在窗口内崩溃"被误判成启动成功的概率显著变大
	if coreProcessGone(pid, exited) {
		log.Println("Core is gone before the readiness deadline")
		return false
	}

	log.Printf("Core proxy port %s not ready after %v, continue anyway\n", addr, coreReadyTimeout)
	return true
}

// coreProbeHost 把生效的 bind-address 映射成一个可拨号的地址。
// allow-lan 关闭时调用方传空串（mihomo 此时固定监听 127.0.0.1）；开启时
// "*" 表示监听所有网卡，回环同样可达，其余具体地址则绑到哪就探哪
func coreProbeHost(bindAddress string) string {
	switch strings.TrimSpace(bindAddress) {
	case "", "*", "0.0.0.0", "::", "[::]":
		return "127.0.0.1"
	default:
		host := strings.TrimSpace(bindAddress)
		// 去掉可能带的 IPv6 方括号，JoinHostPort 会自行处理
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
		return host
	}
}

// shutdownCore 退出路径专用：在 coreMutex 保护下清代理并停核心。
// fatal / onExit 原先不持任何锁就直接 stopCore，与在途的 restartCore 交错时
// 可能"先被停掉、又被重新拉起"，留下一个没人管的孤儿进程。
// 与 restartCore 共用一把锁后，两边严格串行；配合 appExiting 置位，
// 后到的那一方会直接放弃
func shutdownCore() {
	// 不用无条件 Lock：fatal 也可能从 panic 恢复路径进来，而 panic 可能正好发生在
	// coreMutex 的保护区内，非重入锁会把退出流程永久卡死。
	// 有限等待即可：常见情况下锁是空闲的，立刻拿到；真有在途重启时，它每动核心进程前
	// 都会复查 appExiting，会自己放弃，等待上限不必覆盖它完整的停止耗时
	const wait = 2 * time.Second
	deadline := time.Now().Add(wait)
	for !coreMutex.TryLock() {
		if time.Now().After(deadline) {
			log.Println("Core mutex still held during shutdown, cleaning up without it")
			unsetCoreProxy()
			stopCore()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer coreMutex.Unlock()
	unsetCoreProxy()
	stopCore()
}

// stopCore 停止核心进程
func stopCore() bool {
	pid := coreActivePid.Load()

	// 通过 PID 查找进程对象，验证是否为核心进程
	if p := findProcessByPid(pid); p != nil {
		if !processNameMatches(p, coreName) {
			pid = 0 // PID 存活但不是核心进程，按名称兜底查找
		}
	} else {
		pid = 0 // PID 已失效，按名称兜底查找
	}

	// PID 无效或不匹配，按程序名称兜底查找
	if pid == 0 {
		pid = findProcessId(coreName)
	}
	if pid == 0 {
		log.Println("Core is not running")
		clearCoreStartVersion()
		return true
	}

	// 结束进程
	if err := killProcessGracefully(pid); err != nil {
		log.Println("Failed to stop core gracefully:", err)
		return false
	}
	coreActivePid.Store(0)
	clearCoreStartVersion()
	notifyTrayRuntimeChanged()
	log.Println("Core stopped, pid:", pid)
	return true
}

// restartCore 重启核心进程。
// 退出保护放在这里而不是各调用方：onExit / fatal 的清理路径不持锁，一旦本函数开始执行，
// 唯一可靠的判断点就是"动核心进程的这一刻"，在它之前任何时刻开始退出都应当放弃重启
func restartCore() bool {
	coreMutex.Lock()
	defer coreMutex.Unlock()

	// 程序已在退出：退出清理会 unsetCoreProxy + stopCore，这里若继续 startCore
	// 就会留下一个脱离管理的核心进程，且系统代理已被清空
	if appExiting.Load() {
		log.Println("Application is exiting, skip core restart")
		return false
	}
	return stopCore() && startCore()
}

// 检查core程序是否正在运行：先走 PID 快路径，未命中按 exe 名兜底（处理核心自重启场景）
func isCoreRunning() bool {
	if pid := coreActivePid.Load(); pid > 0 && isPidAlive(pid) {
		return true
	}
	if found := findProcessId(coreName); found > 0 {
		coreActivePid.Store(found)
		return true
	}
	coreActivePid.Store(0)
	return false
}

func setProxyEnv(proxyUrl string) {
	p := proxyUrl
	programProxy.Store(&p)
	for _, k := range proxyEnvVars {
		_ = os.Setenv(k, proxyUrl)
	}
}

func unsetProxyEnv() {
	programProxy.Store(nil)
	for _, k := range proxyEnvVars {
		_ = os.Unsetenv(k)
	}
}

// httpProxyFunc 供本程序的出站请求使用，按当前时刻的代理状态决定是否走代理：
// 程序设置过代理（system 模式且核心在跑）就用它；否则读用户自己的环境变量。
// 这里每次请求都会重新执行，所以模式切换能立刻生效
func httpProxyFunc(req *http.Request) (*url.URL, error) {
	if p := programProxy.Load(); p != nil {
		return url.Parse(*p)
	}
	return http.ProxyFromEnvironment(req)
}

// newHTTPClient 创建使用 httpProxyFunc 的 http.Client。
// 不能直接 &http.Client{Timeout: ...}：不指定 Transport 时用的是 http.DefaultTransport，
// 其 Proxy 是 http.ProxyFromEnvironment 且带进程级缓存，system → tun 切换后仍走旧端口
func newHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = httpProxyFunc
	return &http.Client{Timeout: timeout, Transport: transport}
}

// 设置系统代理为core配置的代理
func setCoreProxy() bool {
	host := "127.0.0.1"
	port := fmt.Sprintf("%d", getCoreConfig().HttpProxyPort)
	set := setProxy(true, host, port, formatProxyBypass(getAppConfig().ProxyByPass))
	// host/port 已知，直接拼装代理环境变量，省去一次系统代理回查。
	// 即使系统代理设置失败（例如 Linux 上不受支持的桌面），本程序与子进程
	// 仍可通过核心端口上网，订阅刷新不会因此失效。
	setProxyEnv(fmt.Sprintf("http://%s:%s", host, port))
	return set
}

// 取消core代理
func unsetCoreProxy() bool {
	unsetProxyEnv()
	return unsetProxy()
}

// probeCoreVersion 执行可执行文件的 -v 并解析版本号。
// 只认第一段是 Mihomo 的输出，避免把其他可执行文件的输出误当成核心版本。
func probeCoreVersion(path string) (string, bool) {
	// 非核心的可执行文件可能不响应 -v 而长期不退，探测必须有上限，避免卡住托盘刷新
	ctx, cancel := context.WithTimeout(context.Background(), coreVersionProbeTimeout)
	defer cancel()

	output, err := execCommandContext(ctx, path, "-v").Output()
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(output))
	if len(fields) >= 3 && strings.EqualFold(fields[0], CoreShowName) {
		return fields[2], true
	}
	return "", false
}

// getExecutableVersion 返回指定可执行文件的版本；
// path+mtime+size 未变时直接使用缓存，文件变了才重新 fork -v。
func getExecutableVersion(cache *coreVersionCache, path string) (string, bool) {
	if path == "" {
		return "", false
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()

	info, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	mtime, size := info.ModTime(), info.Size()
	if cache.Path == path && cache.MTime.Equal(mtime) && cache.Size == size {
		return cache.Version, cache.Valid
	}

	v, ok := probeCoreVersion(path)
	cache.Path = path
	cache.Version = v
	cache.Valid = ok
	cache.MTime = mtime
	cache.Size = size
	return v, ok
}

// getCoreFileVersion 返回磁盘上核心文件的版本。文件不存在、不可执行或不是
// Mihomo 核心时返回 false，由调用方显示不可用状态。
func getCoreFileVersion() (string, bool) {
	return getExecutableVersion(&coreVersion, corePath)
}

// getRunningCoreVersion 返回正在运行的核心进程实际使用的版本。
// 优先读 /proc/<pid>/exe（文件被替换/删除时仍指向进程启动时的 inode）；
// 带文件 capability 的核心是 non-dumpable，普通用户读不到该路径，
// 这时退回启动时记录的版本。
func getRunningCoreVersion() (string, bool) {
	pid := coreActivePid.Load()
	if pid <= 0 {
		return "", false
	}
	// Windows 没有 Linux /proc/<pid>/exe 那样指向启动时旧 inode 的路径：
	// 核心文件被“重命名旧文件 → 写入新文件”替换后，process.Exe() 返回的路径
	// 会指向磁盘上的新文件，继续探测会把新版本误当成运行版本。优先使用启动时
	// 记录的版本，才能正确识别“磁盘已更新、运行中仍是旧版本”。
	if runtime.GOOS == "windows" {
		if v, ok := getCoreStartVersion(pid); ok {
			return v, true
		}
	}
	if exePath, err := coreProcessExecutable(pid); err == nil && exePath != "" {
		if sameFiles(exePath, corePath) {
			if v, ok := getCoreFileVersion(); ok {
				return v, true
			}
		} else if v, ok := getExecutableVersion(&coreRunVersion, exePath); ok {
			return v, true
		}
	}
	return getCoreStartVersion(pid)
}

// recordCoreStartVersion 在核心启动成功后记录磁盘文件的版本，供无法读 /proc 时兜底。
func recordCoreStartVersion(pid int32) {
	v, ok := getCoreFileVersion()
	coreStartVersion.mu.Lock()
	coreStartVersion.PID = pid
	coreStartVersion.Version = v
	coreStartVersion.Valid = ok
	coreStartVersion.mu.Unlock()
}

func clearCoreStartVersion() {
	coreStartVersion.mu.Lock()
	coreStartVersion.PID = 0
	coreStartVersion.Version = ""
	coreStartVersion.Valid = false
	coreStartVersion.mu.Unlock()
}

func getCoreStartVersion(pid int32) (string, bool) {
	coreStartVersion.mu.Lock()
	defer coreStartVersion.mu.Unlock()
	if coreStartVersion.PID != pid || !coreStartVersion.Valid {
		return "", false
	}
	return coreStartVersion.Version, true
}

// sameFiles 判断两个路径是否指向同一个文件（跟随软链，比较设备号+inode）。
func sameFiles(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

// coreVersionInfo 汇总托盘需要展示的核心版本信息。
type coreVersionInfo struct {
	Running        bool
	RunningVersion string
	RunningOK      bool
	FileVersion    string
	FileOK         bool
}

// getCoreVersionInfo 读取运行中进程与磁盘文件的版本。
func getCoreVersionInfo() coreVersionInfo {
	info := coreVersionInfo{Running: isCoreRunning()}
	if info.Running {
		info.RunningVersion, info.RunningOK = getRunningCoreVersion()
	}
	info.FileVersion, info.FileOK = getCoreFileVersion()
	return info
}

// displayed 返回要展示的版本文本，以及该文本是否是一个真实版本号。
// 运行中优先显示实际运行进程的版本；未运行显示磁盘文件版本。
func (i coreVersionInfo) displayed() (string, bool) {
	if i.Running {
		if i.RunningOK && i.RunningVersion != "" {
			return i.RunningVersion, true
		}
		return I.TranSys("tray.core_version.unknown", nil), false
	}
	if i.FileOK && i.FileVersion != "" {
		return i.FileVersion, true
	}
	return I.TranSys("tray.core_version.unavailable", nil), false
}

// title 返回托盘里的核心菜单标题。
func (i coreVersionInfo) title() string {
	v, isVersion := i.displayed()
	if isVersion {
		return fmt.Sprintf("%s %s", CoreShowName, v)
	}
	return fmt.Sprintf("%s (%s)", CoreShowName, v)
}

// pendingUpdate 表示磁盘上的核心文件与正在运行的进程版本不同，
// 需要重启核心才能生效。
func (i coreVersionInfo) pendingUpdate() bool {
	return i.Running &&
		i.RunningOK && i.RunningVersion != "" &&
		i.FileOK && i.FileVersion != "" &&
		i.RunningVersion != i.FileVersion
}

// watchCoreBinary 监听核心文件被外部替换（例如 mihomo 通过 API 自更新），
// 及时刷新托盘里显示的核心版本号。
// 监听所在目录而不是文件本身：更新器通常是"写临时文件 → rename 覆盖"，
// 文件 inode 会变化，直接监听文件只能收到一次事件。
func watchCoreBinary() {
	if corePath == "" {
		return
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Println("Failed to watch core binary:", err)
		return
	}
	if err = watcher.Add(filepath.Dir(corePath)); err != nil {
		log.Println("Failed to watch core binary:", err)
		_ = watcher.Close()
		return
	}

	go func() {
		defer watcher.Close()

		var debounceTimer *time.Timer
		scheduleRefresh := func() {
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			// 等更新器写完或改名完成再探测版本，避免对半成品文件执行 -v
			debounceTimer = time.AfterFunc(time.Second, func() {
				coreVersion.invalidate()
				coreRunVersion.invalidate()
				notifyTrayRuntimeChanged()
			})
		}

		coreFilePath := filepath.Clean(corePath)
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				if !samePath(event.Name, coreFilePath) {
					continue
				}
				if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) ||
					event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove) ||
					event.Has(fsnotify.Chmod) {
					scheduleRefresh()
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				log.Println("Core binary watcher error:", err)
			}
		}
	}()
}

// samePath 判断两个路径是否相同。Windows 路径不区分大小写；
// Linux 必须保持大小写敏感，否则会误匹配同目录下的另一个文件。
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// 获取core配置信息
func getCoreConfig() *CoreConfig {
	return coreConfig.Load()
}
