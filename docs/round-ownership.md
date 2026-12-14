# 回合编排职责边界（issue #3）

本文回答一个问题：**一次对话回合里，哪段代码归 goagent-runtime，哪段归
ai-service**。评审清单可逐条执行（每条给出机器可验的落点）。

## 引擎开关

| 引擎 | 配置 | 实现 | 状态 |
| --- | --- | --- | --- |
| `runtime`（缺省） | `CHAT_ENGINE=runtime` 或不设 | `internal/app/chat/engine_runtime.go`，回合循环由 `goagent-runtime/agentloop.Loop` 驱动 | 收敛形态 |
| `legacy`（回退面） | `CHAT_ENGINE=legacy` | `internal/app/chat/service.go` 的 `runLoopLegacy` + `round.go` | 一个发布周期内保留 |

词表外的 `CHAT_ENGINE` 取值在 `conf.Load` 即 fail-fast（不静默回落）。

## 分界线

**归 goagent-runtime / goagent-kernel（ai-service 不再自维护）：**

| 职责 | 落点 |
| --- | --- |
| 回合循环（模型↔工具往返、终态收敛） | `agentloop.Loop.Run`（`engine_runtime.go` 装配） |
| 回合/工具次数预算（roundguard 判据、强制收尾） | `agentloop.Config.Budget`（`s.budget` 单源） |
| 工具施加与副作用闸（同轮幂等、未注册即拒） | `pipeline.Pipeline` + `sideeffect.Store`（`engine_store.go`） |
| 人工审批闸（挂起/恢复形态） | `agentloop.Config.ApprovalGate`（`runtimeApprovalGate`） |
| 进度快照、历史完整性（verifyHistory fail-closed） | `agentloop` + `rtCheckpoint`（`engine_checkpoint.go`） |
| 取消/队列信号的安全点消费 | `agentloop.Config.Control`（`rtControl`） |
| 会话墙钟、协作接管、停机排水 | `goagent-kernel` deadline/steer/drain（`kernel.go`，两引擎共用） |

**归 ai-service（运维领域编排，两引擎共用或由 runtime 接线承载）：**

| 职责 | 落点 |
| --- | --- |
| SSE 事件词表（上游 `agent_sse.py` 对齐） | `rtEmitter` / `onDelta`（agentloop 事件 → 上游事件映射） |
| 会话持久化（控制台历史、确认卡片、审计） | `engine_checkpoint.go` 投影面（快照 ↔ `v2_session_messages`） |
| 确认流三态判定（permgate 白/黑名单/规则/钥匙） | `checkConfirm`（经 ApprovalGate 调用；`/confirm` 批准路径共用 `executeTool`） |
| 知识库检索、附件、页面上下文、queue/guide 注入 | `runLoopRuntime` 前置 + `rtControl` |
| 上下文窗口/预算裁剪/microcompact/spill | `budget.go`（重建时与 legacy `buildMessages` 同判据复用） |
| 跨副本在途登记（Cancel/Steer 路由） | `runstore.go` + `turnRegistry`（`Stream` 层，引擎无关） |

## 评审清单（逐条可执行）

1. **业务代码不直接驱动模型回合**：除 `llm.Client`（供应商适配，
   `AsRuntimeModel`）与 `agentloop` 外，全仓无 `rtchat.Model.Chat` 调用点——
   `grep -rn "\.Chat(ctx" internal/ --include='*.go' | grep -v _test` 只应命中
   `internal/app/llm/runtime.go`。
2. **预算单源**：`MaxRounds/MaxToolCalls` 只进 `s.budget`（两引擎同参）；
   `grep -rn "MaxToolHops\|MaxToolCalls" internal/app/chat/*.go` 只应命中
   `service.go` 的 budget 构造与 `budget.go` 文档。
3. **确认流单源**：三态判定只在 `checkConfirm`；runtime 引擎经 ApprovalGate
   调用它，legacy 经 `runToolRound` 调用它——`grep -rn "checkConfirm" internal/app/chat/`
   应只有这两处调用点。
