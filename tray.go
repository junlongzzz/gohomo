package main

import (
	"fmt"
	"log"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/energye/systray"
)

// TrayMenu 需要动态控制的系统托盘菜单项
type TrayMenu struct {
	Core *systray.MenuItem

	ProxyMode struct {
		Menu   *systray.MenuItem
		Close  *systray.MenuItem
		System *systray.MenuItem
		Tun    *systray.MenuItem
	}

	RunMode struct {
		Menu   *systray.MenuItem
		Rule   *systray.MenuItem
		Global *systray.MenuItem
		Direct *systray.MenuItem
	}

	Subscription struct {
		Menu   *systray.MenuItem   // 订阅子菜单：订阅相关操作与选择都收在此处
		Update *systray.MenuItem   // 手动更新订阅（子菜单首项）
		None   *systray.MenuItem   // 不使用订阅，回退手工 config.yaml
		Items  []*systray.MenuItem // 各订阅项，与配置下标一一对应
		Names  []string            // 各订阅项对应的名称
	}

	RestartCore *systray.MenuItem

	Config struct {
		EditConfig *systray.MenuItem // 编辑核心配置；订阅启用时以只读副本查看
	}

	Dashboard struct {
		Menu  *systray.MenuItem
		Local *systray.MenuItem
	}

	More struct {
		AutoStart   *systray.MenuItem
		CoreLog     *systray.MenuItem
		CheckUpdate *systray.MenuItem
	}

	Language struct {
		Menu  *systray.MenuItem
		Auto  *systray.MenuItem
		Items map[string]*systray.MenuItem // 语言代码 → 复选框菜单项
	}
}

// localizedTrayItem 记录需要随语言切换更新标题的菜单项及其翻译 key
type localizedTrayItem struct {
	item *systray.MenuItem
	id   string
}

// localizedTrayItems 由 addMenuItemT / addSubMenuItemT / addSubMenuItemCheckboxT 自动登记，
// 切换语言时统一重新 SetTitle。只在 onReady 构建菜单期间写入
var localizedTrayItems []localizedTrayItem

func registerLocalizedItem(item *systray.MenuItem, id string) *systray.MenuItem {
	localizedTrayItems = append(localizedTrayItems, localizedTrayItem{item: item, id: id})
	return item
}

// addMenuItemT 创建带翻译的根菜单项并登记到语言刷新列表
func addMenuItemT(id string) *systray.MenuItem {
	return registerLocalizedItem(systray.AddMenuItem(I.TranSys(id, nil), ""), id)
}

// addSubMenuItemT 创建带翻译的子菜单项并登记到语言刷新列表
func addSubMenuItemT(parent *systray.MenuItem, id string) *systray.MenuItem {
	return registerLocalizedItem(parent.AddSubMenuItem(I.TranSys(id, nil), ""), id)
}

// addSubMenuItemCheckboxT 创建带翻译的复选子菜单项并登记到语言刷新列表
func addSubMenuItemCheckboxT(parent *systray.MenuItem, id string) *systray.MenuItem {
	return registerLocalizedItem(parent.AddSubMenuItemCheckbox(I.TranSys(id, nil), "", false), id)
}

var (
	trayMenu TrayMenu

	// trayMenuMutex 串行化所有菜单状态更新。
	// updateTrayMenu 会被多条 goroutine 并发调用（changeAppConfig / reloadFromDisk 持
	// appConfigMutex 的路径，以及订阅刷新结束后不持锁的 defer），而 systray 的 MenuItem
	// 字段（title/checked/disabled）与 syncSubscriptionMenu 重建的 Items/Names 切片
	// 都不是并发安全的：一边重算切片一边遍历会越界 panic，字段写入也会互相覆盖
	trayMenuMutex sync.Mutex

	// traySubscriptionRefreshing 标记"更新订阅"正在执行。
	// 菜单同步会按配置 Enable/Disable 该项，若不记住这个状态，任何一个无关的
	// updateTrayMenu（切核心日志、外部改 yaml）都会在下载中途把它重新点亮，允许再排一次下载
	traySubscriptionRefreshing atomic.Bool

	// tunModeSwitching 防止连续点击 TUN 时弹出多个授权/提权窗口
	tunModeSwitching atomic.Bool

	// trayRuntimeReady 表示托盘菜单已构建完成，可以接受状态刷新请求
	trayRuntimeReady atomic.Bool
	// trayRefreshCh 合并刷新请求，容量 1 即可（只关心“需要刷新”）
	trayRefreshCh = make(chan struct{}, 1)

	// trayRuntimeState 记录最近一次写入托盘的动态内容。
	// 只在内容变化时写菜单，避免每次事件刷新都触发 Linux 下的 DBus 菜单重建。
	// 读写都在 trayMenuMutex 内。
	trayRuntimeState struct {
		initialized     bool
		coreTitle       string
		restartTitle    string
		dashVisible     bool
		localVisible    bool
		iconMode        string // 当前托盘图标对应的代理模式
		iconInitialized bool
		language        string // 上次渲染菜单时使用的语言配置
	}

	// trayUpdateStatus 自更新下载时「检查更新」菜单项显示的进度文本（空串表示未在更新）。
	// 读写都在 trayMenuMutex 内。
	trayUpdateStatus string
)

