package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/energye/systray"
	"golang.org/x/sys/windows"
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
	EditConfig  *systray.MenuItem // 编辑核心配置；订阅启用时先提示再打开

	Dashboard struct {
		Menu  *systray.MenuItem
		Local *systray.MenuItem
	}

	More struct {
		AutoStart   *systray.MenuItem
		CoreLog     *systray.MenuItem
		CheckUpdate *systray.MenuItem
	}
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
)

// 初始化系统托盘
func initSystray() {
	// 监听应用配置变化，放在此处是避免在初始化核心时就触发配置变化
	watchAppConfig()
	systray.Run(onReady, onExit)
}

func onReady() {
	sendNotification(I.TranSys("tray.start_message", nil))

	if trayIcon != nil {
		systray.SetIcon(trayIcon)
	}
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
	trayMenu.ProxyMode.Close = trayMenu.ProxyMode.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.proxy_mode.options.close", nil), "", false)
	trayMenu.ProxyMode.System = trayMenu.ProxyMode.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.proxy_mode.options.system", nil), "", false)
	trayMenu.ProxyMode.Tun = trayMenu.ProxyMode.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.proxy_mode.options.tun", nil), "", false)
	trayMenu.ProxyMode.Close.Click(func() {
		go changeAppConfig(WithProxyMode(ProxyModeClose))
	})
	trayMenu.ProxyMode.System.Click(func() {
		go changeAppConfig(WithProxyMode(ProxyModeSystem))
	})
	trayMenu.ProxyMode.Tun.Click(func() {
		// 切 TUN 前先拦截没有管理员权限的情况
		if !isRunAsAdmin() {
			go messageBoxAlert(AppName, I.TranSys("msg.error.core.config.tun_without_admin", nil))
			return
		}
		go changeAppConfig(WithProxyMode(ProxyModeTun))
	})

	trayMenu.RunMode.Menu = systray.AddMenuItem(I.TranSys("tray.run_mode.title", nil), "")
	trayMenu.RunMode.Rule = trayMenu.RunMode.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.run_mode.options.rule", nil), "", false)
	trayMenu.RunMode.Global = trayMenu.RunMode.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.run_mode.options.global", nil), "", false)
	trayMenu.RunMode.Direct = trayMenu.RunMode.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.run_mode.options.direct", nil), "", false)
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

	trayMenu.EditConfig = systray.AddMenuItem(I.TranSys("tray.edit_config", nil), "")
	trayMenu.EditConfig.Click(func() {
		// 必须异步：本回调由 systray 在 runtime.LockOSThread 的消息泵 goroutine 上
		// 同步调用，而 currentCoreConfigPath 要取 appConfigMutex —— 该锁在核心重启
		// 期间被持有时长达秒级。在 UI 线程上等锁会冻住消息泵，托盘与菜单一起卡死
		go func() {
			// 订阅启用时该文件由订阅维护，手工修改会在下次更新时被覆盖。
			// 不置灰（用户仍可能想查看当前内容），改为打开前提示一次
			if name := activeSubscriptionName(); name != "" {
				if !messageBoxConfirm(AppName, I.TranSys("msg.subscription.edit_warning", map[string]any{"Name": name})) {
					return
				}
			}
			_ = shellOpen(currentCoreConfigPath())
		}()
	})

	// 订阅子菜单：订阅相关的操作与选择全部收在此处，根菜单不再出现孤立的订阅项。
	// 顺序即创建顺序：更新订阅（动作）置顶、不使用订阅、随后是按配置动态伸缩的订阅列表。
	// 标题在 updateTrayMenu 中补上当前启用的订阅名（与代理模式 / 运行模式一致）
	trayMenu.Subscription.Menu = systray.AddMenuItem(I.TranSys("tray.subscription.title", nil), "")
	trayMenu.Subscription.Update = trayMenu.Subscription.Menu.AddSubMenuItem(I.TranSys("tray.subscription.update", nil), "")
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
	trayMenu.Subscription.None = trayMenu.Subscription.Menu.AddSubMenuItemCheckbox(I.TranSys("tray.subscription.none", nil), "", false)
	trayMenu.Subscription.None.Click(func() {
		go changeAppConfig(WithEnabledSubscription(""))
	})

	trayMenu.Dashboard.Menu = systray.AddMenuItem(I.TranSys("tray.core_dashboard.title", nil), "")
	trayMenu.Dashboard.Local = trayMenu.Dashboard.Menu.AddSubMenuItem(I.TranSys("tray.core_dashboard.options.local_ui", nil), "")
	trayMenu.Dashboard.Local.Click(func() {
		_ = shellOpen(getCoreConfig().ExternalUiAddr)
	})
	trayMenu.Dashboard.Menu.AddSubMenuItem(I.TranSys("tray.core_dashboard.options.official_ui", nil), "").Click(func() {
		_ = shellOpen(getCoreConfig().OfficialUiAddr)
	})
	trayMenu.Dashboard.Menu.AddSubMenuItem(I.TranSys("tray.core_dashboard.options.yacd_ui", nil), "").Click(func() {
		_ = shellOpen(getCoreConfig().YACDUiAddr)
	})
	trayMenu.Dashboard.Menu.AddSubMenuItem(I.TranSys("tray.core_dashboard.options.zash_ui", nil), "").Click(func() {
		_ = shellOpen(getCoreConfig().ZashBoardUiAddr)
	})

	// 分割线
	systray.AddSeparator()

	systray.AddMenuItem(I.TranSys("tray.app_config", nil), "").Click(func() {
		// 打开配置文件
		_ = shellOpen(appConfigPath)
	})

	openMenu := systray.AddMenuItem(I.TranSys("tray.open.title", nil), "")
	// 打开本地工作目录
	openMenu.AddSubMenuItem(I.TranSys("tray.open.options.work_dir", nil), "").Click(func() {
		_ = shellOpen(workDir)
	})

	var openShellFn = func(shell string) {
		cmd := exec.Command(shell)
		cmd.Dir = workDir
		cmd.Env = os.Environ()
		cmd.SysProcAttr = &windows.SysProcAttr{
			CreationFlags: windows.CREATE_NEW_CONSOLE | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_NEW_PROCESS_GROUP,
		}
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			go messageBoxAlert(AppName, fmt.Sprintf("Failed to start %s: %v", shell, err))
		}
	}
	// 打开powershell
	openMenu.AddSubMenuItem(I.TranSys("tray.open.options.powershell", nil), "").Click(func() {
		ps := "pwsh.exe"
		// 先判断 pwsh.exe 是否在环境变量内存在
		if _, err := exec.LookPath(ps); err != nil {
			// 不存在使用系统默认的 PowerShell
			ps = "powershell.exe"
		}
		openShellFn(ps)
	})
	// 打开命令行
	openMenu.AddSubMenuItem(I.TranSys("tray.open.options.cmd", nil), "").Click(func() {
		openShellFn("cmd.exe")
	})

	moreMenu := systray.AddMenuItem(I.TranSys("tray.more.title", nil), "")

	trayMenu.More.AutoStart = moreMenu.AddSubMenuItemCheckbox(I.TranSys("tray.more.options.auto_start", nil), "", false)
	trayMenu.More.AutoStart.Click(func() {
		go changeAppConfig(WithAutoStart(!checkedMenuItem(trayMenu.More.AutoStart)))
	})

	trayMenu.More.CoreLog = moreMenu.AddSubMenuItemCheckbox(I.TranSys("tray.more.options.core_log", nil), "", false)
	trayMenu.More.CoreLog.Click(func() {
		go changeAppConfig(WithCoreLogEnabled(!checkedMenuItem(trayMenu.More.CoreLog)))
	})

	trayMenu.More.CheckUpdate = moreMenu.AddSubMenuItem(I.TranSys("tray.more.options.check_update", nil), "")
	trayMenu.More.CheckUpdate.Click(func() {
		disableMenuItem(trayMenu.More.CheckUpdate)
		go func() {
			defer enableMenuItem(trayMenu.More.CheckUpdate)
			checkAppUpdate()
		}()
	})

	moreMenu.AddSubMenuItem(I.TranSys("tray.more.options.about", nil), "").Click(func() {
		about := I.TranSys("msg.info.about", map[string]any{
			"Name":        AppName,
			"Description": "Wrapper for Mihomo written in Golang.",
			"Version":     version,
			"CoreVersion": getCoreVersion(),
			"WorkDir":     workDir,
			"DataDir":     dataDir,
			"BuildHash":   build,
			"GoVersion":   runtime.Version(),
		})
		go messageBoxAlert(AppName, about)
	})

	// 分割线
	systray.AddSeparator()

	systray.AddMenuItem(I.TranSys("tray.exit", nil), "").Click(func() { systray.Quit() })

	updateTrayMenu(getAppConfig())

	// 托盘点击事件处理函数
	var trayClickFn = func(menu systray.IMenu) {
		if menu == nil {
			return
		}

		// 取核心版本 / 运行状态 / 面板地址都可能阻塞（前者要 fork 核心，后者要枚举进程），
		// 一律在锁外算好，锁内只做菜单写操作
		coreTitle := fmt.Sprintf("%s %s", CoreShowName, getCoreVersion())
		var statusText string
		if isCoreRunning() {
			statusText = I.TranSys("tray.core_status.running", nil)
		} else {
			statusText = I.TranSys("tray.core_status.stopped", nil)
		}
		restartTitle := fmt.Sprintf("%s [%s]", I.TranSys("tray.restart_core", nil), statusText)
		dashCfg := getCoreConfig()

		// 菜单状态更新与 updateTrayMenu 共用同一把锁；ShowMenu 必须在锁外调用，
		// 它会阻塞到菜单关闭，持锁会连带卡住所有配置变更路径
		func() {
			trayMenuMutex.Lock()
			defer trayMenuMutex.Unlock()

			trayMenu.Core.SetTitle(coreTitle)
			trayMenu.RestartCore.SetTitle(restartTitle)

			// 判断是否展示外部控制面板菜单项
			if dashCfg.ApiEnabled {
				trayMenu.Dashboard.Menu.Show()
				// 判断是否展示本地控制面板菜单项
				if dashCfg.ExternalUiAddr != "" {
					trayMenu.Dashboard.Local.Show()
				} else {
					trayMenu.Dashboard.Local.Hide()
				}
			} else {
				trayMenu.Dashboard.Menu.Hide()
			}
		}()

		if err := menu.ShowMenu(); err != nil {
			log.Println("Failed to show menu:", err)
		}
	}
	// 左键点击托盘时显示菜单
	systray.SetOnClick(trayClickFn)
	// 右键点击托盘
	systray.SetOnRClick(trayClickFn)
}

func onExit() {
	// 退出程序后的处理操作
	// 先置位，让在途的订阅刷新让路，避免与下面的清理交错操作同一个核心进程
	appExiting.Store(true)
	// 经 coreMutex 与 restartCore 串行：直接 stopCore 会与在途重启交错，
	// 把刚被拉起的核心留在后台
	shutdownCore()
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

func updateTrayMenu(appConfig *AppConfig) {
	// 锁只护菜单状态，不涉及任何 I/O：调用方可能正持着 appConfigMutex，
	// 在这里做慢操作会把整条配置链路一起拖住
	trayMenuMutex.Lock()
	defer trayMenuMutex.Unlock()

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

	// 标题带上当前启用的订阅名，未启用时不加后缀
	if activeName == "" {
		trayMenu.Subscription.Menu.SetTitle(I.TranSys("tray.subscription.title", nil))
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
