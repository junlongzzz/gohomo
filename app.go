package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gen2brain/beeep"
	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"
)

// AppConfig 应用配置。字段顺序决定写入 yaml 文件时的顺序：
// $schema 作为文档元信息置顶，subscriptions 紧随其后（最常编辑，放最前便于查找），
// 其余按功能分组排列
type AppConfig struct {
	Schema         string               `yaml:"$schema" mapstructure:"$schema"`                   // 配置文件模板
	Subscriptions  []SubscriptionConfig `yaml:"subscriptions" mapstructure:"subscriptions"`       // 订阅列表，最多启用一个
	AutoStart      bool                 `yaml:"auto-start" mapstructure:"auto-start"`             // 是否开机自动启动
	ProxyByPass    []string             `yaml:"proxy-by-pass" mapstructure:"proxy-by-pass"`       // 代理白名单地址
	ProxyMode      string               `yaml:"proxy-mode" mapstructure:"proxy-mode"`             // 代理模式 close-关闭 system-系统 tun-tun(需要管理员权限运行)
	CoreLogEnabled bool                 `yaml:"core-log-enabled" mapstructure:"core-log-enabled"` // 是否启用记录核心日志
	CoreRunMode    string               `yaml:"core-run-mode" mapstructure:"core-run-mode"`       // 运行模式 rule-规则 global-全局 direct-直连
	Language       string               `yaml:"language" mapstructure:"language"`                 // 界面语言 auto-跟随系统 或 locales 目录中的语言代码（zh/en）
	// CoreOverride 是旧版内联在 gohomo.yaml 里的核心覆写，已废弃。
	// 新配置统一使用独立的 config.override.yaml（CoreOverrideFile）；
	// 该字段只用于尚未迁移的旧配置，写入时为空则省略
	CoreOverride map[string]any `yaml:"core-override,omitempty" mapstructure:"core-override"`
	// CoreOverrideFile 独立覆写文件 config.override.yaml 的内容。
	// yaml:"-" 保证它永远不会被写回 gohomo.yaml；但它是配置快照的一部分，
	// 参与 reloadFromDisk / diffApply 的 DeepEqual 比较，因此文件变化能被自动感知
	CoreOverrideFile map[string]any `yaml:"-" mapstructure:"-"` // 独立覆写文件内容
}

// SubscriptionConfig 一份订阅配置。多个订阅中最多启用一个（normalizeAppConfig 保证），
// 启用项决定核心配置的来源，未启用任何订阅时回退到手工维护的 data/config.yaml
type SubscriptionConfig struct {
	Name    string            `yaml:"name" mapstructure:"name"`                 // 显示名称，仅用于托盘菜单
	URL     string            `yaml:"url,omitempty" mapstructure:"url"`         // 远程订阅地址
	File    string            `yaml:"file,omitempty" mapstructure:"file"`       // 本地配置文件路径（相对路径基于 data 目录）
	Enabled bool              `yaml:"enabled" mapstructure:"enabled"`           // 是否启用（全局最多一个为 true）
	Headers map[string]string `yaml:"headers,omitempty" mapstructure:"headers"` // 自定义请求头，如 User-Agent；仅对远程地址有效
}

// source 返回该订阅的源标识，用于日志（本地路径原样，远程地址脱敏）
func (s SubscriptionConfig) source() string {
	if s.File != "" {
		return s.File
	}
	return redactURL(s.URL)
}

type AppConfigOption func(*AppConfig)

// subscriptionEnabledChanged 由 WithEnabledSubscription 置位，用于区分订阅变更的来源。
// 点托盘（changeAppConfig）是主动操作，失败要弹窗；用户手改 gohomo.yaml（reloadFromDisk）
// 是被动编辑，不该因为一个顺带的订阅失败就弹模态框。
// 由 diffApply 读取后复位，仅在 appConfigMutex 保护下访问
var subscriptionEnabledChanged bool

func WithProxyMode(proxyMode string) AppConfigOption {
	return func(config *AppConfig) {
		config.ProxyMode = proxyMode
	}
}

func WithCoreRunMode(coreRunMode string) AppConfigOption {
	return func(config *AppConfig) {
		config.CoreRunMode = coreRunMode
	}
}

func WithCoreLogEnabled(coreLogEnabled bool) AppConfigOption {
	return func(config *AppConfig) {
		config.CoreLogEnabled = coreLogEnabled
	}
}

func WithAutoStart(autoStart bool) AppConfigOption {
	return func(config *AppConfig) {
		config.AutoStart = autoStart
	}
}

func WithLanguage(language string) AppConfigOption {
	return func(config *AppConfig) {
		config.Language = language
	}
}

// WithEnabledSubscription 启用指定名称的订阅；name 为空表示停用全部订阅（回退手工 config.yaml）。
// 必须整体替换切片而非就地改写元素：changeAppConfig 对配置做的是浅拷贝，
// 就地写在并发读快照时会构成 data race
func WithEnabledSubscription(name string) AppConfigOption {
	return func(config *AppConfig) {
		if name != "" {
			// 不存在的名称一律忽略：托盘项可能在点击消息入队后被隐藏（配置里删掉了该订阅），
			// 此时按名字启用会把配置写成一个谁都匹配不上的启用态
			exists := false
			for _, sub := range config.Subscriptions {
				if sub.Name == name {
					exists = true
					break
				}
			}
			if !exists {
				return
			}
		}

		subscriptions := make([]SubscriptionConfig, len(config.Subscriptions))
		for i, sub := range config.Subscriptions {
			sub.Enabled = name != "" && sub.Name == name
			subscriptions[i] = sub
		}
		config.Subscriptions = subscriptions
		subscriptionEnabledChanged = true
	}
}