// 初始化系统托盘
func initSystray() {
	// 监听 gohomo.yaml 与 config.override.yaml 的变化，放在此处是避免在初始化核心时就触发配置变化
	watchConfigFiles()
	// 监听核心二进制被外部替换（如 mihomo 自更新），及时刷新托盘里的版本号
	watchCoreBinary()
	systray.Run(onReady, onExit)
}

// enableTunMode 切换 TUN 前检查权限。
// Windows 需要整个进程提权：询问后以管理员身份重启自己；
// Linux 只需要给核心文件加 capability，程序本身仍是普通用户。
func enableTunMode() {
	if !tunModeSwitching.CompareAndSwap(false, true) {
		return
	}
	defer tunModeSwitching.Store(false)

	if !canRunTun() {
		if tunElevationRestartSupported() {
			if !messageBoxConfirm(AppName, I.TranSys("msg.info.tun_restart_as_admin", nil)) {
				return
			}
			launched, err := restartElevatedForTun()
			if err != nil {
				messageBoxAlert(AppName, I.TranSys("msg.error.core.config.tun_restart_failed", map[string]any{"Error": err}))
				return
			}
			if !launched {
				return // 用户取消了 UAC
			}
			// 新实例会等待本进程释放单实例锁后接管；退出时由 onExit 清理核心与系统代理
			systray.Quit()
			return
		}

		if !tunPermissionGrantSupported() {
			messageBoxAlert(AppName, I.TranSys("msg.error.core.config.tun_without_admin", nil))
			return
		}
		if !messageBoxConfirm(AppName, I.TranSys("msg.info.tun_grant_permission", nil)) {
			return
		}
		if err := grantCoreTunPermission(); err != nil {
			messageBoxAlert(AppName, fmt.Sprint(err))
			return
		}
		// setcap 返回成功后再确认一次，避免文件系统不支持 xattr 或安全策略拦截时
		// 把配置切到 TUN 却起不来核心
		if !canRunTun() {
			messageBoxAlert(AppName, I.TranSys("msg.error.core.config.tun_permission_still_missing", nil))
			return
		}
	}
	changeAppConfig(WithProxyMode(ProxyModeTun))
}

// trayIconForProxyMode 返回代理模式对应的托盘图标：
// 关闭使用原始图标，系统代理与 TUN 在原始图标右下角叠加状态角标（蓝 #3B82F6 / 琥珀 #F59E0B）。
func trayIconForProxyMode(proxyMode string) []byte {
	switch proxyMode {
	case ProxyModeSystem:
		return trayIconSystem
	case ProxyModeTun:
		return trayIconTun
	default:
		return trayIcon
	}
}

// applyTrayIconLocked 按代理模式切换托盘图标；只在模式变化时写入，避免重复触发
// 托盘刷新（Linux 会向 DBus 发送 NewIcon 信号）。force 用于启动阶段补发一次图标。
// 调用方必须持有 trayMenuMutex。
func applyTrayIconLocked(proxyMode string, force bool) {
	if !force && trayRuntimeState.iconInitialized && trayRuntimeState.iconMode == proxyMode {
		return
	}
	systray.SetIcon(trayIconForProxyMode(proxyMode))
	trayRuntimeState.iconMode = proxyMode
	trayRuntimeState.iconInitialized = true
}

