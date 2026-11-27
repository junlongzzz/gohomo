package main

// terminalCommand 描述托盘「打开」菜单里的一个终端启动项。
// 具体可用的终端由平台文件决定：Windows 提供 PowerShell/cmd，Linux 自动探测。
type terminalCommand struct {
	LabelKey string // i18n 消息 ID
	Name     string // 可执行文件路径
}
