# Gohomo

<img src="./logo.png" width="128" alt="logo">

**一个使用 [Go](https://go.dev) 编写的 Mihomo 封装托盘工具，支持 Windows 与 Linux。**

---

<img src="./docs/screenshot.png" width="320" alt="screenshot">

---

## 🚀 使用方法

1. 从 [Releases](https://github.com/junlongzzz/gohomo/releases/latest) 下载并解压。

2. 下载 [Mihomo](https://github.com/MetaCubeX/mihomo/releases) 可执行文件，放入 `gohomo.exe` 同级的 `data`
   目录（目录不存在会自动创建）。程序启动时若没找到核心，会提示你前往下载。

3. 运行 `gohomo.exe`，程序在系统托盘启动。

核心配置文件有两种来源，任选其一：

- **订阅（推荐）** —— 在托盘的 **订阅** 菜单中选择，或直接编辑 `data/gohomo.yaml` 里的 `subscriptions`。
  详见 [订阅配置](./docs/subscription.md)。
- **手工维护** —— 自行放置 `data/config.yaml`。不存在时程序会生成一份可运行的最小配置，之后可用托盘的 **编辑核心配置** 打开修改。

托盘图标颜色随代理模式变化：

| 关闭 | 系统代理 | TUN 模式 |
|:---:|:---:|:---:|
| <img src="./static/icon-close.png" width="48" alt="关闭"> | <img src="./static/icon-system.png" width="48" alt="系统代理"> | <img src="./static/icon-tun.png" width="48" alt="TUN 模式"> |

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

- **TUN 模式** 需要以管理员身份运行程序。
- 启用订阅后，`data/config.yaml` 由订阅自动维护，手工修改会在下次更新时被覆盖。需要长期保留的调整请用
  `data/config.override.yaml`，打开该文件时程序也会先提示。详见 [订阅配置](./docs/subscription.md)。

---

Back to [README](./README.md)
