#!/usr/bin/env bash
# 移除 install-linux.sh 创建的应用菜单项。
# 不会删除程序目录（当前解压目录）。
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
	echo "已移除: $DESKTOP_FILE"
else
	echo "没有找到应用菜单项: $DESKTOP_FILE"
fi

update-desktop-database "$APPS_DIR" 2>/dev/null || true
echo "程序本体（当前解压目录）未删除；如不再需要，请手动删除该目录。"