type GitHubRelease struct {
	TagName string `json:"tag_name"`
}

const (
	// AppName 程序名称
	AppName = "Gohomo"
	// AppGitHubRepo 程序GitHub仓库
	AppGitHubRepo = "https://github.com/junlongzzz/gohomo"
	// AppGitHubRepoApi 程序GitHub仓库API接口地址前缀
	AppGitHubRepoApi = "https://api.github.com/repos/junlongzzz/gohomo"
	// CoreShowName 核心名称
	CoreShowName = "Mihomo"
	// CoreGitHubRepo 核心GitHub仓库
	CoreGitHubRepo = "https://github.com/MetaCubeX/mihomo"

	ProxyModeClose  = "close"
	ProxyModeSystem = "system"
	ProxyModeTun    = "tun"

	CoreRunModeRule   = "rule"
	CoreRunModeGlobal = "global"
	CoreRunModeDirect = "direct"

	// LanguageAuto 界面语言跟随系统检测
	LanguageAuto = "auto"
)

var (
	//go:embed static/icon.png
	notificationIcon []byte // 通知图标（各平台通用）

	appConfigPath    string                    // 应用配置文件路径
	appConfig        atomic.Pointer[AppConfig] // 当前生效的应用配置
	appConfigViper   *viper.Viper              // 配置文件解析器
	appUpdateRunning atomic.Bool               // 防止并发检查更新
	appConfigMutex   sync.Mutex                // 串行化配置变更（changeAppConfig / reloadFromDisk / 手动重启核心）
)

func initAppConfig() {
	// 设置通知展示程序名称
	beeep.AppName = AppName

	// 覆写文件路径必须先于任何一次 parseAppConfig 初始化
	initCoreOverridePath()

	appConfigPath = filepath.Join(dataDir, "gohomo.yaml")
	if !isFileExist(appConfigPath) {
		// 不存在则写入一份默认配置作为模板，方便用户照着改
		if err := writeAppConfig(appConfigPath, defaultAppConfig()); err != nil {
			log.Println("Failed to create app config:", err)
		}
	}

	// 旧版内联 core-override 迁移到独立覆写文件。
	// 独立文件已有内容时不自动合并，保留兼容读取并记录日志
	if migrated, err := migrateInlineCoreOverride(appConfigPath, coreOverrideFilePath); err != nil {
		log.Println("Failed to migrate inline core-override:", err)
	} else if migrated {
		log.Println("Migrated inline core-override to", coreOverrideFilePath)
	}

	appConfigViper = viper.NewWithOptions(viper.KeyDelimiter("::"))
	appConfigViper.SetConfigFile(appConfigPath)

	cfg, err := parseAppConfig()
	if err != nil {
		log.Println("Failed to load app config, falling back to default:", err)
		cfg = defaultAppConfig()
	} else if needsConfigRewrite() {
		// 解析配置成功后，再判断是否有配置文件 key 与程序不一致时才写回磁盘。
		// 走 pruneUnknown 变体：这条路径的目的就是补齐缺失字段、清掉程序不认识的字段，
		// 但仍然按合并方式写，用户已有的注释与顺序不会被整份重写冲掉
		if err = writeAppConfigYAML(appConfigPath, cfg, true); err != nil {
			log.Println("Failed to write app config:", err)
		}
	}
	appConfig.Store(cfg)

	// 按配置切换界面语言，确保后续核心启动提示与托盘菜单使用选定语言
	if I != nil {
		I.SetActiveLanguage(cfg.Language)
	}

	// 同步开机自启动注册表项
	if isAutoStartEnabled() != cfg.AutoStart {
		if err = setAutoStart(cfg.AutoStart); err != nil {
			log.Println("Failed to set auto start:", err)
		}
	}
}

// 应用默认配置
func defaultAppConfig() *AppConfig {
	return &AppConfig{
		Schema:         AppGitHubRepo,
		AutoStart:      false,
		ProxyByPass:    defaultBypassHosts,
		ProxyMode:      ProxyModeSystem,
		CoreLogEnabled: false,
		CoreRunMode:    CoreRunModeRule,
		Language:       LanguageAuto,
		Subscriptions:  []SubscriptionConfig{},
	}
}

// parseAppConfig 从磁盘读取并规范化应用配置；不更新内存、不写盘
func parseAppConfig() (*AppConfig, error) {
	if err := appConfigViper.ReadInConfig(); err != nil {
		return nil, err
	}
	cfg := defaultAppConfig()
	if err := appConfigViper.Unmarshal(cfg); err != nil {
		return nil, err
	}

	// viper 内部一律 strings.ToLower，会把两类"大小写有语义"的 key 毁掉：
	//   - headers：HTTP 头名本身不敏感，但用户会看到自己的写法被改写并回写磁盘
	//   - core-override：proxy-providers / rule-providers 的名称是字符串引用，
	//     proxy-groups 的 use 与 rules 里写的是原名，小写化后直接断链
	// 这两块因此改从原始 YAML 重新取，其余字段仍交给 viper（它提供了默认值与环境变量等能力）
	if err := restoreCaseSensitiveFields(cfg); err != nil {
		log.Println("Failed to restore case-sensitive app config fields, using viper values:", err)
	}

	// 独立覆写文件（可选）。读取失败时保留上一份生效内容：
	// 编辑过程中的半成品不应该把已经生效的覆写清掉；启动阶段还没有上一份，视为无覆写
	if fileOverride, err := readCoreOverrideFile(); err != nil {
		log.Println("Failed to load core override file, keeping previous override:", err)
		if current := getAppConfig(); current != nil {
			cfg.CoreOverrideFile = current.CoreOverrideFile
		}
	} else {
		cfg.CoreOverrideFile = fileOverride
		if len(fileOverride) > 0 {
			log.Println("Core override file loaded:", coreOverrideFilePath)
		}
	}
	if len(cfg.CoreOverride) > 0 && len(cfg.CoreOverrideFile) > 0 {
		log.Println("Both core-override and config.override.yaml are set; the file takes precedence on duplicate keys")
	}

	normalizeAppConfig(cfg)
	migrateAppConfig(cfg)

	log.Println("App config loaded:", appConfigPath)
	return cfg, nil
}

