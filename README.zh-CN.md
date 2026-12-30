# Gohomo

<img src="./static/logo.png" width="128" alt="logo">

**一个使用 [Go](https://go.dev) 编写的 Mihomo 封装托盘工具，支持 Windows 与 Linux。**

---

<img src="./docs/screenshot.png" width="320" alt="screenshot">

---

## 🚀 使用方法

从 [Releases](https://github.com/junlongzzz/gohomo/releases/latest) 下载对应平台的压缩包并解压到任意目录。程序数据都保存在程序同级的 `data/` 目录中，移动程序时连同 `data/` 一起移动即可。

### 1. 准备 Mihomo 核心

下载 [Mihomo](https://github.com/MetaCubeX/mihomo/releases) 可执行文件，放入程序同级的 `data/` 目录（不存在会自动创建）：

- **Windows**：放 `mihomo*.exe`（如 `data/mihomo-windows-amd64.exe`）。
- **Linux**：放 `mihomo*`，并确保有执行权限：`chmod +x data/mihomo`。

程序启动时若没找到核心，会提示你前往下载。程序只取 `data/` 目录下文件名以 `mihomo` 开头的第一个可执行文件。

### 2. 启动程序

- **Windows**：双击 `gohomo.exe`，程序在系统托盘启动。
- **Linux**：在解压目录直接运行 `./gohomo`。可选执行 `./install-linux.sh` 将程序添加到应用菜单；`./uninstall-linux.sh` 用于移除菜单项和开机自启动入口（不会删除程序目录与 `data/`）。

### 3. 配置核心

核心配置 `data/config.yaml` 有两种来源，任选其一：

- **订阅（推荐）** —— 在托盘的 **订阅** 菜单中选择，或直接编辑 `data/gohomo.yaml` 里的 `subscriptions`。
  详见 [订阅配置](./docs/subscription.md)。
- **手工维护** —— 自行放置 `data/config.yaml`。不存在时程序会生成一份可运行的最小配置，之后可用托盘的 **编辑核心配置** 打开修改。

需要长期保留的自定义调整请写在 `data/config.override.yaml`，详见 [覆写规则](./docs/core-override.md)。

常用数据文件：

| 路径 | 说明 |
|---|---|
| `data/gohomo.yaml` | 程序设置（可用托盘的 **程序设置** 打开） |
| `data/config.yaml` | 核心配置（订阅产物或手工配置） |
| `data/config.override.yaml` | 核心配置覆写 |
| `data/logs/` | 程序日志 |
| `data/tmp/` | 临时文件 |

### 托盘图标

托盘图标右下角的角标随代理模式变化：

| 关闭 | 系统代理 | TUN 模式 |
|:---:|:---:|:---:|
| <img src="./static/icon-close.png" width="48" alt="关闭"> | <img src="./static/icon-system.png" width="48" alt="系统代理"> | <img src="./static/icon-tun.png" width="48" alt="TUN 模式"> |
| 原图，无角标 | 蓝色角标 | 琥珀色角标 |

---

## ⚙️ 程序设置

程序设置位于 `data/gohomo.yaml`，可用托盘的 **程序设置** 打开。最后一列标注了该项是否能在托盘菜单里直接改。

| 配置项                | 类型            | 说明                                                               | 默认值       | 托盘可改   |
|--------------------|---------------|------------------------------------------------------------------|-----------|--------|
| `subscriptions`    | array(map)    | 订阅列表，用于自动获取核心配置，详见 [订阅配置](./docs/subscription.md)                | `[]`      | 切换启用 |
| `auto-start`       | bool          | 是否开机自动启动程序                                                       | `false`   | 是    |
| `proxy-by-pass`    | array(string) | 不走代理（直连）的地址列表，仅在系统代理模式下生效                                        | 常见私有 IP 段 | 否    |
| `proxy-mode`       | string        | 代理模式：`close` 关闭、`system` 系统代理、`tun` TUN 模式（需管理员权限）                 | `system`  | 是    |
| `core-log-enabled` | bool          | 是否将核心的运行日志写入文件                                                   | `false`   | 是    |
| `core-run-mode`    | string        | 核心运行模式：`rule` 规则、`global` 全局、`direct` 直连                           | `rule`    | 是    |
| `language`         | string        | 界面语言：`auto` 跟随系统、`zh` 简体中文、`en` English                           | `auto`    | 是    |

程序设置的改动立即生效。界面语言可在托盘的 **更多 → 语言** 中切换。核心配置文件的改动需要点一次 **重启核心**。

核心覆写统一写在独立的 `data/config.override.yaml` 中：可直接粘贴 Mihomo 配置原文，无需缩进，保存后自动重启核心。可用托盘的 **编辑配置覆写** 打开，详见 [覆写规则](./docs/core-override.md)。旧版本写在 `gohomo.yaml` 中的 `core-override` 会在启动时自动迁移到该文件。

## ⚠️ 注意事项

- **TUN 模式**：
  - Windows 需要以管理员身份运行程序，从托盘切换到 TUN 时会提示并通过 UAC 重启自身；
  - Linux 会通过 `pkexec` 弹窗只给核心文件授予 `CAP_NET_ADMIN, CAP_NET_RAW` 能力，无需以 root 运行整个程序；没有 `pkexec` 时按提示手动执行 `sudo setcap cap_net_admin,cap_net_raw+ep data/<核心文件>`。
- 启用订阅后，`data/config.yaml` 由订阅自动维护，手工修改会在下次更新时被覆盖。需要长期保留的调整请用
  `data/config.override.yaml`，打开该文件时程序也会先提示。详见 [订阅配置](./docs/subscription.md)。
- 程序是单实例的，重复启动会提示已有实例在运行。

---

Back to [README](./README.md)
