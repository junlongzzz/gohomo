package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gen2brain/beeep"
)

// 尝试优雅的结束指定 pid 的进程，如未成功则强制结束
func killProcessGracefully(pid int32) error {
	if pid <= 0 {
		return nil
	}

	p, err := os.FindProcess(int(pid))
	if err != nil {
		return err
	}

	if err = sendShutdownSignal(pid); err != nil {
		log.Printf("send shutdown signal to %d failed, force kill: %v\n", pid, err)
		// 强制结束进程
		if err = p.Kill(); err != nil {
			return err
		}
	}

	// 等退出，超时则强制结束
	if err = waitForProcessExit(pid, 5*time.Second); err != nil {
		log.Printf("graceful shutdown pid %d timeout, force kill\n", pid)
		if err = p.Kill(); err != nil {
			return err
		}
		return waitForProcessExit(pid, 3*time.Second)
	}
	return nil
}

func waitForProcessExit(pid int32, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		if !isPidAlive(pid) {
			// 防止“刚退出又被自启动拉起”
			time.Sleep(100 * time.Millisecond)
			if !isPidAlive(pid) {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	return fmt.Errorf("process %d still alive after %v", pid, timeout)
}

// asInt 把 YAML 解析出的任意值宽松地转成 int，无法转换时返回 0。
// 与原先 cast.ToInt 兼容：兼容数字、可解析的字符串与布尔值
func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int8:
		return int(n)
	case int16:
		return int(n)
	case int32:
		return int(n)
	case int64:
		return int(n)
	case uint:
		return int(n)
	case uint8:
		return int(n)
	case uint16:
		return int(n)
	case uint32:
		return int(n)
	case uint64:
		return int(n)
	case float32:
		return int(n)
	case float64:
		return int(n)
	case bool:
		if n {
			return 1
		}
		return 0
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return int(i)
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return int(f)
		}
	}
	return 0
}

// asBool 把 YAML 解析出的任意值宽松地转成 bool，无法转换时返回 false
func asBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(b))
		return err == nil && parsed
	default:
		return asInt(v) != 0
	}
}

// asString 把 YAML 解析出的任意值转成 string，nil 返回空串
func asString(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprint(s)
	}
}

// 判断文件是否存在
func isFileExist(path string) bool {
	if path == "" {
		return false
	}
	// 仅当能成功 stat 时才视为存在；权限等错误不再误判为存在而走错分支
	_, err := os.Stat(path)
	return err == nil
}

// findCoreExes 在 dir 根目录(跳过子目录)查找所有核心程序,返回完整路径列表。
// 具体匹配规则由平台决定：Windows 为 mihomo*.exe，Linux 为可执行的 mihomo*。
// 只返回文件，名为 mihomo* 的目录一律排除，避免调用方把目录当成核心移动。
// 供数据迁移(迁走全部)与核心初始化(取第一个)共用。
func findCoreExes(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !coreBinaryMatches(entry.Name(), info) {
			continue
		}
		paths = append(paths, filepath.Join(dir, entry.Name()))
	}
	return paths
}

// 显示带确认按钮的消息框，会阻塞当前线程直到用户关闭
func messageBoxAlert(title, content string) {
	messageBox(title, content, false)
}

// 显示带确认和取消按钮的消息框
// 返回值为true表示用户点击了确认按钮，否则为取消按钮
func messageBoxConfirm(title, content string) bool {
	return messageBox(title, content, true)
}

// 发送通知；图标跟随当前代理模式（关闭/系统/TUN 各用对应角标图标）
func sendNotification(message string) {
	var icon any = notificationIconClose
	if cfg := getAppConfig(); cfg != nil {
		switch cfg.ProxyMode {
		case ProxyModeSystem:
			icon = notificationIconSystem
		case ProxyModeTun:
			icon = notificationIconTun
		}
	}
	if err := beeep.Notify(AppName, message, icon); err != nil {
		log.Printf("Failed to send notification: %v\n", err)
	}
}

// 递归合并两个 map
func deepMerge(target map[string]any, other map[string]any) map[string]any {
	for key, value := range other {

		switch v := value.(type) {

		// ===== 对象 =====
		case map[string]any:
			if strings.HasSuffix(key, "!") {
				// 后缀带 ! 的直接覆盖
				k := trimWrap(key[:len(key)-1])
				target[k] = v
				continue
			}

			k := trimWrap(key)

			child, ok := target[k].(map[string]any)
			if !ok {
				child = make(map[string]any)
				target[k] = child
			}

			deepMerge(child, v)

		// ===== 数组 =====
		case []any:
			switch {
			// +xxx 前插
			case strings.HasPrefix(key, "+"):
				k := trimWrap(key[1:])
				if existing, ok := target[k].([]any); ok {
					// 新建切片承载结果，避免 append 就地写入 v 的底层数组（v 来自不可变的覆写快照）
					target[k] = append(append([]any{}, v...), existing...)
				} else {
					// 目标无此数组时，前插退化为整体设置，否则覆写内容会被静默丢弃
					target[k] = v
				}

			// xxx+ 后插
			case strings.HasSuffix(key, "+"):
				k := trimWrap(key[:len(key)-1])
				if existing, ok := target[k].([]any); ok {
					target[k] = append(append([]any{}, existing...), v...)
				} else {
					// 目标无此数组时，后插退化为整体设置
					target[k] = v
				}

			// xxx 覆盖
			default:
				k := trimWrap(key)
				target[k] = v
			}

		// ===== 普通值 =====
		default:
			k := trimWrap(key)
			target[k] = v
		}
	}

	return target
}

// 去掉字符串首尾的 <>
func trimWrap(str string) string {
	if strings.HasPrefix(str, "<") && strings.HasSuffix(str, ">") {
		return str[1 : len(str)-1]
	}
	return str
}