// caseSensitiveView 只声明需要保留原始大小写的字段，
// 单独解析一份原始 YAML，避免影响 viper 的其他解析行为
type caseSensitiveView struct {
	Subscriptions []struct {
		Name    string            `yaml:"name"`
		Headers map[string]string `yaml:"headers"`
	} `yaml:"subscriptions"`
	CoreOverride map[string]any `yaml:"core-override"`
}

// restoreCaseSensitiveFields 用原始 YAML 覆盖被 viper 小写化的字段。
// 只覆盖实际出现在文件里的项：缺失时保留 viper 的结果（通常是默认值/nil）
func restoreCaseSensitiveFields(config *AppConfig) error {
	raw, err := os.ReadFile(appConfigPath)
	if err != nil {
		return err
	}
	var view caseSensitiveView
	if err = yaml.Unmarshal(raw, &view); err != nil {
		return err
	}

	if view.CoreOverride != nil {
		config.CoreOverride = view.CoreOverride
	}

	// 按名称对应回去：normalizeSubscriptions 之前名称还是原文，可以直接匹配
	for i := range config.Subscriptions {
		for _, sub := range view.Subscriptions {
			if strings.TrimSpace(sub.Name) != strings.TrimSpace(config.Subscriptions[i].Name) {
				continue
			}
			if sub.Headers != nil {
				config.Subscriptions[i].Headers = sub.Headers
			}
			break
		}
	}
	return nil
}

func normalizeAppConfig(config *AppConfig) {
	config.ProxyMode = strings.ToLower(strings.TrimSpace(config.ProxyMode))
	config.CoreRunMode = strings.ToLower(strings.TrimSpace(config.CoreRunMode))
	config.Language = normalizeLanguagePreference(config.Language)
	normalizeSubscriptions(config)
}

// normalizeLanguagePreference 规范化语言配置；i18n 未初始化时回退 auto
func normalizeLanguagePreference(pref string) string {
	if I == nil {
		return LanguageAuto
	}
	return I.NormalizeLanguagePreference(pref)
}

// normalizeSubscriptions 清洗订阅列表：去空白、丢弃无 URL 的项、按名称去重，
// 并强制"最多启用一个"——多项 enabled 时只保留第一个，避免配置来源不确定
func normalizeSubscriptions(config *AppConfig) {
	seen := make(map[string]struct{})
	cleaned := make([]SubscriptionConfig, 0, len(config.Subscriptions))
	enabledTaken := false

	for _, sub := range config.Subscriptions {
		sub.Name = strings.TrimSpace(sub.Name)
		sub.URL = strings.TrimSpace(sub.URL)
		sub.File = strings.TrimSpace(sub.File)

		// url 与 file 必须且只能填一个：同时填会让"配置到底从哪来"产生歧义，
		// 而两个都空则这一项无从取值
		switch {
		case sub.URL != "" && sub.File != "":
			log.Printf("Subscription %q specifies both url and file; keeping url and ignoring file\n", sub.Name)
			sub.File = ""
		case sub.URL == "" && sub.File == "":
			// 没有源的项无法使用，直接丢弃
			continue
		}
		if sub.Name == "" {
			// 名称缺失时用序号兜底，托盘菜单需要有可读标签
			sub.Name = fmt.Sprintf("Subscription %d", len(cleaned)+1)
		}
		if _, dup := seen[sub.Name]; dup {
			continue
		}
		seen[sub.Name] = struct{}{}

		if len(sub.Headers) == 0 {
			// 置空配合 yaml 的 omitempty 才不会写出一行空的 headers: {}
			sub.Headers = nil
		} else {
			// 防御性拷贝：配置快照是浅拷贝的，共享 map 会被后续变更就地改写
			headers := make(map[string]string, len(sub.Headers))
			for k, v := range sub.Headers {
				headers[strings.TrimSpace(k)] = v
			}
			sub.Headers = headers
		}

		if sub.Enabled {
			if enabledTaken {
				// 已经有启用项，后续的降级为未启用
				sub.Enabled = false
			} else {
				enabledTaken = true
			}
		}
		cleaned = append(cleaned, sub)
	}
	config.Subscriptions = cleaned
}

// activeSubscriptionName 返回当前启用的订阅名；未启用时返回空串。
// 供托盘点击这类无锁场景判断"核心配置是否由订阅接管"
func activeSubscriptionName() string {
	cfg := getAppConfig()
	if cfg == nil {
		return ""
	}
	if sub := enabledSubscription(cfg); sub != nil {
		return sub.Name
	}
	return ""
}

// enabledSubscription 返回当前启用的订阅；未启用任何订阅时返回 nil
func enabledSubscription(config *AppConfig) *SubscriptionConfig {
	for i := range config.Subscriptions {
		if config.Subscriptions[i].Enabled {
			return &config.Subscriptions[i]
		}
	}
	return nil
}

