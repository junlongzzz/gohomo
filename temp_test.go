package main

import (
	"os"
	"path/filepath"
	"testing"
)

func setupTestTempDir(t *testing.T) string {
	t.Helper()
	oldDataDir, oldTempDir := dataDir, tempDir
	t.Cleanup(func() {
		cleanupTempDir()
		dataDir, tempDir = oldDataDir, oldTempDir
	})
	dataDir = t.TempDir()
	tempDir = ""
	initTempDir()
	return dataDir
}

func TestInitTempDirAndCleanup(t *testing.T) {
	dir := setupTestTempDir(t)
	if tempDir != filepath.Join(dir, tempDirName) {
		t.Fatalf("tempDir = %q; want %q", tempDir, filepath.Join(dir, tempDirName))
	}

	// 只读预览文件在 Windows 下带只读属性，清理时也必须能删掉
	preview := filepath.Join(tempDir, configPreviewFileName)
	if err := os.WriteFile(preview, []byte("a"), 0444); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(preview, 0444)
	// 旧版本按次生成的预览文件也应一并清理
	legacy := filepath.Join(tempDir, "config-preview-old.yaml")
	if err := os.WriteFile(legacy, []byte("old"), 0444); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(legacy, 0444)
	other := filepath.Join(tempDir, "config.yaml.staging")
	if err := os.WriteFile(other, []byte("b"), 0644); err != nil {
		t.Fatal(err)
	}

	// 只清理预览文件时，其他临时文件保留
	cleanupPreviewFiles()
	if _, err := os.Stat(preview); !os.IsNotExist(err) {
		t.Fatalf("preview not removed: %v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy preview not removed: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("non-preview file should remain: %v", err)
	}

	// 全量清理删除目录内所有内容
	cleanupTempDir()
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temp dir not empty after cleanup: %v", entries)
	}
}

func TestTempDirFor(t *testing.T) {
	dir := setupTestTempDir(t)

	inside := filepath.Join(dir, "gohomo.yaml")
	if got := tempDirFor(inside); got != tempDir {
		t.Fatalf("tempDirFor(inside) = %q; want %q", got, tempDir)
	}
	outside := filepath.Join(t.TempDir(), "other.yaml")
	if got := tempDirFor(outside); got != filepath.Dir(outside) {
		t.Fatalf("tempDirFor(outside) = %q; want %q", got, filepath.Dir(outside))
	}
}

func TestWriteCoreConfigPreview(t *testing.T) {
	dir := setupTestTempDir(t)
	oldCoreConfigPath := coreConfigPath
	t.Cleanup(func() { coreConfigPath = oldCoreConfigPath })

	src := filepath.Join(dir, "config.yaml")
	content := "mixed-port: 7890\n"
	if err := os.WriteFile(src, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	coreConfigPath = src

	p1, err := writeCoreConfigPreview()
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(tempDir, configPreviewFileName)
	if p1 != wantPath {
		t.Fatalf("preview path = %q; want %q", p1, wantPath)
	}
	raw, err := os.ReadFile(p1)
	if err != nil || string(raw) != content {
		t.Fatalf("preview content = %q, %v", raw, err)
	}
	info, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0200 != 0 {
		t.Fatalf("preview should be read-only, mode=%v", info.Mode())
	}

	// 再次生成仍使用同一个固定文件，内容更新且不产生额外文件
	newContent := "mixed-port: 7895\n"
	if err := os.WriteFile(src, []byte(newContent), 0644); err != nil {
		t.Fatal(err)
	}
	p2, err := writeCoreConfigPreview()
	if err != nil {
		t.Fatal(err)
	}
	if p2 != p1 {
		t.Fatalf("preview path changed: %q -> %q", p1, p2)
	}
	raw, err = os.ReadFile(p2)
	if err != nil || string(raw) != newContent {
		t.Fatalf("updated preview content = %q, %v", raw, err)
	}
	if info, err = os.Stat(p2); err != nil || info.Mode().Perm()&0200 != 0 {
		t.Fatalf("preview should remain read-only: mode=%v err=%v", info.Mode(), err)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != configPreviewFileName {
		t.Fatalf("temp dir should contain only the fixed preview: %v", entries)
	}
}

func TestCoreConfigStagingPathUsesTempDir(t *testing.T) {
	dir := setupTestTempDir(t)
	oldSubscriptionConfigPath := subscriptionConfigPath
	t.Cleanup(func() { subscriptionConfigPath = oldSubscriptionConfigPath })

	subscriptionConfigPath = filepath.Join(dir, "config.yaml")
	got := coreConfigStagingPath()
	if filepath.Dir(got) != tempDir {
		t.Fatalf("staging path = %q; want dir %q", got, tempDir)
	}
}

func TestWriteFileAtomicUsesTempDir(t *testing.T) {
	dir := setupTestTempDir(t)
	target := filepath.Join(dir, "gohomo.yaml")
	if err := writeFileAtomic(target, []byte("a: 1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != "a: 1\n" {
		t.Fatalf("target content = %q, %v", raw, err)
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temp dir should be empty after atomic write: %v", entries)
	}
}
