# PARITY — ai-service / ai-agent 对标 ai-service / ai-agent

> 状态：✅ 已对标 · 🟡 部分对标（有语义差异，见备注）· ⏸ 刻意不做（附理由）
> 依据：上游 ai-service @ 2026-12 克隆、ai-agent @ 2.0.1-1。

## ai-service vs ai-service

### HTTP API（前缀 /api/v2/ai）

| 上游端点 | 状态 | 备注 |
|---|---|---|
| GET /sessions | ✅ | limit/offset 语义一致 |
| GET /sessions/search | ✅ | keyword 空返回 400 MISSING_KEYWORD；FULLTEXT→LIKE（跨方言） |
| GET /sessions/detail | ✅ | {session, messages} |
| GET /sessions/summary | ✅ | |
| POST /sessions/delete | ✅ | 级联消息/involved agents |
| POST /chat (stream=true) | ✅ | SSE 头/prelude/事件集见下 |
| POST /chat (stream=false) | ✅ | 非流式 JSON（本轮补齐） |
| POST /chat/cancel | ✅ | DB 取消标记 + 事件 |
| POST /confirm | ✅ | 410 CONFIRM_EXPIRED / 404；批准即执行落库 |
| GET/POST /preferences | ✅ | user_preferences upsert |
| GET /health | ✅ | capabilities 8 项 + dependencies{oc_manager,msg_etl,diag_agent,mcp} |
| GET /suggested-questions | ✅ | |
| GET /models | ✅ | 多 LLM 注册（本轮补齐：LLM_EXTRA_YAML + 工厂） |
| GET /metrics · /metrics/recent | ✅ | 聚合自 agent_logs |
| admin/reload | ⏸ | 上游仅存在于 docstring，代码中无此路由 |

### SSE 事件协议

| 上游事件 | 状态 | 备注 |
|---|---|---|
| data prelude {session_id} | ✅ | 首帧 |
| thinking / text / text_done | ✅ | reasoning_content 增量映射 thinking |
| tool_call / tool_result | ✅ | arguments 以 JSON 对象回放 |
| user_confirm | ✅ | confirm_id/type/level/tool/arguments |
| cancel / error / done | ✅ | finish_reason 对齐（stop/length/tool_calls/user_confirm/error/cancel） |
| metrics | ✅ | duration_ms + usage |
| token_usage | ✅ | 本轮补齐（usage 单独事件） |
| keepalive 注释帧 | ✅ | 本轮补齐（: keepalive） |
| tool_call_delta | ⏸ | 上游增量回放参数串；我们聚合后单次回放完整 arguments |
| retrieval / citation / file_output | ⏸ | 上游属 RAG / 文件输出特性，服务端无 RAG 语料索引 |
| plan / step_* / todo_update | ⏸ | 上游多步规划器内部事件，Go 版 ReAct 无此分层 |

### 数据模型（7 表）

| 上游表 | 状态 | 备注 |
|---|---|---|
| v2_sessions / v2_session_messages / v2_session_involved_agents | ✅ | seq 单调 + 行锁；取消标记；confirm LIKE 反查 |
| chat_sessions / user_preferences / agent_logs / agent_memory | ✅ | FULLTEXT→LIKE |

### 工具编排

| 上游能力 | 状态 | 备注 |
|---|---|---|
| ToolRegistry → OpenAI tools | ✅ | {server}_{tool} 命名对齐 |
| ReAct 循环 + 观察截断 | ✅ | 16k 截断（上游 8k，可配） |
| update_memory / list_memories | ✅ | |
| diagnose_machine 等 diag 工具 ×5 | ✅ | diagagent/diaglite REST |
| ocm_* 工具 ×6 | 🟡 | 走 manage-service 原生 REST（上游为 旧系统控制面 tRPC）；patches 无上游 REST，返回说明 |
| ai_metrics_* ×3 | ✅ | 本轮补齐（MsgETL tRPC 客户端，MSG_ETL_BASE_URL 开关） |
| use_skill | ✅ | SKILL.md / frontmatter 发现 |
| run_skill_script（bwrap 沙箱脚本执行） | ⏸ | 服务端无 bubblewrap 依赖；技能脚本由调用方（ai-agent）执行 |
| MCP stdio | ✅ | mcp.json 兼容 |
| MCP SSE / streamable-HTTP | ✅ | 协议实现整体移植自 ai-agent internal/mcp（含重连 + netguard SSRF 防护） |
| page skill 分发（page_name/page_data） | ✅ | 本轮补齐（上下文注入，无独立 page skill 路由） |
| ProjectBaselineProvider（项目基线注入） | ⏸ | 上游懒加载 旧系统控制面 项目规范；Go 版以 config SystemPrompt 承载 |

