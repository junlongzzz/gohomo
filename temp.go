package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
)

const (
	// tempDirName 临时文件目录名，位于 data 目录下。
	// 只读预览、原子写入/订阅替换的中间文件都放在这里，启动与退出时清理
	tempDirName = "tmp"
	// configPreviewFileName 只读预览的固定文件名，始终只保留这一份
	configPreviewFileName = "config.preview.yaml"
	// configPreviewPattern 旧版本按次生成的预览文件命名模式，清理时一并删除
	configPreviewPattern = "config-preview-*.yaml"
)

// initTempDir 初始化临时文件目录并清理上次运行遗留的临时文件
func initTempDir() {
	if dataDir == "" {
		return
	}
	dir := filepath.Join(dataDir, tempDirName)
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Println("Failed to create temp directory:", err)
		return
	}
	tempDir = dir
	cleanupTempDir()
}

// cleanupTempDir 清空临时文件目录的内容（保留目录本身）
func cleanupTempDir() {
	cleanupTempDirMatching(nil)
}

// cleanupPreviewFiles 只清理只读预览文件，避免干扰正在进行的订阅写入
func cleanupPreviewFiles() {
	cleanupTempDirMatching(func(name string) bool {
		if name == configPreviewFileName {
			return true
		}
		ok, _ := filepath.Match(configPreviewPattern, name)
		return ok
	})
}

func cleanupTempDirMatching(match func(name string) bool) {
	if tempDir == "" {
		return
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Println("Failed to read temp directory:", err)
		}
		return
	}
	for _, entry := range entries {
		if match != nil && !match(entry.Name()) {
			continue
		}
		path := filepath.Join(tempDir, entry.Name())
		if !entry.IsDir() {
			// 只读预览文件带只读属性，Windows 下需先去掉只读才能删除
			_ = os.Chmod(path, 0644)
		}
		if err := os.RemoveAll(path); err != nil {
			log.Printf("Failed to remove temp file %s: %v\n", path, err)
		}
	}
}

// tempDirFor 返回目标文件对应临时文件的存放目录：
// 目标位于 data 目录内时统一放到 data/tmp，否则退回目标所在目录（保证同卷原子替换）
func tempDirFor(target string) string {
	if tempDir != "" && isUnderDir(target, dataDir) {
		if err := os.MkdirAll(tempDir, 0755); err == nil {
			return tempDir
		}
	}
	return filepath.Dir(target)
}

func isUnderDir(path, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// writeCoreConfigPreview 把当前核心配置复制到 data/tmp/config.preview.yaml（固定文件），
// 返回其路径。固定文件保证临时目录里不会堆积多份预览；
// 若旧预览正被编辑器占用导致无法替换，则提示用户关闭后重试。
func writeCoreConfigPreview() (string, error) {
	raw, err := os.ReadFile(currentCoreConfigPath())
	if err != nil {
		return "", err
	}
	if tempDir == "" {
		return "", errors.New("temp directory is unavailable")
	}
	if err := os.MkdirAll(tempDir, 0755); err != nil {
		return "", err
	}

	path := filepath.Join(tempDir, configPreviewFileName)

	// 先去掉旧文件的只读属性再删除，避免 Windows 下删不掉只读文件
	_ = os.Chmod(path, 0644)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// 删除失败通常是被编辑器占用（Windows 文件锁），尝试原地覆盖
		if writeErr := os.WriteFile(path, raw, 0644); writeErr != nil {
			return "", fmt.Errorf("preview file is in use by another program, close it and retry: %w", writeErr)
		}
	} else {
		if err := os.WriteFile(path, raw, 0600); err != nil {
			return "", err
		}
	}

	// 只读属性：Linux 下编辑器禁止保存；Windows 下保存会被拒绝或要求另存
	if err := os.Chmod(path, 0444); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// openCoreConfigReadOnly 以只读副本方式打开当前核心配置，避免误改被订阅维护的 config.yaml
func openCoreConfigReadOnly() error {
	path, err := writeCoreConfigPreview()
	if err != nil {
		return err
	}
	if err := shellOpen(path); err != nil {
		_ = os.Chmod(path, 0644)
		_ = os.Remove(path)
		return err
	}
	return nil
}
