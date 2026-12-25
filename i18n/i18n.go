package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nicksnyder/go-i18n/v2/i18n"
	"go.yaml.in/yaml/v3"
	"golang.org/x/text/language"
)

// Language 描述一个内嵌翻译文件对应的可选语言。
type Language struct {
	Code string // 语言代码，也是 locale 文件名（如 zh、en）
	Name string // 语言原生名称，用于语言选择菜单
}

// languageDisplayNames 各语言的显示名称（用原生语言书写，不随界面语言变化）。
// 新增 locale 文件但未在此登记时，菜单会退回显示语言代码。
var languageDisplayNames = map[string]string{
	"en": "English",
	"zh": "简体中文",
}

type I18n struct {
	bundle       *i18n.Bundle
	localizers   sync.Map     // map[string]*i18n.Localizer，Localizer 内部是 goroutine-safe
	defaultLang  string       // Init 后只读
	detectedLang string       // Init 时检测到的系统语言，auto 模式使用
	languages    []Language   // 内嵌翻译文件对应的可选语言，Init 后只读
	systemLang   atomic.Value // 当前生效语言（存 string），可运行时切换
}

//go:embed locales/*
var localeFS embed.FS

// New 创建一个i18n实例
func New() *I18n {
	return &I18n{}
}

// Init 初始化i18n实例
func (i *I18n) Init() error {
	// 默认语言
	i.defaultLang = "en"
	// 检测系统语言
	i.detectedLang = i.detectSystemLang(i.defaultLang)
	i.systemLang.Store(i.detectedLang)

	i.bundle = i18n.NewBundle(language.Make(i.defaultLang))
	i.bundle.RegisterUnmarshalFunc("yml", yaml.Unmarshal)
	i.bundle.RegisterUnmarshalFunc("yaml", yaml.Unmarshal)
	i.bundle.RegisterUnmarshalFunc("json", json.Unmarshal)

	// 遍历所有文件，同时收集可选语言（按 locale 文件名动态生成）
	seen := make(map[string]struct{})
	if err := fs.WalkDir(localeFS, "locales", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(path)); ext != ".yml" && ext != ".yaml" && ext != ".json" {
			return nil
		}
		bytes, err := localeFS.ReadFile(path)
		if err != nil {
			return err
		}
		if _, err := i.bundle.ParseMessageFileBytes(bytes, path); err != nil {
			return fmt.Errorf("parse message file %s: %w", path, err)
		}
		code := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
		code = strings.ReplaceAll(code, "_", "-")
		if code != "" {
			if _, ok := seen[code]; !ok {
				seen[code] = struct{}{}
				name, ok := languageDisplayNames[code]
				if !ok {
					name = code
				}
				i.languages = append(i.languages, Language{Code: code, Name: name})
			}
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(i.languages, func(a, b int) bool { return i.languages[a].Code < i.languages[b].Code })

	return nil
}

// Tran 翻译至对应的语言
func (i *I18n) Tran(messageID, lang string, data map[string]any) string {
	if i.bundle == nil {
		return fmt.Sprintf("[i18n not initialized] %s", messageID)
	}

	loc := i.getLocalizer(lang)
	msg, err := loc.Localize(&i18n.LocalizeConfig{
		MessageID:    messageID,
		TemplateData: data,
		PluralCount:  nil,
	})
	if err != nil {
		// return placeholder
		return fmt.Sprintf("[error translation: %v]", err)
	}
	return msg
}

// TranSys 使用系统语言进行翻译
func (i *I18n) TranSys(messageID string, data map[string]any) string {
	lang, _ := i.systemLang.Load().(string)
	return i.Tran(messageID, lang, data)
}

// SetSystemLang 手动覆盖检测到的系统语言（可选）
func (i *I18n) SetSystemLang(lang string) {
	i.systemLang.Store(lang)
}

// Languages 返回内嵌翻译文件对应的可选语言列表（按语言代码排序）。
func (i *I18n) Languages() []Language {
	out := make([]Language, len(i.languages))
	copy(out, i.languages)
	return out
}

// normalizeLangCode 归一化语言代码：去空白、小写、下划线转连字符。
func normalizeLangCode(lang string) string {
	return strings.ToLower(strings.TrimSpace(strings.ReplaceAll(lang, "_", "-")))
}

// matchLanguage 把规范化后的语言代码匹配到内嵌语言（支持 zh-CN 这类带地区后缀的写法）。
func (i *I18n) matchLanguage(p string) string {
	for _, lang := range i.languages {
		if lang.Code == p || strings.HasPrefix(p, lang.Code+"-") {
			return lang.Code
		}
	}
	return ""
}

// NormalizeLanguagePreference 规范化语言配置值：
// 空值或 auto 返回 auto；已知语言返回其代码；未知值回退 auto。
func (i *I18n) NormalizeLanguagePreference(pref string) string {
	p := normalizeLangCode(pref)
	if p == "" || p == "auto" {
		return "auto"
	}
	if code := i.matchLanguage(p); code != "" {
		return code
	}
	return "auto"
}

// SetActiveLanguage 按语言配置切换当前生效语言。
// auto（或空值）使用 Init 时检测到的系统语言；未知语言同样回退系统语言。
func (i *I18n) SetActiveLanguage(pref string) {
	p := normalizeLangCode(pref)
	if p != "" && p != "auto" {
		if code := i.matchLanguage(p); code != "" {
			i.systemLang.Store(code)
			return
		}
	}
	i.systemLang.Store(i.detectedLang)
}

// getLocalizer 获取指定语言的Localizer
func (i *I18n) getLocalizer(lang string) *i18n.Localizer {
	// canonicalize: replace _ with -, trim, lower-case，保证缓存 key 归一化
	lang = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(lang, "_", "-")))
	if lang == "" {
		lang = i.defaultLang
	}

	if cached, ok := i.localizers.Load(lang); ok {
		return cached.(*i18n.Localizer)
	}

	// 未命中再创建；LoadOrStore 保证多 goroutine 并发只有一个 Localizer 生效
	// 传入 defaultLang 作为兜底，避免目标语言文件缺失时返回错误占位符
	loc := i18n.NewLocalizer(i.bundle, lang, i.defaultLang)
	actual, _ := i.localizers.LoadOrStore(lang, loc)
	return actual.(*i18n.Localizer)
}

