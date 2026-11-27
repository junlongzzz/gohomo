#!/usr/bin/env bash
# 在当前目录（解压后的 Gohomo 目录）创建应用菜单入口。
# 不复制任何文件：菜单项直接指向本目录下的 gohomo，数据也保存在本目录的 data/。
set -euo pipefail

if [ "$(id -u)" -eq 0 ]; then
	echo "请以桌面用户身份运行，不要使用 sudo/root；否则菜单项会写到 root 的目录里。" >&2
	exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$SCRIPT_DIR/gohomo"
ICON="$SCRIPT_DIR/icon.png"

if [ ! -f "$BIN" ]; then
	echo "找不到 gohomo: $BIN" >&2
	echo "请把本脚本放在 gohomo 所在目录后运行。" >&2
	exit 1
fi
# 从 Windows 解压过来的二进制可能没有执行位
if [ ! -x "$BIN" ]; then
	chmod +x "$BIN" 2>/dev/null || {
		echo "gohomo 没有执行权限，请手动执行: chmod +x \"$BIN\"" >&2
		exit 1
	}
fi

APPS_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/applications"
mkdir -p "$APPS_DIR"
DESKTOP_FILE="$APPS_DIR/gohomo.desktop"

{
	echo "[Desktop Entry]"
	echo "Type=Application"
	echo "Name=Gohomo"
	echo "Comment=System tray wrapper for Mihomo"
	echo "Exec=\"$BIN\""
	if [ -f "$ICON" ]; then
		echo "Icon=$ICON"
	fi
	echo "Terminal=false"
	echo "Categories=Network;"
	echo "StartupWMClass=gohomo"
	echo "StartupNotify=false"
} >"$DESKTOP_FILE"

# 菜单项只需要普通可读权限，不需要可执行位
chmod 0644 "$DESKTOP_FILE"
update-desktop-database "$APPS_DIR" 2>/dev/null || true

if command -v desktop-file-validate >/dev/null 2>&1; then
	desktop-file-validate "$DESKTOP_FILE" || true
fi

echo "已添加应用菜单项: $DESKTOP_FILE"
echo "程序目录: $SCRIPT_DIR"
echo
echo "下一步：把 Linux 版 mihomo 核心放进 $SCRIPT_DIR/data，"
echo "文件名以 mihomo 开头并确保可执行（chmod +x）。"
echo "移动本目录后需要重新运行此脚本以更新菜单路径。"
