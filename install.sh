#!/bin/bash
set -e

REPO="shiranzby/cftunnelX"
INSTALL_DIR="/usr/local/bin"

OS=$(uname -s | tr A-Z a-z)
ARCH=$(uname -m)
case "$ARCH" in
  x86_64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "不支持的架构: $ARCH"; exit 1 ;;
esac

FILENAME="cftunnelX_${OS}_${ARCH}.tar.gz"
DOWNLOAD_URL="https://github.com/$REPO/releases/latest/download/$FILENAME"
MIRRORS=("https://ghfast.top/" "https://gh-proxy.com/" "https://ghproxy.cn/" "")

echo "正在下载 cftunnelX ($OS/$ARCH)..."
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
download_ok=false
for mirror in "${MIRRORS[@]}"; do
  url="${mirror}${DOWNLOAD_URL}"
  src="${mirror:-GitHub}"
  echo "  尝试: ${src} ..."
  if curl -fsSL --connect-timeout 10 -o "$TMP/$FILENAME" "$url"; then
    download_ok=true; echo "  下载成功"; break
  fi
  echo "  失败，尝试下一个源..."
done
if [ "$download_ok" = false ]; then
  echo "所有下载源均失败，请检查网络后重试"; exit 1
fi

# 若 Release 提供 checksums.txt，强制校验 SHA-256 完整性
CHECKSUM_URL="https://github.com/$REPO/releases/latest/download/checksums.txt"
checksum_ok=false
for mirror in "" "https://ghfast.top/" "https://gh-proxy.com/" "https://ghproxy.cn/"; do
  if curl -fsSL --connect-timeout 10 -o "$TMP/checksums.txt" "${mirror}${CHECKSUM_URL}" 2>/dev/null; then
    expected=$(grep -E "[[:space:]]\*?(\./)?${FILENAME}$" "$TMP/checksums.txt" | awk '{print tolower($1)}' | head -n 1 || true)
    if [ -n "$expected" ]; then
      if command -v sha256sum >/dev/null 2>&1; then
        actual=$(sha256sum "$TMP/$FILENAME" | awk '{print tolower($1)}')
      elif command -v shasum >/dev/null 2>&1; then
        actual=$(shasum -a 256 "$TMP/$FILENAME" | awk '{print tolower($1)}')
      else
        actual=""
      fi
      if [ -n "$actual" ] && [ "$actual" != "$expected" ]; then
        echo "错误: SHA-256 校验失败（期望 $expected，实际 $actual），已中止安装" >&2
        exit 1
      fi
      [ -n "$actual" ] && echo "  SHA-256 校验通过 (${actual:0:12}...)"
      checksum_ok=true
      break
    fi
  fi
done
[ "$checksum_ok" = true ] || echo "  提示: 未获取到 checksums.txt，跳过哈希校验"

tar xzf "$TMP/$FILENAME" -C "$TMP"

SUDO=""
if [ "$(id -u)" -ne 0 ]; then
  if command -v sudo >/dev/null 2>&1; then
    SUDO="sudo"
  else
    echo "错误: 需要 root 权限或 sudo 以安装到 $INSTALL_DIR"; exit 1
  fi
fi
$SUDO mkdir -p "$INSTALL_DIR"
$SUDO install -m 755 "$TMP/cftunnelX" "$INSTALL_DIR/cftunnelX"

# 仅 Linux 预创建 FHS 系统级数据目录（macOS 使用 ~/Library/Application Support/cftunnelX）。
# 安装在 /usr/local/bin 时程序会使用 FHS 路径，不再往二进制目录写 config/ 与 log/。
if [ "$OS" = "linux" ]; then
  $SUDO install -d -m 0700 /etc/cftunnelx
  $SUDO install -d -m 0755 /var/log/cftunnelx /var/lib/cftunnelx/bin /run/cftunnelx
fi

if [ "$("$INSTALL_DIR/cftunnelX" version 2>/dev/null | head -n 1)" ] ; then
  echo "cftunnelX 已安装到 $INSTALL_DIR/cftunnelX"
else
  echo "警告: cftunnelX 已复制到 $INSTALL_DIR/cftunnelX，但自检未通过"
  echo "      请手动执行 $INSTALL_DIR/cftunnelX version 确认"
fi
echo "运行 cftunnelX init 开始配置"
echo "启动管理面板: cftunnelX web   （无图形界面环境默认监听 0.0.0.0:7860，可从局域网访问）"