func onReady() {
	trayMenuMutex.Lock()
	applyTrayIconLocked(getAppConfig().ProxyMode, true)
	trayMenuMutex.Unlock()
	// Linux 后端在 onReady 与 DBus 属性导出之间并发执行：若 SetIcon 恰好落在
	// IconPixmap 已构建、props 尚未赋值之间，初始图标会为空且不会补发 NewIcon。
	// 延迟再设一次，确保桌面环境一定能拿到图标；期间可能已切换代理模式，
	// 因此按当时的模式重新取图标。
	if !trayClickSupported() {
		go func() {
			time.Sleep(time.Second)
			trayMenuMutex.Lock()
			applyTrayIconLocked(getAppConfig().ProxyMode, true)
			trayMenuMutex.Unlock()
		}()
	}
	sendNotification(I.TranSys("tray.start_message", nil))
	systray.SetTitle(AppName)
	systray.SetTooltip(AppName)

	systray.AddMenuItem(fmt.Sprintf("%s %s", AppName, version), AppName).Click(func() {
		// 点击打开主页
		_ = shellOpen(AppGitHubRepo)
	})

	// 分割线
	systray.AddSeparator()

	trayMenu.Core = systray.AddMenuItem(CoreShowName, CoreShowName)
	trayMenu.Core.Click(func() {
		// 点击打开主页
		_ = shellOpen(CoreGitHubRepo)
	})

	trayMenu.ProxyMode.Menu = systray.AddMenuItem(I.TranSys("tray.proxy_mode.title", nil), "")
	trayMenu.ProxyMode.Close = addSubMenuItemCheckboxT(trayMenu.ProxyMode.Menu, "tray.proxy_mode.options.close")
	trayMenu.ProxyMode.System = addSubMenuItemCheckboxT(trayMenu.ProxyMode.Menu, "tray.proxy_mode.options.system")
	trayMenu.ProxyMode.Tun = addSubMenuItemCheckboxT(trayMenu.ProxyMode.Menu, "tray.proxy_mode.options.tun")
	trayMenu.ProxyMode.Close.Click(func() {
		go changeAppConfig(WithProxyMode(ProxyModeClose))
	})
	trayMenu.ProxyMode.System.Click(func() {
		go changeAppConfig(WithProxyMode(ProxyModeSystem))
	})
	trayMenu.ProxyMode.Tun.Click(func() {
		go enableTunMode()
	})

	trayMenu.RunMode.Menu = systray.AddMenuItem(I.TranSys("tray.run_mode.title", nil), "")
	trayMenu.RunMode.Rule = addSubMenuItemCheckboxT(trayMenu.RunMode.Menu, "tray.run_mode.options.rule")
	trayMenu.RunMode.Global = addSubMenuItemCheckboxT(trayMenu.RunMode.Menu, "tray.run_mode.options.global")
	trayMenu.RunMode.Direct = addSubMenuItemCheckboxT(trayMenu.RunMode.Menu, "tray.run_mode.options.direct")
	trayMenu.RunMode.Rule.Click(func() {
		go changeAppConfig(WithCoreRunMode(CoreRunModeRule))
	})
	trayMenu.RunMode.Global.Click(func() {
		go changeAppConfig(WithCoreRunMode(CoreRunModeGlobal))
	})
	trayMenu.RunMode.Direct.Click(func() {
		go changeAppConfig(WithCoreRunMode(CoreRunModeDirect))
	})

	trayMenu.RestartCore = systray.AddMenuItem(I.TranSys("tray.restart_core", nil), "")
	trayMenu.RestartCore.Click(func() {
		// 主线程同步 Disable，避免连点窗口
		disableMenuItem(trayMenu.RestartCore)
		go func() {
			defer enableMenuItem(trayMenu.RestartCore)
			// 复用配置变更路径里"重启核心 + 调代理"的同一份逻辑，并与连点 / 外部编辑串行
			restartCoreManually()
		}()
	})

	// 分割线
	systray.AddSeparator()

	// 订阅子菜单：订阅相关的操作与选择全部收在此处。
	// 顺序即创建顺序：更新订阅（动作）置顶、不使用订阅、随后是按配置动态伸缩的订阅列表。
	// 标题在 updateTrayMenu 中补上当前启用的订阅名（与代理模式 / 运行模式一致）
	trayMenu.Subscription.Menu = systray.AddMenuItem(I.TranSys("tray.subscription.title", nil), "")
	trayMenu.Subscription.Update = addSubMenuItemT(trayMenu.Subscription.Menu, "tray.subscription.update")
	trayMenu.Subscription.Update.Click(func() {
		// 先置位再同步 Disable：之后任何一次 updateTrayMenu（包括本 goroutine 结束时那次）
		// 都会据此保持置灰，直到这次下载真正结束
		traySubscriptionRefreshing.Store(true)
		// 主线程同步 Disable，避免连点造成重复下载
		disableMenuItem(trayMenu.Subscription.Update)
		go func() {
			defer func() {
				traySubscriptionRefreshing.Store(false)
				// 不能无条件 Enable：下载期间用户可能点了"不使用订阅"，那时
				// syncSubscriptionMenu 已按"无启用订阅"把它置灰，这里的 Enable 会把
				// 菜单状态改回与配置不符，让一个点了没反应的项重新可点。
				// 重新同步一次，由配置决定本项该启用还是置灰
				updateTrayMenu(getAppConfig())
			}()
			refreshSubscription(true)
		}()
	})
	trayMenu.Subscription.None = addSubMenuItemCheckboxT(trayMenu.Subscription.Menu, "tray.subscription.none")
	trayMenu.Subscription.None.Click(func() {
		go changeAppConfig(WithEnabledSubscription(""))
	})

	// 核心配置与配置覆写：直接放一级，紧跟在订阅菜单下面
	trayMenu.Config.EditConfig = systray.AddMenuItem(I.TranSys("tray.edit_config", nil), "")
	trayMenu.Config.EditConfig.Click(func() {
		// 必须异步：本回调由 systray 在 runtime.LockOSThread 的消息泵 goroutine 上
		// 同步调用，而 currentCoreConfigPath 要取 appConfigMutex —— 该锁在核心重启
		// 期间被持有时长达秒级。在 UI 线程上等锁会冻住消息泵，托盘与菜单一起卡死
		go func() {
			// 订阅启用时该文件由订阅维护，直接修改会在下次更新时被覆盖，
			// 因此只以只读副本打开供查看；未启用订阅时正常打开真实文件编辑
			if name := activeSubscriptionName(); name != "" {
				if err := openCoreConfigReadOnly(); err != nil {
					messageBoxAlert(AppName, fmt.Sprint(err))
				}
				return
			}
			_ = shellOpen(currentCoreConfigPath())
		}()
	})

	// 与「编辑核心配置」成对：一个打开核心配置主体，一个打开叠加在上面的覆写文件
	addMenuItemT("tray.edit_override").Click(func() {
		// 首次打开时创建一份纯注释模板；写入失败才提示，成功就直接交给系统打开。
		// 必须异步：与「编辑核心配置」一样，避免文件系统操作卡住托盘消息泵
		go func() {
			if err := ensureCoreOverrideFile(); err != nil {
				messageBoxAlert(AppName, fmt.Sprint(err))
				return
			}
			_ = shellOpen(coreOverrideFilePath)
		}()
	})

	trayMenu.Dashboard.Menu = addMenuItemT("tray.core_dashboard.title")
	trayMenu.Dashboard.Local = addSubMenuItemT(trayMenu.Dashboard.Menu, "tray.core_dashboard.options.local_ui")
	trayMenu.Dashboard.Local.Click(func() {
		_ = shellOpen(getCoreConfig().ExternalUiAddr)
	})
	addSubMenuItemT(trayMenu.Dashboard.Menu, "tray.core_dashboard.options.official_ui").Click(func() {
		_ = shellOpen(getCoreConfig().OfficialUiAddr)
	})
	addSubMenuItemT(trayMenu.Dashboard.Menu, "tray.core_dashboard.options.yacd_ui").Click(func() {
		_ = shellOpen(getCoreConfig().YACDUiAddr)
	})
	addSubMenuItemT(trayMenu.Dashboard.Menu, "tray.core_dashboard.options.zash_ui").Click(func() {
		_ = shellOpen(getCoreConfig().ZashBoardUiAddr)
	})

	// 分割线
	systray.AddSeparator()

	// 程序设置：Gohomo 自身配置，与上方核心配置/控制面板分属两层
	addMenuItemT("tray.app_config").Click(func() {
		// 打开配置文件
		_ = shellOpen(appConfigPath)
	})

	workDirMenu := addMenuItemT("tray.open.title")
	// 打开本地工作目录
	addSubMenuItemT(workDirMenu, "tray.open.options.work_dir").Click(func() {
		_ = shellOpen(workDir)
	})

	// 平台相关的终端入口：Windows 是 PowerShell/cmd，Linux 自动探测终端模拟器
	for _, terminal := range terminalCommands() {
		terminal := terminal
		addSubMenuItemT(workDirMenu, terminal.LabelKey).Click(func() {
			// 不阻塞托盘/DBus 回调：终端启动失败时的探测与回退都在后台完成
			go func() {
				if err := openTerminalCommand(terminal, workDir); err != nil {
					messageBoxAlert(AppName, fmt.Sprintf("Failed to start terminal: %v", err))
				}
			}()
		})
	}

	moreMenu := addMenuItemT("tray.more.title")

	trayMenu.More.AutoStart = addSubMenuItemCheckboxT(moreMenu, "tray.more.options.auto_start")
	trayMenu.More.AutoStart.Click(func() {
		go changeAppConfig(WithAutoStart(!checkedMenuItem(trayMenu.More.AutoStart)))
	})

	trayMenu.More.CoreLog = addSubMenuItemCheckboxT(moreMenu, "tray.more.options.core_log")
	trayMenu.More.CoreLog.Click(func() {
		go changeAppConfig(WithCoreLogEnabled(!checkedMenuItem(trayMenu.More.CoreLog)))
	})

	// 语言子菜单：自动检测 + 内嵌 locales 动态生成的语言列表，单选勾选
	trayMenu.Language.Menu = addSubMenuItemT(moreMenu, "tray.language.title")
	trayMenu.Language.Auto = addSubMenuItemCheckboxT(trayMenu.Language.Menu, "tray.language.auto")
	trayMenu.Language.Auto.Click(func() {
		go changeAppConfig(WithLanguage(LanguageAuto))
	})
	trayMenu.Language.Items = make(map[string]*systray.MenuItem)
	for _, lang := range I.Languages() {
		code := lang.Code
		item := trayMenu.Language.Menu.AddSubMenuItemCheckbox(lang.Name, "", false)
		trayMenu.Language.Items[code] = item
		item.Click(func() {
			go changeAppConfig(WithLanguage(code))
		})
	}

	trayMenu.More.CheckUpdate = addSubMenuItemT(moreMenu, "tray.more.options.check_update")
	trayMenu.More.CheckUpdate.Click(func() {
		disableMenuItem(trayMenu.More.CheckUpdate)
		go func() {
			if checkAppUpdate(setCheckUpdateProgress) {
				// 新版本已安装并启动，退出当前实例完成交接
				systray.Quit()
				return
			}
			setCheckUpdateStatus("")
			enableMenuItem(trayMenu.More.CheckUpdate)
		}()
	})

	addSubMenuItemT(moreMenu, "tray.more.options.about").Click(func() {
		go func() {
			versionInfo := getCoreVersionInfo()
			coreVersionText, _ := versionInfo.displayed()
			if versionInfo.pendingUpdate() {
				// 运行版本与磁盘文件不一致时把两者都列出来，避免误以为已在跑新版本
				coreVersionText = fmt.Sprintf("%s → %s", versionInfo.RunningVersion, versionInfo.FileVersion)
			}
			about := I.TranSys("msg.info.about", map[string]any{
				"Name":        AppName,
				"Description": "Wrapper for Mihomo written in Golang.",
				"Version":     version,
				"CoreVersion": coreVersionText,
				"WorkDir":     workDir,
				"DataDir":     dataDir,
				"BuildHash":   build,
				"GoVersion":   runtime.Version(),
			})
			messageBoxAlert(AppName, about)
		}()
	})

	// 分割线
	systray.AddSeparator()

	addMenuItemT("tray.exit").Click(func() { systray.Quit() })

	updateTrayMenu(getAppConfig())

	// 托盘点击事件处理函数（仅 Windows/macOS 支持）
	var trayClickFn = func(menu systray.IMenu) {
		if menu == nil {
			return
		}
		refreshTrayRuntime()
		if err := menu.ShowMenu(); err != nil {
			log.Println("Failed to show menu:", err)
		}
	}
	if trayClickSupported() {
		// 左键/右键点击托盘时刷新并显示菜单
		systray.SetOnClick(trayClickFn)
		systray.SetOnRClick(trayClickFn)
	} else {
		// Linux 的 StatusNotifierItem 宿主会自行读取并弹出 DBus 菜单，
		// 库的右键回调在 Linux 上是空实现，左键回调传入的 IMenu 为 nil。
		// 菜单内容改由核心状态变化事件驱动刷新。
	}
	trayRuntimeReady.Store(true)
	refreshTrayRuntime()
	go trayRuntimeWorker()
}