func migrateAppConfig(config *AppConfig) {
	// 修复非法值
	switch config.ProxyMode {
	case ProxyModeClose,
		ProxyModeSystem,
		ProxyModeTun:
	default:
		config.ProxyMode = ProxyModeSystem
	}

	switch config.CoreRunMode {
	case CoreRunModeRule,
		CoreRunModeGlobal,
		CoreRunModeDirect:
	default:
		config.CoreRunMode = CoreRunModeRule
	}
}

func getAppConfig() *AppConfig {
	return appConfig.Load()
}

func writeAppConfig(path string, config *AppConfig) error {
	return writeAppConfigYAML(path, config, false)
}

// writeAppConfigYAML 写盘。pruneUnknown 为 true 时额外删掉顶层多出来的字段
// （拼写错误、废弃字段），供 needsConfigRewrite 的自愈路径使用；
// 其余路径一律只合并、不删除，避免把用户手写的内容吃掉
func writeAppConfigYAML(path string, config *AppConfig, pruneUnknown bool) error {
	out, err := yaml.Marshal(config)
	if err != nil {
		return err
	}
	// 磁盘上已有配置文件时，把新值合并进它的 YAML 树，而不是整份重写：
	// 用户手写的注释、key 顺序、引号风格都能保住。
	// 合并有任何一步不确定就返回 false，退回整份重写（与改动前的行为一致）
	if patched, ok := patchAppConfigYAML(path, out, pruneUnknown); ok {
		out = patched
	}
	return os.WriteFile(path, out, 0644)
}

// patchAppConfigYAML 把 desired 合并进磁盘上已有的配置，成功时返回合并结果
func patchAppConfigYAML(path string, desired []byte, pruneUnknown bool) ([]byte, bool) {
	existing, err := os.ReadFile(path)
	if err != nil {
		return nil, false // 首次创建，没有可保留的内容
	}

	var diskDoc, wantDoc yaml.Node
	if err = yaml.Unmarshal(existing, &diskDoc); err != nil {
		return nil, false
	}
	if err = yaml.Unmarshal(desired, &wantDoc); err != nil {
		return nil, false
	}
	if len(diskDoc.Content) == 0 || len(wantDoc.Content) == 0 {
		return nil, false
	}

	if !mergeYAMLNode(diskDoc.Content[0], wantDoc.Content[0], nil) {
		return nil, false
	}
	if pruneUnknown {
		// 传 wantDoc.Content[0]（映射节点）而不是 &wantDoc：后者是文档节点，
		// 会被 pruneUnknownTopLevelKeys 的类型检查直接拒掉，等于什么都没删
		pruneUnknownTopLevelKeys(diskDoc.Content[0], wantDoc.Content[0])
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	// 固定 2 空格缩进：yaml.Marshal 的默认值是 4，不指定会把用户的文件重新缩进
	enc.SetIndent(2)
	if err = enc.Encode(&diskDoc); err != nil {
		enc.Close()
		return nil, false
	}
	if err = enc.Close(); err != nil {
		return nil, false
	}

	var want map[string]any
	if err = yaml.Unmarshal(desired, &want); err != nil {
		return nil, false
	}
	var got map[string]any
	if err = yaml.Unmarshal(buf.Bytes(), &got); err != nil {
		return nil, false
	}
	// 自校验：合并结果必须覆盖 desired 的每一个键，值也一致。
	// 这一步是整套方案的安全网——任何没预料到的 YAML 形态（锚点、特殊 tag、
	// 深层嵌套）一旦被合并错，这里会拦下并退回整份重写
	if !coversDesired(got, want) {
		return nil, false
	}
	return buf.Bytes(), true
}

// mergeYAMLNode 把 want 合并进 node，就地修改 node。返回 false 表示这次合并不确定是否安全
func mergeYAMLNode(node, want *yaml.Node, path []string) bool {
	switch want.Kind {
	case yaml.MappingNode:
		if node.Kind != yaml.MappingNode {
			return false
		}
		// 先合并值，再按键序重排。重排让字段顺序始终跟随 AppConfig 的结构体顺序
		// （AppConfig 的字段顺序决定 yaml.Marshal 的输出顺序），与整份重写时的表现一致；
		// 注释挂在节点上，跟着键一起走，不会错位
		for i := 0; i+1 < len(want.Content); i += 2 {
			wk, wv := want.Content[i], want.Content[i+1]
			idx := findYAMLKey(node, wk.Value)
			if idx < 0 {
				continue // 磁盘上没有的字段，稍后由重排补进来
			}
			// 空映射/空序列表示"程序对该字段没有意见"，保留磁盘原样
			if isEmptyYAMLNode(wv) {
				continue
			}
			if !mergeYAMLNode(node.Content[idx+1], wv, append(path, wk.Value)) {
				return false
			}
		}
		reorderYAMLMapping(node, want)
		return true

	case yaml.SequenceNode:
		if node.Kind != yaml.SequenceNode {
			return false
		}
		// 长度不同说明有增删，按序合并会错配，交给整份重写
		if len(node.Content) != len(want.Content) {
			return false
		}
		// 按身份字段配对元素：用户调整过顺序时，按下标合并会把值交叉写错
		identKey := yamlSequenceIdentities[path[len(path)-1]]
		if identKey == "" {
			// 没有声明身份字段的序列（如 proxy-by-pass 这种纯字符串列表）：
			// 内容一致就原样留着，不一致则不能按序合并
			return yamlNodesEqual(node, want)
		}
		byID := make(map[string]*yaml.Node, len(node.Content))
		for _, el := range node.Content {
			k := findYAMLKey(el, identKey)
			if k < 0 {
				return false
			}
			byID[el.Content[k+1].Value] = el
		}
		for _, de := range want.Content {
			k := findYAMLKey(de, identKey)
			if k < 0 {
				return false
			}
			target, ok := byID[de.Content[k+1].Value]
			if !ok {
				return false
			}
			if !mergeYAMLNode(target, de, append(path, "<seq>")) {
				return false
			}
		}
		return true

	default:
		// 标量：只取 wanted 的值与类型，保留原有节点的注释与引号风格
		node.Value = want.Value
		node.Tag = want.Tag
		return true
	}
}

// yamlSequenceIdentities 声明哪些序列用哪个字段做元素身份。
// 没有登记的序列不会被按下标合并，因为那会在用户调整顺序时静默错配值
var yamlSequenceIdentities = map[string]string{
	"subscriptions": "name",
}

// pruneUnknownTopLevelKeys 删掉磁盘上存在、但程序不认识的顶层 key（拼写错误、废弃字段）。
// 只处理顶层：嵌套内容属于用户的自由发挥，不能替用户裁剪
func pruneUnknownTopLevelKeys(disk, want *yaml.Node) {
	if disk.Kind != yaml.MappingNode || want.Kind != yaml.MappingNode {
		return
	}
	known := make(map[string]struct{}, len(want.Content)/2)
	for i := 0; i+1 < len(want.Content); i += 2 {
		known[want.Content[i].Value] = struct{}{}
	}
	kept := make([]*yaml.Node, 0, len(disk.Content))
	for i := 0; i+1 < len(disk.Content); i += 2 {
		if _, ok := known[disk.Content[i].Value]; !ok {
			log.Printf("Removing unknown key %q from app config\n", disk.Content[i].Value)
			continue
		}
		kept = append(kept, disk.Content[i], disk.Content[i+1])
	}
	disk.Content = kept
}

// reorderYAMLMapping 把 mapping 的键重排成 want 的顺序：
// want 里有而 node 里没有的键，按 want 的位置插入（用 want 的节点）；
// node 里有而 want 里没有的键，保持相对位置补在末尾。
// 注释与格式都在 key/value 节点自身上，因此重排不会让注释错位
func reorderYAMLMapping(node, want *yaml.Node) {
	if len(node.Content) <= 2 {
		return // 0 或 1 个键，无所谓顺序
	}

	// 先把现有键值对收集起来
	type pair struct{ k, v *yaml.Node }
	existing := make(map[string]pair, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		existing[node.Content[i].Value] = pair{node.Content[i], node.Content[i+1]}
	}

	ordered := make([]*yaml.Node, 0, len(node.Content))
	used := make(map[string]struct{}, len(existing))

	// 按 want 的顺序排；want 里有但 node 里没有的，直接取 want 的节点
	for i := 0; i+1 < len(want.Content); i += 2 {
		key := want.Content[i].Value
		if p, ok := existing[key]; ok {
			ordered = append(ordered, p.k, p.v)
			used[key] = struct{}{}
			continue
		}
		ordered = append(ordered, want.Content[i], want.Content[i+1])
	}

	// node 里多出来的键（want 不含，如用户手写的未知字段）保持原相对顺序补在后面
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if _, ok := used[key]; ok {
			continue
		}
		if _, ok := existing[key]; !ok {
			continue
		}
		ordered = append(ordered, node.Content[i], node.Content[i+1])
	}

	node.Content = ordered
}

