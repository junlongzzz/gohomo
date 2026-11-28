package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

// coreOverrideFileName 独立覆写文件名。
// 与核心配置主体 config.yaml 配对：config.yaml 是主体（订阅产物或手工维护），
// 本文件是叠加在它上面的覆写层。路径固定为 data 目录，不随核心配置的搜索路径变化。
const coreOverrideFileName = "config.override.yaml"

// coreOverrideFileTemplate 托盘首次打开覆写文件时写入的模板。
// 全部是注释，解析结果为空：仅创建文件不会触发核心重启
const coreOverrideFileTemplate = `# 核心配置覆写（可选）
# 本文件内容会深度合并进核心配置 data/config.yaml；
# 可以直接粘贴 Mihomo 配置原文，无需缩进。
# 与 gohomo.yaml 的 core-override 同时存在时，本文件优先（同名键）。
# 保存后程序会自动重启核心使其生效。
#
# Core config override (optional).
# Contents are deep-merged into the core config; paste Mihomo config as-is, no indentation needed.
# Takes precedence over the inline core-override in gohomo.yaml on duplicate keys.
# The core restarts automatically after saving.
#
# 示例 / Example:
# mixed-port: 7895
# dns:
#   ipv6: false
# rules+:
#   - DOMAIN-SUFFIX,google.com,Proxy
`

var coreOverrideFilePath string // 独立覆写文件路径，initAppConfig 中初始化

// readCoreOverrideFile 读取独立覆写文件。
// 不存在、空文件、纯注释、空映射都返回 nil（视为没有这一层）；
// 语法错误、顶层不是 mapping、或包含多个 YAML 文档均返回错误
func readCoreOverrideFile() (map[string]any, error) {
	raw, err := os.ReadFile(coreOverrideFilePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var override map[string]any
	if err = decoder.Decode(&override); err != nil {
		if errors.Is(err, io.EOF) {
			// 空文件 / 纯注释
			return nil, nil
		}
		return nil, err
	}
	// yaml.Unmarshal 会静默忽略第二个文档，用户粘贴多段内容时只会生效第一段。
	// 这里显式拒绝，避免"看起来写了却没生效"；文件尾部单独的 --- 会产生空文档（nil），不算多文档
	var extra any
	for {
		if err = decoder.Decode(&extra); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if extra != nil {
			return nil, errors.New(coreOverrideFileName + " must contain a single YAML document")
		}
	}
	if len(override) == 0 {
		// 空映射（如内容只有 {}）与空文件等价，统一为 nil，
		// 避免"空文件 ↔ {}"之间无意义的快照差异触发核心重启
		return nil, nil
	}
	return override, nil
}

// ensureCoreOverrideFile 确保覆写文件存在，供托盘「编辑覆写」使用。
// 只在缺失时写入纯注释模板，绝不覆盖用户已有内容
func ensureCoreOverrideFile() error {
	info, err := os.Stat(coreOverrideFilePath)
	if err == nil {
		if info.IsDir() {
			return fmt.Errorf("%s is a directory, not a file", coreOverrideFilePath)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.WriteFile(coreOverrideFilePath, []byte(coreOverrideFileTemplate), 0644)
}

// initCoreOverridePath 初始化覆写文件路径，必须在任何 parseAppConfig 之前调用
func initCoreOverridePath() {
	coreOverrideFilePath = filepath.Join(dataDir, coreOverrideFileName)
}