// refreshTrayRuntime 刷新托盘里随核心状态变化的动态内容：
// 核心版本、核心运行状态、外部控制面板菜单的可见性。
// 取核心版本/运行状态可能阻塞，先在锁外算好，锁内只做菜单写操作。
func refreshTrayRuntime() {
	versionInfo := getCoreVersionInfo()
	coreTitle := versionInfo.title()
	// 核心运行状态合并到「重启核心」菜单项标题，用「·」与带方括号的配置选择项区分
	statusText := I.TranSys("tray.core_status.stopped", nil)
	if versionInfo.Running {
		statusText = I.TranSys("tray.core_status.running", nil)
	}
	restartTitle := fmt.Sprintf("%s · %s", I.TranSys("tray.restart_core", nil), statusText)
	if versionInfo.pendingUpdate() {
		restartTitle = I.TranSys("tray.restart_core_pending", map[string]any{"Title": restartTitle})
	}
	dashCfg := getCoreConfig()
	dashVisible := dashCfg.ApiEnabled
	localVisible := dashCfg.ApiEnabled && dashCfg.ExternalUiAddr != ""

	trayMenuMutex.Lock()
	defer trayMenuMutex.Unlock()

	st := &trayRuntimeState
	if !st.initialized || st.coreTitle != coreTitle {
		trayMenu.Core.SetTitle(coreTitle)
		st.coreTitle = coreTitle
	}
	if !st.initialized || st.restartTitle != restartTitle {
		trayMenu.RestartCore.SetTitle(restartTitle)
		st.restartTitle = restartTitle
	}
	if !st.initialized || st.dashVisible != dashVisible {
		if dashVisible {
			trayMenu.Dashboard.Menu.Show()
		} else {
			trayMenu.Dashboard.Menu.Hide()
		}
		st.dashVisible = dashVisible
	}
	if !st.initialized || st.localVisible != localVisible {
		if localVisible {
			trayMenu.Dashboard.Local.Show()
		} else {
			trayMenu.Dashboard.Local.Hide()
		}
		st.localVisible = localVisible
	}
	st.initialized = true
}

