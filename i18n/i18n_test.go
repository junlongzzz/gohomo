package i18n

import (
	"strings"
	"testing"
)

func TestLanguages(t *testing.T) {
	i := New()
	if err := i.Init(); err != nil {
		t.Fatal(err)
	}
	langs := i.Languages()
	if len(langs) != 2 {
		t.Fatalf("expected 2 languages, got %v", langs)
	}
	names := make(map[string]string, len(langs))
	for _, l := range langs {
		names[l.Code] = l.Name
	}
	if names["zh"] != "简体中文" {
		t.Errorf("unexpected zh name: %q", names["zh"])
	}
	if names["en"] != "English" {
		t.Errorf("unexpected en name: %q", names["en"])
	}
}

func TestNormalizeLanguagePreference(t *testing.T) {
	i := New()
	if err := i.Init(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"":        "auto",
		"auto":    "auto",
		" AUTO ":  "auto",
		"zh":      "zh",
		"ZH":      "zh",
		"zh-CN":   "zh",
		"zh_CN":   "zh",
		"en":      "en",
		"en-US":   "en",
		"unknown": "auto",
	}
	for in, want := range cases {
		if got := i.NormalizeLanguagePreference(in); got != want {
			t.Errorf("NormalizeLanguagePreference(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSetActiveLanguage(t *testing.T) {
	i := New()
	if err := i.Init(); err != nil {
		t.Fatal(err)
	}
	i.SetActiveLanguage("zh")
	if got := i.TranSys("tray.exit", nil); got != "退出" {
		t.Errorf("zh translation = %q", got)
	}
	i.SetActiveLanguage("en")
	if got := i.TranSys("tray.exit", nil); got != "Exit" {
		t.Errorf("en translation = %q", got)
	}
	i.SetActiveLanguage("auto")
	if got := i.TranSys("tray.exit", nil); got == "" || strings.HasPrefix(got, "[error") {
		t.Errorf("auto translation failed: %q", got)
	}
}