4. **回合语义回归**：`go test ./internal/app/chat/ -run 'TestEngine' -count=1`
   ——双引擎对等（工具回合/确认/取消/接管/批量调用/预算截断/多轮历史/用量）。
5. **升级 runtime 后全绿**：`GOWORK=off go test ./internal/... -count=1`。

## 回合语义回归覆盖（issue 验收项）

| 语义 | 测试 | 引擎 |
| --- | --- | --- |
| 预算截断（回合额度封顶、不悬死） | `TestEngineBudgetTruncation` | 双引擎 |
| tool_calls 批量合并（一次多调用全执行全落库） | `TestEngineToolCallsBatchMerge` | 双引擎 |
| 取消传播（在途轮 → cancel 终态 + 事件） | `TestEngineParityCancel`、`TestCrossInstanceCancel` | 双引擎 / runtime 跨副本 |
| 确认流（挂起 → 卡片 → 批准执行） | `TestEngineParityConfirmFlow`、`TestConfirmFlow` 等 | 双引擎 / 缺省 |
| force 接管（steered 终态、不落失败） | `TestEngineParityForceSteer`、`TestCrossInstanceSteer` | 双引擎 / runtime 跨副本 |
| 终态对等（同脚本同终态同持久化形态） | `TestEngineParityToolRoundTrip`、`TestEngineParityMultiTurnHistory`、`TestEngineUsageParity` | 双引擎 |

## 两引擎的已知差异（如实记录，不假装等价）

1. **模型视图的消息形态**：runtime 按 OpenAI 工具协议回放（assistant
   带 `tool_calls` + `role=tool` 结果配对）；legacy 把工具结果改写为
   fence 数据区的 assistant 消息、不回传 tool_calls。注入防护：runtime
   依赖 tool 角色语义，legacy 依赖 fence 包裹。
2. **无进展检测（stalled/warn 回灌）**：legacy 经 `roundguard.Decide` 的
   观察面实现；`agentloop v0.21.1` 未接入该判据，runtime 引擎只受回合/工具
   次数预算约束（`stalled` 终态仅 legacy 可达）。
3. **工具调用总额度的收口形态**：legacy 转强制收尾（forced_final 轮）；
   runtime 在轮中截停（`budget_exhausted`，历史按「未施加」收口）。回合额度
   两引擎都收敛到 `budget_exhausted`（回归测试按词表断言）。
4. **guide 投递时机**：legacy 在每个模型请求边界注入并失败归队；runtime 经
   Control 安全点注入、**已注入的随快照落库**（模型失败不再归队重投），
   未注入的轮末归队——输入不丢，极端情形晚一拍。
5. **在途 steer 的接管输入**：落在模型错误窗口内的 force steer，两引擎都走
   `releaseTurn` 的轮终清理（输入随轮清理；轮边界消费路径由跨副本测试覆盖）。
6. **取消时的正文落库**：模型终答已提交后用户才点取消时，runtime 会先落
   终答再落取消标记（投影面以 `skipFinal` 尽量对齐 legacy「落库前判取消」）；
   工具回合中取消，runtime 的 assistant 占位消息可能不落库（以快照完整性
   为准，取消标记消息仍在）。
7. **系统提示分块**：legacy 按块多条 system 发送；runtime 拼接为单条
   （`agentloop.Config.System` 单串形态）——字节内容一致，条数不同。
8. **存储作用域**：进度快照序号为进程内 CAS；副作用闸每轮一个实例
   （同轮同 callID 幂等，跨轮不共享）。跨副本的在途并发由 Redis
   TurnBackend 挡（`engine_store.go` 文件头有作用域声明与理由——
   sqliteadapter 的 modernc 驱动与本服务 glebarez 注册名冲突，不可同链）。
9. **思考（reasoning）持久化**：runtime 经回合簿记按序回填 assistant
   的 Reasoning 字段；队列错位时宁缺勿错（展示面，不参与协议）。