// notifyTrayRuntimeChanged 在核心状态/配置变化后请求刷新托盘动态内容。
// 由核心启动、停止、异常退出和菜单配置更新路径调用；托盘尚未就绪时忽略。
// 只投递一个非阻塞信号，实际刷新由 trayRuntimeWorker 串行执行，
// 避免多次快速变化产生乱序的菜单写入。
func notifyTrayRuntimeChanged() {
	if !trayRuntimeReady.Load() || appExiting.Load() {
		return
	}
	select {
	case trayRefreshCh <- struct{}{}:
	default:
	}
}

// trayRuntimeWorker 串行处理 core.go 发来的刷新请求。
func trayRuntimeWorker() {
	for range trayRefreshCh {
		if appExiting.Load() {
			return
		}
		refreshTrayRuntime()
	}
}

func onExit() {
	// 退出程序后的处理操作
	// 先置位，让在途的订阅刷新让路，避免与下面的清理交错操作同一个核心进程
	appExiting.Store(true)
	// 经 coreMutex 与 restartCore 串行：直接 stopCore 会与在途重启交错，
	// 把刚被拉起的核心留在后台
	shutdownCore()
	// 清理只读预览临时文件；仍被编辑器占用的文件删不掉，留到下次启动清理
	cleanupPreviewFiles()
	// 不调用 os.Exit：让 systray.Run 自然返回，main 函数 return 后 defer 才能执行（关日志文件、释放单实例锁）
}