func findYAMLKey(mapping *yaml.Node, key string) int {
	if mapping.Kind != yaml.MappingNode {
		return -1
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// isEmptyYAMLNode 判断节点是不是"空值"（空映射、空序列、显式 null）
func isEmptyYAMLNode(n *yaml.Node) bool {
	switch n.Kind {
	case yaml.MappingNode, yaml.SequenceNode:
		return len(n.Content) == 0
	case yaml.ScalarNode:
		return n.Tag == "!!null" || (n.Tag == "" && n.Value == "")
	}
	return false
}

// coversDesired 判断 got 是否覆盖了 want 的全部内容（got 多出来的键忽略）。
// 用于合并后的自校验：磁盘上本来就有的多余字段不算错
func coversDesired(got, want any) bool {
	switch wv := want.(type) {
	case map[string]any:
		gv, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range wv {
			if !coversDesired(gv[k], v) {
				return false
			}
		}
		return true
	case []any:
		gv, ok := got.([]any)
		if !ok || len(gv) != len(wv) {
			return false
		}
		for i := range wv {
			if !coversDesired(gv[i], wv[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(got, want)
	}
}

// yamlNodesEqual 比较两棵节点树的语义是否相同（忽略注释与格式）
func yamlNodesEqual(a, b *yaml.Node) bool {
	if a.Kind != b.Kind || len(a.Content) != len(b.Content) {
		return false
	}
	switch a.Kind {
	case yaml.MappingNode:
		// 映射不比顺序
		for i := 0; i+1 < len(a.Content); i += 2 {
			idx := findYAMLKey(b, a.Content[i].Value)
			if idx < 0 || !yamlNodesEqual(a.Content[i+1], b.Content[idx+1]) {
				return false
			}
		}
		return true
	case yaml.SequenceNode:
		for i := range a.Content {
			if !yamlNodesEqual(a.Content[i], b.Content[i]) {
				return false
			}
		}
		return true
	default:
		return a.Value == b.Value && a.Tag == b.Tag
	}
}

// applyStartupOptions 应用一次性启动参数。
// Windows 以管理员身份重启后会带 --enable-tun：由新实例自己把模式写入配置，
// 旧实例在 UAC 结果未知时不能提前改盘（用户取消 UAC 时必须保持原状）。
func applyStartupOptions() {
	if !hasCommandLineFlag(argEnableTun) {
		return
	}
	if !canRunTun() {
		log.Println("Ignore --enable-tun: administrator privileges are required")
		return
	}

	appConfigMutex.Lock()
	defer appConfigMutex.Unlock()

	cfg := *getAppConfig()
	if cfg.ProxyMode == ProxyModeTun {
		return
	}
	cfg.ProxyMode = ProxyModeTun
	if err := writeAppConfig(appConfigPath, &cfg); err != nil {
		log.Println("Failed to write app config:", err)
		return
	}
	appConfig.Store(&cfg)
}

// changeAppConfig 唯一的"主动修改配置"入口（托盘点击等 UI 触发）
// 流程：拷贝当前配置 → 应用 option → 写盘 → applyAppConfig（store + 应用生效 + 刷新菜单）
// 写盘失败则不更新内存，避免内存/磁盘分裂；写盘成功后 fsnotify 反弹会被 reloadFromDisk 用 DeepEqual 跳过
func changeAppConfig(options ...AppConfigOption) {
	if len(options) == 0 {
		return
	}

	appConfigMutex.Lock()
	defer appConfigMutex.Unlock()

	// 由 option 置位（见 WithEnabledSubscription），写盘成功后交给 diffApply 读取并复位
	subscriptionEnabledChanged = false

	cfg := *getAppConfig()
	for _, opt := range options {
		opt(&cfg)
	}

	if err := writeAppConfig(appConfigPath, &cfg); err != nil {
		log.Println("Failed to write app config:", err)
		// 写盘失败不会走到 diffApply，标志必须在这里复位：残留到下一次
		// （很可能来自用户手改 yaml 的）订阅变更上，会让被动编辑也弹错误框
		subscriptionEnabledChanged = false
		return
	}
	// 托盘点击是用户主动操作，失败应当弹窗告知
	applyAppConfig(&cfg, true)
}

// applyAppConfig 把 newCfg store 到内存，按字段 diff 应用生效，最后刷新托盘菜单
// changeAppConfig（主动修改）和 reloadFromDisk（用户编辑 yaml）共用同一入口。
// reportErrors 区分来源：用户点击要看到失败，后台/被动路径只记日志，
// 否则订阅源不可用会让每次启动都弹一个用户并未主动触发的错误框
func applyAppConfig(newCfg *AppConfig, reportErrors bool) {
	old := appConfig.Swap(newCfg)
	if old != nil {
		diffApply(old, newCfg, reportErrors)
	}
	updateTrayMenu(newCfg)
}

// diffApply 按字段差异应用生效
// 关键优化：close↔system 切换不重启核心，只调系统代理；
// 仅在 CoreRunMode / 覆写（独立覆写文件，或尚未迁移的旧版内联覆写）、或切换 TUN 模式时才必须重启核心
func diffApply(old, new *AppConfig, notify bool) {
	if old.Language != new.Language && I != nil {
		// 先切换 i18n 生效语言，随后 updateTrayMenu 会刷新全部菜单文案
		I.SetActiveLanguage(new.Language)
	}
	if old.AutoStart != new.AutoStart {
		if err := setAutoStart(new.AutoStart); err != nil {
			log.Println("Failed to set auto start:", err)
			if notify {
				go messageBoxAlert(AppName, fmt.Sprint(err))
			}
		}
	}
	if old.CoreLogEnabled != new.CoreLogEnabled {
		coreLogWriter.Switch(new.CoreLogEnabled)
	}

	// 订阅变更需要拉取并让核心生效，但本函数不因此提前返回：
	// refreshSubscription 会在下载失败 / 内容未变 / 程序正在退出 / 订阅已停用这几条路径上
	// 提前返回，那些路径下 applyCoreConfigChange 不会执行。若在此 return，同一批改动里的
	// CoreRunMode / CoreOverride / ProxyMode 就被静默丢弃——托盘已按新值打勾、磁盘也是新值，
	// 之后没有任何 reload 会修复。因此这里照常应用一遍，再异步发起订阅刷新。
	// 代价是订阅内容确有变更时会多一次核心重启（需同时改运行模式/覆写/代理模式才触发，罕见）
	//
	// 停用订阅（enabledSubscription(new) == nil）不走刷新：停用不做任何盘面操作
	subscriptionChanged := enabledSubscription(new) != nil && !reflect.DeepEqual(old.Subscriptions, new.Subscriptions)
	// 只有经 WithEnabledSubscription（托盘点击）才算主动操作，失败才值得弹窗
	reportErrors := subscriptionEnabledChanged
	subscriptionEnabledChanged = false

	// CoreRunMode / 覆写改了 → 必须重启核心；TUN 是核心的 feature，所以切换 TUN 也要重启。
	// CoreOverrideFile 来自 config.override.yaml，用户保存文件后 reloadFromDisk 会把它
	// 读进新快照，这里据此重启核心，不需要单独的 reload 路径。
	// CoreOverride 是尚未迁移的旧版内联写法，保留比较以兼容旧配置
	coreRestart := old.CoreRunMode != new.CoreRunMode ||
		!reflect.DeepEqual(old.CoreOverride, new.CoreOverride) ||
		!reflect.DeepEqual(old.CoreOverrideFile, new.CoreOverrideFile) ||
		(old.ProxyMode == ProxyModeTun) != (new.ProxyMode == ProxyModeTun)
	if coreRestart {
		applyCoreConfigChange(new, notify)
	} else {
		// 只是 close/system 切换或 ProxyByPass 改了，不重启核心，只刷系统代理。
		// 与退出清理共用 coreMutex：否则清理先摘掉代理、这里再写回去，进程会带着
		// 一个指向已停核心的代理退出
		proxyRefresh := old.ProxyMode != new.ProxyMode ||
			!reflect.DeepEqual(old.ProxyByPass, new.ProxyByPass)
		if proxyRefresh {
			coreMutex.Lock()
			if !appExiting.Load() {
				refreshSystemProxy(new)
			}
			coreMutex.Unlock()
		}
	}

	if subscriptionChanged {
		// 异步执行：下载可能耗时到分钟级，不能阻塞 applyAppConfig 的调用方
		// （changeAppConfig / reloadFromDisk 都持 appConfigMutex）。
		// 刷新内部的第一段网络 IO 刻意不持 appConfigMutex，因此不会与托盘操作互锁
		go refreshSubscription(reportErrors)
	}
}

// applyCoreConfigChange 重新加载核心配置 + 重启核心 + 按 ProxyMode 调系统代理
// 既用于 diffApply 的"必须重启核心"分支，也给托盘 重启核心 手动触发复用。
// reportErrors 语义与 diffApply 一致：后台订阅刷新传 false，失败只记日志；
// 否则自动刷新拿到一份语义不可用的配置时，每次启动都会弹一个用户没触发过的框
func applyCoreConfigChange(cfg *AppConfig, reportErrors bool) {
	// 核心文件被删除/替换成不可用文件时，不要先停掉仍在运行的旧核心；
	// 保留旧核心比"停掉后起不来"更安全，用户修好文件后可以再重启
	if _, ok := getCoreFileVersion(); !ok {
		log.Println("Core file unavailable, skip restarting core")
		if reportErrors {
			go messageBoxAlert(AppName, I.TranSys("msg.error.core.config.unavailable", nil))
		}
		return
	}
	if err := loadCoreConfig(); err != nil {
		// 加载失败：旧核心仍在跑旧配置，代理保持原状不动
		log.Println("Failed to load core config:", err)
		if reportErrors {
			go messageBoxAlert(AppName, fmt.Sprint(err))
		}
		return
	}
	if !restartCore() {
		// restartCore 在程序退出中会被提前放弃，那不是失败，不该弹框；
		// 此刻退出清理会自己 unsetCoreProxy，这里也不要再动系统代理
		if appExiting.Load() {
			return
		}
		// 核心没能起来：系统代理必须摘掉，否则整台机器会指向一个无监听的端口。
		// 同样在 coreMutex 内，避免与退出清理的 unset 交错
		coreMutex.Lock()
		if !appExiting.Load() {
			unsetCoreProxy()
		}
		coreMutex.Unlock()
		log.Println("Failed to restart core")
		if reportErrors {
			go messageBoxAlert(AppName, I.TranSys("msg.error.core.restart_failed", nil))
		}
		return
	}

	// 设置代理与退出清理必须互斥：退出路径的 shutdownCore 在 coreMutex 内清代理，
	// 若这里不持锁，退出清理可能先跑完、随后这里又把代理指回去，进程带着死代理退出
	coreMutex.Lock()
	defer coreMutex.Unlock()
	if appExiting.Load() {
		return
	}
	refreshSystemProxy(cfg)
}

// restartCoreManually 供托盘"重启核心"手动触发：持 appConfigMutex 与配置变更串行，避免与连点 / 外部编辑并发
func restartCoreManually() {
	appConfigMutex.Lock()
	defer appConfigMutex.Unlock()
	applyCoreConfigChange(getAppConfig(), true)
}

// refreshSystemProxy 按 ProxyMode 设置/清理系统代理。close 和 tun 模式都不开系统代理
func refreshSystemProxy(cfg *AppConfig) {
	if cfg.ProxyMode == ProxyModeSystem {
		setCoreProxy()
	} else {
		unsetCoreProxy()
	}
}

// watchConfigFiles 监听 gohomo.yaml 与 config.override.yaml。
// 两者是同一份配置快照的两个输入：任一保存后都重新解析、比较，由 diffApply 决定是否重启核心
func watchConfigFiles() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Println("Failed to watch config files:", err)
		return
	}

	// 监听配置文件所在目录，而不是文件本身：
	// Linux 桌面编辑器（gedit、VS Code、vim 等）保存时大多是"写临时文件 → 改名覆盖"，
	// 原文件的 inode 会被替换。直接监听文件只能收到一次事件，之后 watch 就跟着旧 inode
	// 一起失效；监听目录则每次保存都能收到新文件产生的 CREATE/RENAME。
	// 同时不用 viper.WatchConfig（v1.21.0 内部也是监听目录，但仍有两个硬伤）：
	//   - 配置文件被 Remove 后它的事件循环直接 return，之后热重载永久失效，
	//     "先删后建"的保存方式会正好触发这条路径；
	//   - 它只在 Write/Create 时回调，若回调再按 Write 过滤会漏掉编辑器 rename 覆盖
	//     产生的 Create，所以这里自己收全部相关事件，不依赖它的语义。
	// 两个文件目前同在 data 目录，按目录去重后通常只注册一次；
	// 这样将来覆写文件挪到别的目录也不会静默漏听
	watchedDirs := make(map[string]struct{}, 2)
	for _, path := range []string{appConfigPath, coreOverrideFilePath} {
		watchedDirs[filepath.Dir(path)] = struct{}{}
	}
	for dir := range watchedDirs {
		if err = watcher.Add(dir); err != nil {
			log.Println("Failed to watch config files:", err)
			_ = watcher.Close()
			return
		}
	}

	go func() {
		defer watcher.Close()

		var debounceTimer *time.Timer
		// 尾随防抖：每次事件都重置 timer，500ms 内无新事件才真正执行。
		// 一次保存通常会产生多个事件（临时文件写入、改名、属性变化），防抖后只 reload 一次。
		scheduleReload := func() {
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			debounceTimer = time.AfterFunc(500*time.Millisecond, reloadFromDisk)
		}

		watchedPaths := []string{filepath.Clean(appConfigPath), filepath.Clean(coreOverrideFilePath)}
		// Windows 路径不区分大小写，事件名与配置路径可能仅大小写不同；
		// Linux/macOS 必须保持大小写敏感比较，否则会误匹配同目录下的另一个文件
		matchesConfig := func(name string) bool {
			name = filepath.Clean(name)
			for _, path := range watchedPaths {
				if runtime.GOOS == "windows" {
					if strings.EqualFold(name, path) {
						return true
					}
				} else if name == path {
					return true
				}
			}
			return false
		}
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				if !matchesConfig(event.Name) {
					continue
				}
				// Write：原地写入；Create：临时文件改名覆盖（Linux 编辑器常见）；
				// Rename：原文件被改名备份；Remove：先删后建。
				// 目录 watch 不会因 Remove 失效，防抖结束后重新读盘即可。
				if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) ||
					event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove) {
					scheduleReload()
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				log.Println("Config watcher error:", err)
			}
		}
	}()
}

