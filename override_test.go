package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// withOverridePath 把全局覆写路径指向临时文件，测试结束后复原
func withOverridePath(t *testing.T) string {
	t.Helper()
	old := coreOverrideFilePath
	t.Cleanup(func() { coreOverrideFilePath = old })
	coreOverrideFilePath = filepath.Join(t.TempDir(), coreOverrideFileName)
	return coreOverrideFilePath
}

func TestReadCoreOverrideFile(t *testing.T) {
	path := withOverridePath(t)

	// 不存在：视为没有这一层
	if got, err := readCoreOverrideFile(); err != nil || got != nil {
		t.Fatalf("missing file: got %v, %v; want nil, nil", got, err)
	}

	// 空文件 / 纯注释：同样视为没有这一层
	for name, content := range map[string]string{
		"empty":        "",
		"empty-map":    "{}\n",
		"comment-only": "# 注释\n# mixed-port: 7895\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if got, err := readCoreOverrideFile(); err != nil || got != nil {
			t.Fatalf("%s: got %v, %v; want nil, nil", name, got, err)
		}
	}

	// 正常映射
	if err := os.WriteFile(path, []byte("mixed-port: 7895\ndns:\n  ipv6: false\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := readCoreOverrideFile()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"mixed-port": 7895,
		"dns":        map[string]any{"ipv6": false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v; want %#v", got, want)
	}

	// 尾部单独的 --- 是空文档，不应视为多文档
	if err := os.WriteFile(path, []byte("mixed-port: 7895\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, err := readCoreOverrideFile(); err != nil || got["mixed-port"] != 7895 {
		t.Fatalf("trailing separator: got %v, %v", got, err)
	}

	// 语法错误 / 顶层不是 mapping / 多文档：必须报错，交给调用方保留上一份内容
	for name, content := range map[string]string{
		"syntax":    "mixed-port: [",
		"sequence":  "- a\n- b\n",
		"scalar":    "hello\n",
		"multi-doc": "mixed-port: 7895\n---\ndns:\n  ipv6: false\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := readCoreOverrideFile(); err == nil {
			t.Fatalf("%s: want error, got nil", name)
		}
	}
}

// 托盘首次打开生成的模板必须是纯注释，创建文件本身不能触发核心重启
func TestEnsureCoreOverrideFileTemplateIsNoop(t *testing.T) {
	path := withOverridePath(t)

	if err := ensureCoreOverrideFile(); err != nil {
		t.Fatal(err)
	}
	if !isFileExist(path) {
		t.Fatal("template file was not created")
	}
	got, err := readCoreOverrideFile()
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("template should parse to an empty override, got %#v", got)
	}

	// 已存在时不覆盖用户内容
	if err := os.WriteFile(path, []byte("mixed-port: 7895\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := ensureCoreOverrideFile(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "mixed-port: 7895\n" {
		t.Fatalf("existing file was overwritten: %q", raw)
	}
}

func TestBuildCoreConfigOverridePrecedence(t *testing.T) {
	base := map[string]any{
		"mixed-port": 7890,
		"dns":        map[string]any{"ipv6": true, "enable": true},
	}
	inline := map[string]any{
		"mixed-port": 7891,
		"dns":        map[string]any{"ipv6": false},
	}
	file := map[string]any{
		"mixed-port": 7892,
		"log-level":  "debug",
	}
	cfg := &AppConfig{
		CoreRunMode:      CoreRunModeRule,
		ProxyMode:        ProxyModeSystem,
		CoreOverride:     inline,
		CoreOverrideFile: file,
	}

	merged, coreConfig, err := buildCoreConfig(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := merged["mixed-port"]; got != 7892 {
		t.Fatalf("file override should win: mixed-port=%v", got)
	}
	if got := merged["dns"].(map[string]any)["ipv6"]; got != false {
		t.Fatalf("inline override should survive when the file has no such key: ipv6=%v", got)
	}
	if got := merged["log-level"]; got != "debug" {
		t.Fatalf("file-only key missing: log-level=%v", got)
	}
	if coreConfig.HttpProxyPort != 7892 {
		t.Fatalf("http proxy port=%d; want 7892", coreConfig.HttpProxyPort)
	}
}

// tun! 会让合并结果直接引用覆写快照里的 map；写 enable 前必须拷贝，
// 否则会污染快照（DeepEqual 失效，甚至把 enable 写回用户配置）
func TestBuildCoreConfigDoesNotMutateOverrideSnapshot(t *testing.T) {
	inline := map[string]any{
		"tun!": map[string]any{"enable": false, "stack": "gvisor"},
	}
	file := map[string]any{
		"tun!": map[string]any{"enable": false, "stack": "system"},
	}
	cfg := &AppConfig{
		CoreRunMode:      CoreRunModeRule,
		ProxyMode:        ProxyModeTun,
		CoreOverride:     inline,
		CoreOverrideFile: file,
	}

	merged, _, err := buildCoreConfig(map[string]any{"mixed-port": 7890}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	tun := merged["tun"].(map[string]any)
	if tun["enable"] != true || tun["stack"] != "system" {
		t.Fatalf("merged tun=%#v; want enable=true stack=system", tun)
	}
	if inline["tun!"].(map[string]any)["enable"] != false {
		t.Fatalf("inline snapshot mutated: %#v", inline["tun!"])
	}
	if file["tun!"].(map[string]any)["enable"] != false {
		t.Fatalf("file snapshot mutated: %#v", file["tun!"])
	}
}
