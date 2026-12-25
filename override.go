package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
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
# 旧版 gohomo.yaml 的内联 core-override 已废弃并会自动迁移到本文件；迁移后以本文件为准。
# 保存后程序会自动重启核心使其生效。
#
# Core config override (optional).
# Contents are deep-merged into the core config; paste Mihomo config as-is, no indentation needed.
# Legacy inline core-override in gohomo.yaml is deprecated and migrated here automatically.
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

// overrideFileState 描述独立覆写文件当前的状态
type overrideFileState struct {
	exists bool
	raw    []byte
	parsed map[string]any
}

// inspectOverrideFile 读取并解析指定路径的覆写文件。
// 不存在、空文件、纯注释、空映射都返回 parsed=nil（视为没有这一层）；
// 语法错误、顶层不是 mapping、或包含多个 YAML 文档均返回错误
func inspectOverrideFile(path string) (overrideFileState, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return overrideFileState{}, nil
	}
	if err != nil {
		return overrideFileState{}, err
	}
	parsed, err := parseOverrideBytes(raw)
	if err != nil {
		return overrideFileState{}, err
	}
	return overrideFileState{exists: true, raw: raw, parsed: parsed}, nil
}

// parseOverrideBytes 解析覆写文件内容；空文件、纯注释、空映射统一返回 nil
func parseOverrideBytes(raw []byte) (map[string]any, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var override map[string]any
	if err := decoder.Decode(&override); err != nil {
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
		if err := decoder.Decode(&extra); err != nil {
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

// readCoreOverrideFile 读取独立覆写文件
func readCoreOverrideFile() (map[string]any, error) {
	state, err := inspectOverrideFile(coreOverrideFilePath)
	if err != nil {
		return nil, err
	}
	return state.parsed, nil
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

// migrateInlineCoreOverride 把旧版写在 gohomo.yaml 里的内联 core-override 迁移到独立覆写文件。
// 仅在独立文件不存在或为空（空文件、纯注释、空映射）时自动迁移；
// 独立文件已有内容时不做自动合并（覆写操作符无法安全合并），保留内联兼容读取并记录日志。
// 返回 true 表示 gohomo.yaml 已被改写，调用方需要重新解析配置。
func migrateInlineCoreOverride(appConfigPath, overrideFilePath string) (bool, error) {
	raw, err := os.ReadFile(appConfigPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false, err
	}
	if len(doc.Content) == 0 {
		return false, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return false, nil
	}
	idx := findYAMLKey(root, "core-override")
	if idx < 0 {
		return false, nil
	}

	valNode := root.Content[idx+1]
	inlineEmpty := isEmptyYAMLNode(valNode)
	if !inlineEmpty && valNode.Kind != yaml.MappingNode {
		return false, fmt.Errorf("core-override must be a mapping")
	}

	target, err := inspectOverrideFile(overrideFilePath)
	if err != nil {
		// 现有覆写文件非法：不覆盖，交给正常读取路径记录错误
		return false, err
	}
	targetEmpty := !target.exists || len(target.parsed) == 0
	if !inlineEmpty && !targetEmpty {
		log.Printf("Both core-override in %s and %s have content; skipping automatic migration, please merge them manually and remove core-override from %s\n",
			filepath.Base(appConfigPath), filepath.Base(overrideFilePath), filepath.Base(appConfigPath))
		return false, nil
	}

	// 先写独立覆写文件，再改 gohomo.yaml；第二步失败时回滚第一步
	var rollbackOverride func()
	if !inlineEmpty {
		content, err := encodeOverrideValue(valNode)
		if err != nil {
			return false, err
		}
		newContent := content
		if target.exists {
			newContent, err = mergeIntoEmptyOverrideFile(target.raw, content)
			if err != nil {
				return false, err
			}
		} else {
			header := []byte("# 从 gohomo.yaml 的 core-override 自动迁移 / migrated from gohomo.yaml core-override\n")
			newContent = append(header, content...)
		}
		if err := writeFileAtomic(overrideFilePath, newContent, filePerm(overrideFilePath)); err != nil {
			return false, err
		}
		if target.exists {
			rollbackOverride = func() {
				_ = writeFileAtomic(overrideFilePath, target.raw, filePerm(overrideFilePath))
			}
		} else {
			rollbackOverride = func() { _ = os.Remove(overrideFilePath) }
		}
	}

	// 从 gohomo.yaml 删除 core-override 键
	root.Content = append(root.Content[:idx], root.Content[idx+2:]...)
	newAppConfig, err := encodeYAML(&doc)
	if err != nil {
		if rollbackOverride != nil {
			rollbackOverride()
		}
		return false, err
	}
	if err := writeFileAtomic(appConfigPath, newAppConfig, filePerm(appConfigPath)); err != nil {
		if rollbackOverride != nil {
			rollbackOverride()
		}
		return false, err
	}
	return true, nil
}

// mergeIntoEmptyOverrideFile 把新的覆写内容写入一个已存在但为空的覆写文件。
// 纯注释/空白文件追加内容以保留注释；空映射（{}）替换映射内容
func mergeIntoEmptyOverrideFile(existingRaw, newContent []byte) ([]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(existingRaw))
	var doc yaml.Node
	err := dec.Decode(&doc)
	if errors.Is(err, io.EOF) || len(doc.Content) == 0 {
		// 只有注释或空白：追加，保留原有注释
		out := append([]byte{}, existingRaw...)
		if len(out) > 0 && !bytes.HasSuffix(out, []byte("\n")) {
			out = append(out, '\n')
		}
		return append(out, newContent...), nil
	}
	if err != nil {
		return nil, err
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || len(root.Content) != 0 {
		return nil, errors.New(coreOverrideFileName + " is not empty")
	}
	var newDoc yaml.Node
	if err := yaml.Unmarshal(newContent, &newDoc); err != nil {
		return nil, err
	}
	if len(newDoc.Content) == 0 || newDoc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("invalid migrated override content")
	}
	root.Content = newDoc.Content[0].Content
	return encodeYAML(&doc)
}

// encodeOverrideValue 把 gohomo.yaml 中 core-override 的值节点编码成独立文件内容。
// 优先按 yaml.Node 编码以保留注释与键顺序；含 YAML 别名时回退到 map 往返
func encodeOverrideValue(node *yaml.Node) ([]byte, error) {
	if !containsAlias(node) {
		return encodeYAML(node)
	}
	var m map[string]any
	if err := node.Decode(&m); err != nil {
		return nil, err
	}
	return encodeYAML(m)
}

func containsAlias(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode {
		return true
	}
	for _, c := range n.Content {
		if containsAlias(c) {
			return true
		}
	}
	return false
}

// encodeYAML 以 2 空格缩进编码 YAML 节点或普通值
func encodeYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeFileAtomic 先写临时文件再改名，避免写到一半留下损坏的配置。
// 临时文件统一放在 data/tmp（目标不在 data 目录时退回目标同目录）
func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(tempDirFor(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// filePerm 返回文件当前权限；文件不存在时使用 0644
func filePerm(path string) fs.FileMode {
	if info, err := os.Stat(path); err == nil {
		return info.Mode().Perm()
	}
	return 0644
}