// detectSystemLang 优先读 LANG/LC_* 环境变量，否则用平台 API 获取用户首选 UI 语言
func (i *I18n) detectSystemLang(defaultLang string) string {
	// 1. check common env vars
	envVars := []string{"LANG", "LC_ALL", "LC_MESSAGES"}
	for _, v := range envVars {
		if val := os.Getenv(v); val != "" {
			if parsed := i.parseLangFromEnv(val); parsed != "" {
				return parsed
			}
		}
	}
	// 2. 平台兜底：Windows 读取用户首选 UI 语言，其他平台返回空
	for _, lang := range systemLanguageCandidates() {
		if parsed := i.parseLangFromEnv(lang); parsed != "" {
			return parsed
		}
	}
	return defaultLang
}

// parseLangFromEnv 解析变量值中的语言
// 传入和返回示例：
// "zh_CN.UTF-8" -> "zh"
// "en-US" -> "en"
// "zh-CN" -> "zh"
func (i *I18n) parseLangFromEnv(raw string) string {
	r := strings.TrimSpace(raw)
	r = strings.ToLower(r)
	// remove encoding suffixes
	if idx := strings.Index(r, "."); idx != -1 {
		r = r[:idx]
	}
	// get first component before @ (variant)
	if idx := strings.Index(r, "@"); idx != -1 {
		r = r[:idx]
	}
	// split by non-letter
	r = strings.ReplaceAll(r, "_", "-")
	parts := strings.Split(r, "-")
	if len(parts) == 0 {
		return ""
	}
	primary := parts[0]
	if primary == "" {
		return ""
	}
	return primary // e.g., "zh" or "en"
}
