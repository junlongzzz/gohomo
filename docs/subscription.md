## 📡 订阅配置

本软件支持从**在线订阅地址**或**本地配置文件**获取核心配置，免去手动创建、维护 `config.yaml` 的麻烦。

订阅源在 `data/gohomo.yaml` 的 `subscriptions` 字段中配置，可通过托盘的 **程序设置** 打开该文件。

```yaml
subscriptions:
  - name: 远程配置                       # 显示名称，用于托盘菜单
    url: https://example.com/api/v1/client/subscribe?token=xxx
    enabled: true                        # 是否启用
    headers:                             # 自定义请求头（可选，仅对远程地址有效）
      User-Agent: gohomo/v1.0.0
  - name: 本地配置
    file: my-config.yaml                 # 相对路径基于 data 目录
    enabled: false
  - name: 绝对路径
    file: D:/configs/mihomo.yaml
    enabled: false
```

| 字段        | 类型                | 说明                                           |
|-----------|-------------------|----------------------------------------------|
| `name`    | string            | 显示名称，仅用于托盘菜单；留空时自动编号                         |
| `url`     | string            | 远程订阅地址；与 `file` **二选一**                        |
| `file`    | string            | 本地配置文件路径；与 `url` **二选一**，相对路径基于 `data` 目录      |
| `enabled` | bool              | 是否启用；**全局最多一个订阅为 `true`**，多项启用时只保留第一个         |
| `headers` | map(string→string) | 自定义 HTTP 请求头，如 `User-Agent`；仅对远程地址有效            |

- **同时只启用一个订阅**，启用项决定核心配置的来源。
- 托盘的 **订阅** → **不使用订阅** 可停用订阅，核心配置来源回退为手工维护的 `data/config.yaml`。
- `url` 与 `file` 同时填写时以 `url` 为准；两者都为空、或与已有项重名的条目会被忽略。

### 📁 本地文件源

`file` 指向任意可读的 YAML 配置文件。文件**不会**被核心直接读取，而是复制一份到 `data/config.yaml`，原文件可以继续保留和编辑，下次「更新订阅」时再同步过来。

- **绝对路径**原样使用：`D:/configs/mihomo.yaml`、`\\server\share\cfg.yaml` 均可
- **相对路径**基于 `data` 目录：`my-config.yaml` → `data/my-config.yaml`
- 不能指向 `data/config.yaml` 自身，否则「更新订阅」只会把上次写好的结果当成输入

### 🔄 更新时机

1. **程序启动时** —— 已有本地配置则先用它启动核心，随后在后台刷新；首次使用（本地还没有配置）时会先拉取再启动核心。
2. **手动触发** —— 托盘的 **订阅** → **更新订阅**。

更新后核心会自动重启以应用新配置；若内容与本地完全一致，则跳过重启。

订阅内容无法作为核心配置使用时（例如缺少 `mixed-port` / `port`），本次更新会被拒绝，原有的 `data/config.yaml` 保持不变。

### 🧩 内容格式

远程与本地内容都支持两种形式：

- **明文 Mihomo YAML 配置**（直接可用）
- **Base64 编码的 Mihomo YAML 配置** —— 程序会自动解码

> 解码后**不是** Mihomo 配置格式的订阅（例如返回 `ss://` / `vmess://` 等分享链接列表的 v2ray/xray 订阅）不受支持，程序会给出提示。请改用机场提供的 **Mihomo 订阅链接**，多数机场在订阅地址后追加 `&flag=clash` 即可（该参数名由机场定义，需照写）。

### 💾 文件与备份

- 订阅内容写入 `data/config.yaml`（核心实际读取的配置文件），订阅启用时会**覆盖**该文件。
- 程序不做备份：「不使用订阅」只是停止接管，文件里当前是什么就继续用什么，不会还原、也不会删除。
- 因此**订阅启用期间不要手工编辑 `data/config.yaml`**，它会在下次更新时被覆盖。需要个性化调整请使用独立的
  `data/config.override.yaml`（可直接粘贴配置原文），覆写会在订阅内容之上生效，详见 [覆写规则](./core-override.md)。
- 订阅启用期间，托盘的 **查看核心配置** 会打开只读副本 `data/tmp/config.preview.yaml`，不会修改原文件（退出或下次查看时清理）；需要个性化调整请使用 **编辑配置覆写**。

Back to [README](../README.zh-CN.md)