// 以下三个包装在托盘菜单锁内读写单项状态。
// 托盘回调与配置变更会碰同一批菜单项，直接调 systray 的 Disable/Enable/Checked
// 会绕过 updateTrayMenu 持有的那把锁，既可能互相覆盖，也是数据竞争
func disableMenuItem(item *systray.MenuItem) {
	trayMenuMutex.Lock()
	defer trayMenuMutex.Unlock()
	item.Disable()
}

func enableMenuItem(item *systray.MenuItem) {
	trayMenuMutex.Lock()
	defer trayMenuMutex.Unlock()
	item.Enable()
}

func checkedMenuItem(item *systray.MenuItem) bool {
	trayMenuMutex.Lock()
	defer trayMenuMutex.Unlock()
	return item.Checked()
}

// setCheckUpdateStatus 更新「检查更新」菜单项与托盘提示的状态文本；空串恢复默认标题。
func setCheckUpdateStatus(status string) {
	trayMenuMutex.Lock()
	defer trayMenuMutex.Unlock()
	trayUpdateStatus = status
	applyCheckUpdateTitleLocked()
	if status == "" {
		systray.SetTooltip(AppName)
	} else {
		systray.SetTooltip(fmt.Sprintf("%s · %s", AppName, status))
	}
}

// applyCheckUpdateTitleLocked 恢复/保持「检查更新」项标题；调用方必须持有 trayMenuMutex。
func applyCheckUpdateTitleLocked() {
	if trayMenu.More.CheckUpdate == nil {
		return
	}
	if trayUpdateStatus == "" {
		trayMenu.More.CheckUpdate.SetTitle(I.TranSys("tray.more.options.check_update", nil))
		return
	}
	trayMenu.More.CheckUpdate.SetTitle(trayUpdateStatus)
}

