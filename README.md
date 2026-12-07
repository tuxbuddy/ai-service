# tuxai-service

终端 AI 基础服务（原 OpenCloudOS AI-Service 的 Go 重写）：AI 对话、工具编排、
监控诊断集成。基于 oekit + CloudWeGo Hertz，单二进制 + 默认 SQLite 即可运行，
Ubuntu / Debian / CentOS / OpenCloudOS 多发行版支持。

> 迁移自 https://gitee.com/OpenCloudOS/ocai-service（Python FastAPI），
> 按 manage-service 的 oekit 基建模式原生化重写；`ops-mate` 的 diaglite / diagagent
> 随本仓库以 `cmd/diaglite`、`cmd/diagagent` 二进制分发。

## 快速开始

要求 Go 1.26+。

```bash
make build            # 产出 bin/tuxai-service bin/diaglite bin/diagagent
make run              # 本地运行（默认 sqlite：data/tuxai-service.db，端口 18000）
```

配置：`cp configs/config.yaml.example configs/config.yaml`，或全部走环境变量
（`SERVER_PORT` / `DB_DRIVER` / `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL` …）。

## 布局

```
cmd/server          tuxai-service 主服务（oekit bootstrap + Hertz）
cmd/diaglite        监控诊断任务网关（原 ops-mate/diaglite）
cmd/diagagent       多轮 LLM 诊断 Agent（原 ops-mate/diagagent）
internal/conf       配置加载（env 优先，CONFIG_PATH YAML 叠加）
internal/app        领域服务（对话 / 工具编排 / 诊断集成 …）
internal/repo/db    gormx 数据层（sqlite / mysql / postgres）
internal/pkg        resp 信封 / BizError / 分页
```

## 多发行版

- 纯 Go 静态二进制（CGO_ENABLED=0），amd64 + arm64
- Docker 多阶段镜像；systemd 单元；`scripts/install.sh` 支持 apt / dnf / yum
- CI 矩阵：ubuntu 22.04/24.04 + debian 12/13 + rockylinux 9 容器编译冒烟

## 开发

```bash
make test        # 单元测试
make test-race   # 竞态检测
make lint        # golangci-lint
```

## License

GPL-2.0（沿用上游 ai-service 许可证）。