### 鉴权

| 上游能力 | 状态 | 备注 |
|---|---|---|
| JWT HS256/RS256 + leeway/aud/iss | ✅ | |
| 旧系统控制面 claims（login_name/full_name/user_type/id）+ sub/name 回退 | ✅ | |
| 提取顺序：配置头→Authorization→query token | ✅ | Bearer/Token 剥离 |
| pass 过滤器（网关 HMAC X-Identity-Signature） | ✅ | 本轮补齐（AUTH_METHODS=pass，PASS_SIGN_SECRET） |
| QueryJWTSecret（上游密钥解析） | ⏸ | 由 PERMISSION_PROVIDER_URL 预留；manage-service 体系下发静态 AUTH_JWT_SECRET |

### LLM

| 上游能力 | 状态 | 备注 |
|---|---|---|
| 多 LLM 注册（dependence.llms[]） | ✅ | LLM_EXTRA_YAML（YAML 数组）+ 默认 provider |
| 工厂 exact→prefix→default | ✅ | deep_think 请求选择标记 deep_think 的模型 |
| openai SDK 语义（流式 + tools + usage） | ✅ | OpenAI 兼容线协议 |
| anthropic / google-genai 原生 SDK | ⏸ | 上游三者实为同一 OpenAI 兼容客户端形态；非 OpenAI 协议网关由上游网关层承担 |
| enable_reasoning_content（DeepSeek R1） | ✅ | reasoning_content 全链路 |

### 集成

| 上游能力 | 状态 | 备注 |
|---|---|---|
| DiagAgentClient + diaglite | ✅ | ops-mate 并入本仓库 cmd/ |
| 旧系统Client | 🟡 | 改为 manage-service REST（去 tRPC，遵循“直接重写”决策） |
| MsgEtlClient（tRPC msg_etl.Metrics/*） | ✅ | 本轮补齐 |
| WeCom IM 网关（WebSocket 通道） | ⏸ | 需企业微信机器人凭据与外部回调域名；能力开关恒 disabled，配置面已保留 |
| Redis（confirm TTL / 会话缓存） | ✅ | ENABLE_REDIS 时 confirm 走 Redis GETDEL（TTL 600s，键 ai:user_confirm:{id}）；否则内存 |

## ai-agent vs ai-agent

| 域 | 状态 | 备注 |
|---|---|---|
| 包结构（agent/llm/mcp/sandbox/shell/skills/tools/ui/terminal/session/permissions/memory/config/net) | ✅ | 忠实移植 |
| 入口与子命令（sandbox-apply / 弃用子命令 / flags） | ✅ | 二进制改名 ai-agent |
| platform 标识 + EnvPrefix | ✅ | AI_*；构建期可注入，默认运行时按 /etc/os-release |
| OpenCloudOS 硬编码 prompt | ✅ | 改为发行族自适应（apt/dnf/yum），ubuntu/debian 补齐 |
| 沙箱（bwrap/Landlock/seccomp + sandbox-apply） | ✅ | darwin 桩补齐（上游无 darwin 构建） |
| MCP 客户端（stdio/SSE/HTTP + ssrfguard） | ✅ | 服务端反向复用该实现 |
| 技能（4 级发现 + use_skill） | ✅ | configs/ai_agent/skills |
| LLM（OpenAI 兼容流式 + 兼容模式） | ✅ | api_key ${VAR} 插值为本轮新增 |
| 打包 | ✅ | SRPM（上游仅声明无实现）→ deb/rpm（nfpm）+ install.sh |
| ui/agent_message.go 演示文案（opencloudos.iso） | ✅ | 本轮泛化 |

## 测试与验证基线

- ai-service：15 包单测 + fake-upstream SSE 冒烟（工具两轮/取消/401/metrics/会话详情）
- ai-agent：全包测试（darwin 全绿）；Linux 行为由 CI 矩阵（ubuntu 22.04/24.04 + debian 12/13 + rocky9 + release 构建）覆盖
