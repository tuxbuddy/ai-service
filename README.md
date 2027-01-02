# ai-service

终端 AI 基础服务：AI 对话（OpenAI 兼容
SSE 流式）、工具编排（ReAct 循环）、机器记忆、监控诊断集成、MCP、技能。
基于 oekit + CloudWeGo Hertz，单二进制 + 默认 SQLite 即可运行，
Ubuntu / Debian / CentOS / Rocky / OpenCloudOS 多发行版支持。

> **产品定位**：**Linux 智能诊断服务**（TuxBuddy AI 产品线）——证据驱动的系统故障诊断、根因分析与修复建议。组织定位见 [TuxBuddy#8](https://github.com/TuxBuddy/TuxBuddy/issues/8)。

诊断链路以 `cmd/diaglite`（任务网关）、`cmd/diagagent`（多轮诊断）两个二进制
随本仓库分发，实现位于 `internal/diag`。

[诊断评测与盲测](docs/diagnosis-evaluation.md)说明了脚本回放、带提示基线、仅给观测值的盲测和真实演练各自能验证什么。

模型输出可以提出待复核的诊断或说明证据不足。只有完整展示并有效的观测可支撑归因，模型自行标记 `verified` 会被拒收。系统保留原始结论，拒答与不合格的回答不自动进入案例根因和计划。诊断与评测会核对明确的数值方向、采样顺序和退出码标注，详见[观测冲突与复核步骤](docs/diagnosis-evaluation.md#如何读观测冲突)。

## 功能域

| 域 | 说明 |
|---|---|
| 会话 / 消息 | v2_sessions / v2_session_messages（seq 单调、取消标记、关键词检索），SQLite / MySQL / PostgreSQL；`title` 为首问生成的短标题（列表展示），`summary` 只服务上下文压缩 |
| 聊天 | `POST /api/v2/ai/chat` SSE 流式（thinking/text/tool_call/tool_result/user_confirm/cancel/metrics/done，data prelude 开场） |
| LLM | OpenAI 兼容 `/chat/completions`（流式增量 + tool_calls 合并），temperature/max_tokens 可配 |
| 工具编排 | ReAct 循环（max_tool_hops 上限、观察截断 16k）、工具确认流（user_confirm + POST /confirm，TTL 600s） |
| 内置工具 | `manage_update_memory` / `manage_list_memories`（机器记忆）、`manage_use_skill`（技能）、`manage_read_spill`（溢出取回）、`manage_confirm_probe`（确认演练） |
| diag 工具 | `manage_diagnose_machine` / `manage_get_diagnosis_session` / `manage_list_recent_diagnosis_sessions` / `manage_list_diagnosis_presets` / `manage_search_diagnosis_kb`（需 DIAGAGENT_BASE_URL） |
| manager 工具 | `manage_list_instance_ips` / `manage_describe_instance` / `manage_list_instance_packages` / `manage_list_instance_system_args` / `manage_list_instance_patches` / `manage_list_metrics_meta` / `manage_list_projects` / `manage_list_instances`（对齐 manage-service REST，需 MANAGER_BASE_URL；ip→agent_id 经 quick-search 解析） |
| 命名词形 | 内置工具统一 `manage_` 前缀（MCP 工具为 `{server}_{tool}` 动态名）；改名前的裸名 / `ocm_*` / `ai_*` 在执行面自动归一，`GET /tools` 只列现名 |
| MCP | Claude Desktop 兼容 `mcp.json`（stdio 传输），工具以 `{server}_{tool}` 注册；`GET /tools` 输出工具目录（kind/read_only/needs_confirm） |
| 知识库检索 | 语料目录 → 分块 → BM25（中文二元词）；`enable_retrieval` 命中时回传 `retrieval`/`citation` 事件并把检索结果注入本轮输入（不落用户消息） |
| 附件 | `POST /api/v2/ai/attachments`（multipart，≤10MB）：文本类解析原文、图片/二进制只标记；`attachment_ids` 随对话提交，正文只进本轮 LLM 输入 |
| 会话治理 | `POST /sessions/rename`（≤64 字）；侧栏置顶/导出 Markdown 由控制台本地实现 |
| 技能 | `~/.ai_agent/skills/` 等目录发现（SKILL.md / frontmatter 单文件）；`type: always` 注入系统提示 |
| 诊断网关 | `cmd/diaglite`（任务网关/内置 RAG/ansible\|manage\|tms 后端，:8787）+ `cmd/diagagent`（多轮 LLM 诊断，:8788） |
| 鉴权 | JWT HS256/RS256（旧系统控制面 claims 兼容 login_name/full_name/user_type/id），路径白名单 |
| 审计 | agent_logs（请求/响应）+ /metrics /metrics/recent 用量聚合 |

## 处置建议与案例归档

启用 Manage 集成并设置 `MANAGER_BASE_URL` 后，`manage_list_evidence` 按项目、资源和证据类型检索，`manage_get_evidence` 按编号查详情。`manage_suggest_remediation` 接受已完成的 `diagnosis_task_id` 或已关联诊断的 `alert_id`。三项工具都使用当前用户凭据，且只读。建议仅列出同一资源上可以核对的发现。创建计划、审批和安装都在 Manage 中完成。

自动归档需在两端配置同一枚独立随机凭据 `REMEDIATION_CASE_TOKEN`，长度至少 32 个字符。仅向 Manage 设置 `REMEDIATION_CASE_BASE_URL`，指向受信任的 AI 服务内部地址。凭据只用于 `POST /api/v1/incident-cases/remediation`，不能代替用户身份读取案例。未配置凭据时此写入路径关闭。

Manage 复评后提交项目、计划、评估及证据编号、数量和结论。案例以项目与计划编号幂等归档，来源为 `remediation`。归档不含节点名、脚本、执行输出和凭据。查询时带上用户令牌和 `project_id`，AI 服务会请 Manage 重新核对该用户的项目权限。缺少项目、无权访问或无法确认权限时不返回处置案例。`verified` 只说明版本与基线复评通过。判断业务是否恢复，还需要复核告警和业务指标。

## 快速开始

需要 Go 1.27.5 或更高版本（见 [go.mod](go.mod)）、Make、OpenSSL 和 curl。以下命令用于当前分支的本机验证，默认使用 SQLite。请在独立的工作目录中运行，不要复用已有数据库或上游模型配置。

```bash
make build VERSION=local  # 生成 bin/ai-service、bin/diaglite 和 bin/diagagent
# 仅启动服务端。临时密钥只在这个进程内使用。
SERVER_HOST=127.0.0.1 SERVER_PORT=8080 SERVER_MODE=release \
  AUTH_JWT_SECRET="$(openssl rand -hex 48)" ./bin/ai-service
```

在另一个终端运行 `curl -fsS http://127.0.0.1:8080/healthz` 检查进程存活，运行 `curl -fsS http://127.0.0.1:8080/readyz` 检查数据库就绪，运行 `curl -fsS http://127.0.0.1:8080/version` 查看构建版本，运行 `curl -fsS http://127.0.0.1:8080/status` 查看服务状态、能力与依赖配置。按 Ctrl+C 退出。健康检查通过只表示服务可访问。正式部署应保管固定的鉴权配置，并按需配置获准的模型和诊断能力。

历史标签 v0.3.0 的 Makefile 将 `-trimpath` 传给了链接器。在该标签上单独验证服务端时，可直接运行 `go build -trimpath -ldflags "-X main.version=v0.3.0 -X main.commit=$(git rev-parse HEAD)" -o bin/ai-service ./cmd/server`，保留原标签。

配置：`cp etc/config.yaml.example etc/config.yaml`（或按环境使用 `etc/config-{env}.yaml`，`CONFIG_ENV` 缺省 `local`；也可用 `CONFIG_PATH` 指定显式路径——显式路径缺失/不可读时启动直接报错（fail-fast），只有约定路径 `etc/` 允许缺省），优先级为环境变量 > YAML > 内置默认，或全部走环境变量：

| 变量 | 说明 | 默认 |
|---|---|---|
| `SERVER_PORT` | 监听端口 | 8080 |
| `DB_DRIVER` | sqlite / mysql / postgres | sqlite |
| `AUTH_JWT_SECRET` | JWT 密钥（release 模式必填） | 空（dev 无鉴权，告警） |
| `LLM_BASE_URL` / `LLM_API_KEY` / `LLM_MODEL` | OpenAI 兼容上游 | 空=对话接口报未配置 |
| `DIAGAGENT_BASE_URL` / `DIAGLITE_BASE_URL` | 诊断集成（启用 diag 工具组） | 空=关闭 |
| `DIAGAGENT_API_TOKEN` | diagagent 独立 Bearer，未设时客户端沿用 `DIAG_AUTH_HEADER`。匿名 diagagent 不输出引用读数 | 空 |
| `DIAG_READINGS_BASE_URL` | 只读复核用的 Manage 根地址，见[引用说明](docs/diagnosis-evaluation.md#复核引用读数) | 空时复用已配置的 `DIAG_EVIDENCE_BASE_URL` |
| `MANAGER_BASE_URL` / `MANAGER_TOKEN` | 管控面集成（启用 manage_* 工具） | 空=关闭 |
| `AGENT_MCP_CONFIG_FILE` | mcp.json 路径 | `~/.ai_agent/mcp.json` |
| `AGENT_CORPUS_DIR` | 本地知识库语料目录（.md/.txt/.yaml） | `corpus`（不存在则关闭检索） |
| `AGENT_ATTACHMENT_DIR` | 聊天附件落盘目录 | `data/attachments` |
| `AGENT_SPILL_DIR` | 超预算工具结果溢出存档目录（manage_read_spill 分页取回） | `data/spill` |
| `REDIS_ADDR` + `ENABLE_REDIS=true` | 可选 Redis | 关闭 |

### Nacos 配置中心（可选，缺省关闭）

`NACOS_CONFIG_ENABLED=true` 时启用：启动期从 Nacos dataId 首读远程配置，
整份覆盖当前配置的非敏感字段（远程非零值 > 环境变量 > 本地 YAML），并挂
Listen 热更。口径与 manage-service 一致；缺省关闭 = 零行为变化。

| 变量 | 说明 | 默认 |
|---|---|---|
| `NACOS_CONFIG_ENABLED` | 配置面开关 | `false` |
| `NACOS_CONFIG_ADDR` | Nacos 地址 host:port；开启时为空即启动失败 | — |
| `NACOS_CONFIG_NAMESPACE` / `NACOS_CONFIG_GROUP` | 命名空间 / 分组 | 空 / `DEFAULT_GROUP` |
| `NACOS_CONFIG_DATA_ID` | dataId；缺省 `<APP_NAME>.yaml`（prod 为 `<APP_NAME>-prod.yaml`） | 按口径推导 |
| `NACOS_CONFIG_USERNAME` / `NACOS_CONFIG_PASSWORD` | Nacos 认证 | 空 |
| `NACOS_ENV` | `dev` / `prod`；缺省按 `SERVER_MODE=release` 判 prod | 推导 |
| `NACOS_FIRST_READ_ATTEMPTS` | 首读重试次数；0 = 库缺省 3 次，负数 = 只读一次 | 0 |

- 模板：`etc/nacos-config.yaml.example`（schema 与 `etc/config.yaml` 同形，不含敏感值）；
- prod 环境 dataId 必须以 `-prod` 结尾（不满足启动 fail-fast）；
- 连接参数只走环境变量（远程不能改「从哪读配置」）；
- 敏感值不进 Nacos（`auth.jwt_secret` / `database.password` / `llm.api_key` 等）：
  远程文档里出现敏感键整份拒载，敏感值只走环境变量 / 本地 YAML；
- 首读/解析/校验失败只 warn 并回落本地配置（env + CONFIG_PATH），不阻断启动；
- 运行期热更白名单：`auth.jwt_head_key`、`agent.context_window_turns`、
  `agent.context_budget_tokens`、`agent.session_summary`、`llm.force_final_prompt`
  （消费方每轮现读）；其余字段运行期改了只 warn、需重启生效。

## 布局

```
cmd/server          ai-service 主服务（oekit bootstrap + Hertz）
cmd/diaglite        监控诊断任务网关（原 ops-mate/diaglite）
cmd/diagagent       多轮 LLM 诊断 Agent（原 ops-mate/diagagent）
internal/app/{chat,llm,tools,mcp,skills,session,pref,memory,logstore}
internal/diag       diaglite/diagagent 的实现包
internal/conf       配置加载（oekit YAML 加载：etc/config*.yaml 或 CONFIG_PATH，env 优先）
internal/nacosconf  Nacos 配置面接线（首读 + ConfigWatcher 热更，registry/nacos）
internal/repo/db    gormx 数据层（sqlite / mysql / postgres）
internal/transport  HTTP handler + JWT 中间件
deploy/systemd      服务单元
```

## 多发行版

- 纯 Go 静态二进制（CGO_ENABLED=0），amd64 + arm64
- Docker 多阶段镜像；systemd 单元；`scripts/install.sh`（apt/dnf/yum 通用）
- `make package-deb` / `make package-rpm`（nfpm）
- CI 矩阵：ubuntu 22.04/24.04 + debian 12/13 + rockylinux 9 容器编译冒烟

## 开发

```bash
make test        # 单元测试
make test-race   # 竞态检测
make lint        # golangci-lint
```

## License

内部专有软件，未经授权不得分发。