// reloadFromDisk fsnotify 防抖触发：重读 gohomo.yaml 与 config.override.yaml，
// 跟内存快照对比，不同就走 applyAppConfig。
// 程序自己写盘（changeAppConfig）也会触发 fsnotify，但 reload 后跟内存一致会被 DeepEqual 跳过
// 所以本函数只服务"用户外部编辑配置文件"的场景
func reloadFromDisk() {
	appConfigMutex.Lock()
	defer appConfigMutex.Unlock()

	if appExiting.Load() {
		return
	}
	cfg, err := parseAppConfig()
	if err != nil {
		log.Println("Failed to reload app config:", err)
		return
	}
	if reflect.DeepEqual(getAppConfig(), cfg) {
		return // 程序自己写盘的反弹，跳过
	}
	// 用户手改 yaml 属于被动编辑：其中的订阅有问题时应记日志而非弹模态框
	applyAppConfig(cfg, false)
}

func checkAppUpdate() {
	if !appUpdateRunning.CompareAndSwap(false, true) {
		return // 已有更新检查在进行中
	}
	defer appUpdateRunning.Store(false)

	client := newHTTPClient(15 * time.Second)
	req, err := http.NewRequest("GET", fmt.Sprintf("%s/releases/latest", AppGitHubRepoApi), nil)
	if err != nil {
		go messageBoxAlert(AppName, fmt.Sprintf("Failed to check update: %v", err))
		return
	}
	// GitHub API 拒绝无 UA 的请求
	req.Header.Set("User-Agent", AppName)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		go messageBoxAlert(AppName, fmt.Sprintf("Failed to check update: %v", err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		go messageBoxAlert(AppName, fmt.Sprintf("Update check failed: HTTP %d", resp.StatusCode))
		return
	}

	var release GitHubRelease
	if err = json.NewDecoder(resp.Body).Decode(&release); err != nil {
		go messageBoxAlert(AppName, fmt.Sprintf("Failed to read response: %v", err))
		return
	}

	latestVersion := release.TagName
	if latestVersion != "" && version != "" && latestVersion != version {
		if messageBoxConfirm(AppName, I.TranSys("msg.info.update_available", map[string]any{"Version": latestVersion})) {
			downloadUrl := fmt.Sprintf("%s/releases/download/%s/gohomo-%s-%s-%s.zip", AppGitHubRepo, latestVersion, runtime.GOOS, runtime.GOARCH, latestVersion)
			log.Println("Update package download url:", downloadUrl)
			_ = shellOpen(downloadUrl)
		}
	} else {
		go messageBoxAlert(AppName, I.TranSys("msg.info.no_update", nil))
	}
}

// needsConfigRewrite 检查配置文件的 key 是否与 AppConfig 结构体一致
// 返回 true 表示存在不一致，需要回写配置文件
func needsConfigRewrite() bool {
	// 用原始文件的顶层键，而不是 viper.AllSettings()：
	// viper 会把值为空的字段（如 core-override: {}）从结果里过滤掉，
	// 于是本函数会永远认为该字段缺失，每次启动都白重写一次文件
	raw, err := os.ReadFile(appConfigPath)
	if err != nil {
		return false
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return false
	}
	fileKeys := make(map[string]struct{})
	top := doc.Content[0]
	if top.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(top.Content); i += 2 {
			fileKeys[top.Content[i].Value] = struct{}{}
		}
	}

	// 获取结构体 mapstructure tag 作为合法 key 集合。
	// "-" 是仅存在于内存的字段（如来自 config.override.yaml 的 CoreOverrideFile），
	// 不属于 gohomo.yaml 的合法 key，不能参与比对
	structFields := make(map[string]struct{})
	t := reflect.TypeOf(AppConfig{})
	for i := range t.NumField() {
		if tag, ok := t.Field(i).Tag.Lookup("mapstructure"); ok && tag != "" && tag != "-" {
			structFields[tag] = struct{}{}
		}
	}

	// 检查结构体字段是否全部存在于文件中
	for k := range structFields {
		if k == "core-override" {
			// 已废弃：新配置不再写入，只有尚未迁移的旧配置才可能包含它
			continue
		}
		if _, ok := fileKeys[k]; !ok {
			return true
		}
	}
	// 文件有结构体不认识的 key（拼写错误/废弃字段）
	for k := range fileKeys {
		if _, ok := structFields[k]; !ok {
			return true
		}
	}

	return false
}
