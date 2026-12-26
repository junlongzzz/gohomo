package main

import (
	"strings"

	"github.com/UruhaLushia/sysproxy-go/sysproxy"
)

// formatProxyBypass 将白名单列表转换为当前平台系统代理需要的分隔格式。
// Windows 使用 ";"，GNOME/KDE 使用 ","。
func formatProxyBypass(hosts []string) string {
	return strings.Join(hosts, bypassSeparator)
}

// 获取代理开启状态
func getProxyEnable() bool {
	proxyConfig, err := sysproxy.QueryProxySettings(&sysproxy.Options{})
	if err != nil {
		return false
	}
	return proxyConfig.Proxy.Enable
}

// 获取代理服务器地址
func getProxyServer() string {
	proxyConfig, err := sysproxy.QueryProxySettings(&sysproxy.Options{})
	if err != nil {
		return ""
	}
	return proxyConfig.Proxy.Servers["http_server"]
}

// 获取代理白名单
func getProxyBypass() string {
	proxyConfig, err := sysproxy.QueryProxySettings(&sysproxy.Options{})
	if err != nil {
		return ""
	}
	return proxyConfig.Proxy.Bypass
}

// 设置代理
func setProxy(enable bool, host, port, bypass string) bool {
	var err error
	if enable {
		if bypass == "" {
			// 使用默认白名单
			bypass = formatProxyBypass(defaultBypassHosts)
		}
		err = sysproxy.SetProxy(&sysproxy.Options{
			Proxy:  sysproxy.FormatServer(host, port),
			Bypass: bypass,
		})
	} else {
		err = sysproxy.DisableProxy(&sysproxy.Options{})
	}
	return err == nil
}

// 取消代理
func unsetProxy() bool {
	return sysproxy.DisableProxy(&sysproxy.Options{}) == nil
}
