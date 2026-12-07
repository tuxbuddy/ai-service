#!/usr/bin/env bash
# tuxai-service 安装脚本：适用于 Ubuntu / Debian / CentOS / Rocky / OpenCloudOS 等。
#
# 用法：
#   sudo bash scripts/install.sh                      # 从 ./bin 安装
#   DOWNLOAD_URL=... bash scripts/install.sh          # 先下载再安装（可选 SHA256 校验）
#
# 布局：
#   /usr/local/bin/tuxai-service /usr/local/bin/diaglite /usr/local/bin/diagagent
#   /etc/tuxai-service/config.yaml
#   systemd: tuxai-service.service（可选 DIAGLITE/DIAGAGENT 单元）
set -euo pipefail

PREFIX="${PREFIX:-/usr/local}"
BIN_DIR="$PREFIX/bin"
CONF_DIR="${CONF_DIR:-/etc/tuxai-service}"
DOWNLOAD_URL="${DOWNLOAD_URL:-}"
SHA256="${SHA256:-}"
WITH_DIAG="${WITH_DIAG:-1}"

if [ "$(id -u)" -ne 0 ]; then
  echo "错误：请用 root/sudo 运行本脚本" >&2
  exit 1
fi

repo="$(cd "$(dirname "$0")/.." && pwd)"
tmp_dir="$(mktemp -d /tmp/tuxai-install.XXXXXX)"
trap 'rm -rf "$tmp_dir"' EXIT

download() {
  local dest="$1"
  if [ -n "$DOWNLOAD_URL" ]; then
    echo "==> 下载 $DOWNLOAD_URL/$dest"
    if command -v curl >/dev/null 2>&1; then
      curl -fsSL "$DOWNLOAD_URL/$dest" -o "$tmp_dir/$dest"
    elif command -v wget >/dev/null 2>&1; then
      wget -qO "$tmp_dir/$dest" "$DOWNLOAD_URL/$dest"
    else
      echo "错误：需要 curl 或 wget 之一" >&2
      exit 1
    fi
  else
    if [ ! -x "$repo/bin/$dest" ]; then
      echo "错误：找不到 bin/$dest；先执行 make build 或设置 DOWNLOAD_URL" >&2
      exit 1
    fi
    cp "$repo/bin/$dest" "$tmp_dir/$dest"
  fi
}

download tuxai-service
if [ "$WITH_DIAG" = "1" ]; then
  download diaglite
  download diagagent
fi

if [ -n "$SHA256" ]; then
  echo "==> 校验 sha256"
  echo "$SHA256  $tmp_dir/tuxai-service" | sha256sum -c -
fi

echo "==> 安装到 $BIN_DIR"
install -d -m 755 "$BIN_DIR"
install -m 755 "$tmp_dir/tuxai-service" "$BIN_DIR/tuxai-service"
if [ "$WITH_DIAG" = "1" ]; then
  install -m 755 "$tmp_dir/diaglite" "$BIN_DIR/diaglite" 2>/dev/null || true
  install -m 755 "$tmp_dir/diagagent" "$BIN_DIR/diagagent" 2>/dev/null || true
fi

echo "==> 配置 $CONF_DIR"
install -d -m 750 "$CONF_DIR"
if [ ! -f "$CONF_DIR/config.yaml" ]; then
  install -m 640 "$repo/configs/config.yaml.example" "$CONF_DIR/config.yaml"
  echo "    已生成 $CONF_DIR/config.yaml（请按需修改 AUTH_JWT_SECRET / LLM_* 等）"
else
  echo "    保留已有 $CONF_DIR/config.yaml"
fi

if command -v systemctl >/dev/null 2>&1; then
  echo "==> 安装 systemd 单元"
  sed "s|__BIN_DIR__|$BIN_DIR|g" "$repo/deploy/systemd/tuxai-service.service" \
    > /etc/systemd/system/tuxai-service.service
  systemctl daemon-reload
  systemctl enable tuxai-service.service
  echo "    已启用 tuxai-service.service（启动: systemctl start tuxai-service）"
else
  echo "==> 未检测到 systemd，跳过服务单元安装"
fi

echo "==> 完成。配置: $CONF_DIR/config.yaml，端口默认 18000"
