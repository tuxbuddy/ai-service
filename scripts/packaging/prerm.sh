#!/bin/sh
# 包管理器 prerm：数据目录 /var/lib/ai-service 与配置 /etc/ai-service 保留。
if command -v systemctl >/dev/null 2>&1; then
    systemctl stop ai-service.service 2>/dev/null || true
fi
exit 0