// setCheckUpdateProgress 展示下载进度：菜单项与托盘提示显示百分比与已下载/总量。
func setCheckUpdateProgress(downloaded, total int64) {
	_, status := updateProgressText(downloaded, total)
	setCheckUpdateStatus(status)
}

// formatByteSize 把字节数格式化为易读的 KB/MB/GB 文本。
func formatByteSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	value := float64(n)
	for _, unit := range []string{"KB", "MB", "GB"} {
		value /= 1024
		if value < 1024 || unit == "GB" {
			return fmt.Sprintf("%.1f %s", value, unit)
		}
	}
	return fmt.Sprintf("%d B", n)
}

func updateTrayMenu(appConfig *AppConfig) {
	// 锁只护菜单状态，不涉及任何 I/O：调用方可能正持着 appConfigMutex，
	// 在这里做慢操作会把整条配置链路一起拖住
	trayMenuMutex.Lock()
	// 先解锁再投递刷新请求（defer 后进先出），锁内只改菜单状态
	defer notifyTrayRuntimeChanged()
	defer trayMenuMutex.Unlock()

	st := &trayRuntimeState
	// 语言切换后重新翻译所有已登记的静态菜单项；
	// 代理模式/运行模式/订阅/核心版本等动态标题由下方逻辑与 refreshTrayRuntime 刷新
	if st.language != "" && st.language != appConfig.Language {
		for _, it := range localizedTrayItems {
			it.item.SetTitle(I.TranSys(it.id, nil))
		}
		// 语言切换会重置所有静态标题，正在下载的进度文本需要重新覆盖回去
		applyCheckUpdateTitleLocked()
	}
	st.language = appConfig.Language

	trayMenu.ProxyMode.Menu.SetTitle(fmt.Sprintf(
		"%s [%s]",
		I.TranSys("tray.proxy_mode.title", nil),
		I.TranSys(fmt.Sprintf("tray.proxy_mode.options.%s", appConfig.ProxyMode), nil),
	))

	trayMenu.RunMode.Menu.SetTitle(fmt.Sprintf(
		"%s [%s]",
		I.TranSys("tray.run_mode.title", nil),
		I.TranSys(fmt.Sprintf("tray.run_mode.options.%s", appConfig.CoreRunMode), nil),
	))

	// 更改托盘代理模式选项
	trayMenu.ProxyMode.Close.Uncheck()
	trayMenu.ProxyMode.System.Uncheck()
	trayMenu.ProxyMode.Tun.Uncheck()
	switch appConfig.ProxyMode {
	case ProxyModeClose:
		trayMenu.ProxyMode.Close.Check()
	case ProxyModeSystem:
		trayMenu.ProxyMode.System.Check()
	case ProxyModeTun:
		trayMenu.ProxyMode.Tun.Check()
	}

	// 托盘图标随代理模式切换：关闭-原图，系统代理-蓝角标，TUN-琥珀角标
	applyTrayIconLocked(appConfig.ProxyMode, false)

	// 更改托盘运行模式选项
	trayMenu.RunMode.Rule.Uncheck()
	trayMenu.RunMode.Global.Uncheck()
	trayMenu.RunMode.Direct.Uncheck()
	switch appConfig.CoreRunMode {
	case CoreRunModeRule:
		trayMenu.RunMode.Rule.Check()
	case CoreRunModeGlobal:
		trayMenu.RunMode.Global.Check()
	case CoreRunModeDirect:
		trayMenu.RunMode.Direct.Check()
	}

	if appConfig.AutoStart {
		trayMenu.More.AutoStart.Check()
	} else {
		trayMenu.More.AutoStart.Uncheck()
	}

	if appConfig.CoreLogEnabled {
		trayMenu.More.CoreLog.Check()
	} else {
		trayMenu.More.CoreLog.Uncheck()
	}

	// 语言选项单选：自动检测或具体语言
	trayMenu.Language.Auto.Uncheck()
	for _, item := range trayMenu.Language.Items {
		item.Uncheck()
	}
	if appConfig.Language != LanguageAuto {
		if item, ok := trayMenu.Language.Items[appConfig.Language]; ok {
			item.Check()
		} else {
			trayMenu.Language.Auto.Check()
		}
	} else {
		trayMenu.Language.Auto.Check()
	}

	syncSubscriptionMenu(appConfig)
}

