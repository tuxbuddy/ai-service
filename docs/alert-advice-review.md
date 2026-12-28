# 单条调度告警的建议与拒答样例

[B04 · #50](https://github.com/tuxbuddy/ai-service/issues/50) · [跨仓评审 #37](https://github.com/tuxbuddy/TuxBuddy/issues/37) · [模型校准 #20](https://github.com/tuxbuddy/ai-service/issues/20)

**2026-12-28 UTC，离线评审。** 下面的时刻、编号和读数都是合成值。此次只增加测试与样例。没有推理、派发任务、修改告警状态或启用新接口。

## 一次请求的边界

Manage 用当前个人会话查出项目 P、告警 A、诊断任务 D 的第 2 次尝试。预览与发送时分别校验可见范围。授权记录、项目、实际 ID、主机和容器的历史绑定、采集来源、入库时间、证据保留期、会话到快照的映射留在服务端。Ark 关系、同步凭据、原文日志、账号、人工判断和评测真值均不进入输入。未找到尝试或不能证实绑定时回到人工路径。

仅 [input.json](../internal/diag/model/testdata/alert-advice/input.json) 是拟提交内容。`attempt-2`、`container-A`、`host-A` 只在本次快照中有效。[Evidence Contract](https://github.com/tuxbuddy/TuxBuddy/blob/main/docs/specs/evidence-contract.md) 的 `resource_id` 使用局部代号，`evidence_id` 按会话重排，回查要同时提供会话和快照。`source=fixture` 明示合成来源。`observed_at` 为窗内最后观测时间，统计范围由半开区间和 `window` 给出。保留原始桶与计数的引用，只出示摘要。实际接入需逐种核定指标、单位和质量，禁止把聚合值当成原始事件。

| 局部编号 | 服务端原始引用 | 09:50 至 10:00 UTC 的已授权摘要 | 解释 |
| --- | --- | --- | --- |
| ev_001 | S2 / E71 | 容器 A 的 `sched.runqlat`，120 次等待的 P95 为 40 ms | 说明发生等待 |
| ev_002 | S2 / E75 | 同容器 `cpu.throttling`，两个读数间增加 94 次 | 支持检查配额，单凭次数无法确定原因 |
| ev_003 | S2 / E89 | 同窗、同宿主的 CPU 平均利用率 38%，60 点 | 削弱整机持续饱和解释，不能排除短时热点。仅当历史从属关系和该宿主指标都可见时提交 |

`cpu.usage` 和 `statistic/samples` 是示例内部的摘要名与标签，未申请公共 kind。四态质量沿用 `valid / stale / unsupported / error`，非有效项保留原因并移除数值。无法证明宿主关联时去掉第三条，重建快照并要求重新预览。不得带着旧引用继续提交。

## 输出怎样核对

[advice.json](../internal/diag/model/testdata/alert-advice/advice.json) 在 `conclusion` 中沿用 [DiagnosisConclusion](../internal/diag/model/conclusion.go)。`claims`、`missing` 和 `next_checks` 只供评审。反证针对“整机持续饱和”的解释。`next_checks` 仅表示查看配额和并发历史的文字选项，前端无执行动作。缺少变更记录，不得归因到某次发布。反馈应追加到本次建议版本，人工补充的并发变更和后窗的观测均单独存储。

[SealObservation](../internal/diag/model/observation.go) 可校验会话内引用及证据质量，禁止模型自称 `verified`。仅靠该方法不能证明历史资源归属、当前权限、因果关系或每条反证与结论的语义。控制面还须逐条核验，不能因一条引用有效就放行整个答复。[blocked.json](../internal/diag/model/testdata/alert-advice/blocked.json) 可对过期快照给出本地拒答。引用过期条目用于说明缺口，不能作肯定判断。

| 输入 | 实际接入时预期的新增推理次数 | 处理结果 |
| --- | --- | --- |
| 显式确认上述预览 | 1 | 引用可回查，建议保留 `unverified` |
| 全部过期或关键证据相互冲突 | 0 | 本地拒答，列明缺失观察和原时刻，保留人工取证 |
| 跨项目请求或生成期间撤权 | 0 或已发 1 | 前者拒绝提交，后者不展示、不缓存给用户、不导出，原请求不得重发 |
| 主机迁移或容器同名重建 | 0 | 拒绝复用旧快照，旧后窗不能用新对象补足 |
| 双击、同键改参或结果未知时重试 | 首次 1，重试 0 | 完全相同返回原请求并重新验权，改参返回冲突，结果未知时先查原请求 |
| 模型超时或缺席 | 超时已发 1，缺席 0 | 标记超时或不可用，人工研判、复测和关闭仍可用，迟到结果不自动展示 |

上述次数是设计约束。旧控制台不请求扩展，旧服务端缺能力时隐藏入口，旧 AI 只返回普通结论时不生成逐条已核验标志。建议开关默认关闭，停用后阻止提交、取消未发送请求并隔离迟到结果。原告警与授权历史独立保留。待 [组织评审](https://github.com/tuxbuddy/TuxBuddy/issues/37) 确认快照保留期、幂等键寿命、逐条证据的关系表示与历史权限复核方式。

## 复验

```sh
go test -count=1 ./internal/diag/model -run '^TestAlertAdvice' -v
go test -race -count=1 ./internal/diag/model
```

[回归](../internal/diag/model/alert_advice_test.go) 固定可见投影，验证真实的结构化结论校验、引用移出、过期时拒绝归因及允许说明缺口。请求去重、撤权、超时、复测与旧客户端兼容仍是跨仓验收项。实际模型须另按[盲测协议](diagnosis-evaluation.md)授权和记分。
