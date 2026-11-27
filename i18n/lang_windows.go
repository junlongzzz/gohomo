//go:build windows

package i18n

import "golang.org/x/sys/windows"

// systemLanguageCandidates 返回系统首选 UI 语言列表（Windows）。
func systemLanguageCandidates() []string {
	langs, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME)
	if err != nil {
		return nil
	}
	return langs
}
