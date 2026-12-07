#!/bin/sh
# 包管理器 postinstall：服务用户、数据目录、systemd reload。
set -e
BIN_DIR=/usr/local/bin
if command -v systemctl >/dev/null 2>&1; then
    if ! id tuxai >/dev/null 2>&1; then
        useradd --system --home /var/lib/tuxai-service --shell /usr/sbin/nologin tuxai 2>/dev/null || true
    fi
    mkdir -p /var/lib/tuxai-service
    chown tuxai:tuxai /var/lib/tuxai-service 2>/dev/null || true
    sed -i "s|__BIN_DIR__|$BIN_DIR|g" /lib/systemd/system/tuxai-service.service 2>/dev/null || true
    systemctl daemon-reload 2>/dev/null || true
fi
exit 0