// syncSubscriptionMenu 让订阅菜单与配置保持一致。
// 菜单项按名称复用已创建的实例（systray 的 Hide/Show 在 Windows 上就是 RemoveMenu/InsertMenuItem），
// 只对失效项 Hide、对新项 Add，不整表重建，避免丢失菜单状态
func syncSubscriptionMenu(appConfig *AppConfig) {
	// 名称 → 已有菜单项，用于复用
	existing := make(map[string]*systray.MenuItem, len(trayMenu.Subscription.Items))
	for i, name := range trayMenu.Subscription.Names {
		existing[name] = trayMenu.Subscription.Items[i]
	}

	var items []*systray.MenuItem
	var names []string
	activeName := ""
	if active := enabledSubscription(appConfig); active != nil {
		activeName = active.Name
	}

	// 订阅启用时 config.yaml 由订阅维护，入口改为只读查看
	if activeName == "" {
		trayMenu.Config.EditConfig.SetTitle(I.TranSys("tray.edit_config", nil))
	} else {
		trayMenu.Config.EditConfig.SetTitle(I.TranSys("tray.view_config", nil))
	}

	for _, sub := range appConfig.Subscriptions {
		item, ok := existing[sub.Name]
		if !ok {
			// 新出现的订阅：创建并绑定点击事件
			name := sub.Name
			item = trayMenu.Subscription.Menu.AddSubMenuItemCheckbox(name, "", false)
			item.Click(func() {
				go changeAppConfig(WithEnabledSubscription(name))
			})
		}
		item.Show()
		if sub.Name == activeName {
			item.Check()
		} else {
			item.Uncheck()
		}
		items = append(items, item)
		names = append(names, sub.Name)
	}

	// 配置里已删除的订阅：隐藏即可。
	// 不改写 Click：systray 在消息泵里读取 item.click 时并不持本程序的锁，
	// 中途替换回调本身就是一个数据竞争。窗口期的误点由 WithEnabledSubscription
	// 兜底——名称已不在配置里时它不会写入任何启用态
	kept := make(map[string]struct{}, len(names))
	for _, name := range names {
		kept[name] = struct{}{}
	}
	for i, name := range trayMenu.Subscription.Names {
		if _, alive := kept[name]; alive {
			continue
		}
		trayMenu.Subscription.Items[i].Hide()
	}

	if activeName == "" {
		trayMenu.Subscription.None.Check()
	} else {
		trayMenu.Subscription.None.Uncheck()
	}

	trayMenu.Subscription.Items = items
	trayMenu.Subscription.Names = names

	// 用户没有配置任何订阅时，整个订阅子菜单隐藏：
	// 里面只剩一个"不使用订阅"毫无意义。这样不订阅的用户看到的菜单与加入本功能前完全一致。
	// 子项随菜单一并隐藏（Hide 在 Windows 上是 RemoveMenu），无需单独处理
	if len(appConfig.Subscriptions) == 0 {
		trayMenu.Subscription.Menu.Hide()
		return
	}
	trayMenu.Subscription.Menu.Show()

	// 标题带上当前启用的订阅名；有订阅但都未启用时显示「未启用」
	if activeName == "" {
		trayMenu.Subscription.Menu.SetTitle(fmt.Sprintf(
			"%s [%s]",
			I.TranSys("tray.subscription.title", nil),
			I.TranSys("tray.subscription.none_active", nil),
		))
		// 「更新订阅」此时无事可做，置灰表示暂不可用
		trayMenu.Subscription.Update.Disable()
	} else {
		trayMenu.Subscription.Menu.SetTitle(fmt.Sprintf("%s [%s]", I.TranSys("tray.subscription.title", nil), activeName))
		// 下载进行中不回写该项状态：点击处理已经同步 Disable 过，这里若按配置 Enable
		// 就会把置灰撤销掉，用户再点一次便排进第二次下载（先卡在 subscriptionMutex 上，
		// 上一次结束后又完整跑一遍，还可能再重启一次核心）。
		// 也不能在这里强制 Disable：下载结束时没有任何地方会来恢复，项会永久失效
		if !traySubscriptionRefreshing.Load() {
			trayMenu.Subscription.Update.Enable()
		}
	}
}
