//go:build !windows

package i18n

// systemLanguageCandidates 在非 Windows 平台上没有额外的系统语言来源，
// 语言检测完全依赖 LANG/LC_* 环境变量。
func systemLanguageCandidates() []string {
	return nil
}
