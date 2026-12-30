#!/usr/bin/env bash
# 移除 install-linux.sh 创建的应用菜单项，以及程序设置的开机自启动入口。
# 不会删除程序目录（当前解压目录）与其 data 数据。
set -euo pipefail

if [ "$(id -u)" -eq 0 ]; then
	echo "请以桌面用户身份运行，不要使用 sudo/root。" >&2
	exit 1
fi

DATA_HOME="${XDG_DATA_HOME:-$HOME/.local/share}"
APPS_DIR="$DATA_HOME/applications"
DESKTOP_FILE="$APPS_DIR/gohomo.desktop"

if [ -f "$DESKTOP_FILE" ]; then
	rm -f "$DESKTOP_FILE"
	echo "已移除应用菜单项: $DESKTOP_FILE"
else
	echo "没有找到应用菜单项: $DESKTOP_FILE"
fi

# 程序里开启"开机自启动"时写入的 XDG autostart 入口（见 platform_linux.go autoStartFilePath）
CONFIG_HOME="${XDG_CONFIG_HOME:-$HOME/.config}"
AUTOSTART_FILE="$CONFIG_HOME/autostart/gohomo.desktop"

if [ -f "$AUTOSTART_FILE" ]; then
	rm -f "$AUTOSTART_FILE"
	echo "已移除开机自启动: $AUTOSTART_FILE"
else
	echo "没有找到开机自启动项: $AUTOSTART_FILE"
fi

update-desktop-database "$APPS_DIR" 2>/dev/null || true
echo "程序本体（当前解压目录）未删除；如不再需要，请手动删除该目录。"
