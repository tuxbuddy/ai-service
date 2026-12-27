# 诊断评测与盲测

评测使用内嵌的公开合成故障集。每次运行记录模式、输入集、模型版本、推理配置和失败用例。比较模型时请固定这些条件。更改提示词或筛选样本后单独留档。

| 模式 | 模型能看到什么 | 用途 |
| --- | --- | --- |
| `fake` | 无模型，脚本按期望结果生成结论 | CI 校验数据、渲染、引用校验、判分及报告。任何用例不通过会返回失败。 |
| `llm` | 包括场景现象、环境、故障注入方式、预设和渲染证据 | 保留兼容的带提示基线，可能包含诊断线索。 |
| `blind` | 观测编号、资源代号、时间、指标名、质量、单位、窗口与有效的标量值 | 检查真实模型面对观测时的归因、拒答和引用能力。报告包含 `prompt_version`。 |

## 复跑

```bash
mkdir -p logs
go run ./cmd/diageval -mode fake -out logs/replay.json -coverage-out logs/replay-coverage.json

# 运行环境需提供专用于评测的 DIAGEVAL_LLM_API_KEY，命令中不写密钥。
go run ./cmd/diageval -mode blind \
  -llm-base-url http://127.0.0.1:18090/v1 -llm-model "$EVAL_MODEL" \
  -llm-timeout 120s -out logs/blind.json -md logs/blind.md \
  -coverage-out logs/blind-coverage.json -coverage-md logs/blind-coverage.md
```

模型模式会向指定的兼容服务发送内容。盲测不读取通用 `OPENAI_API_KEY`。默认使用内嵌夹具，指定 `-corpus` 前应另外审查字段。指标名、标量字符串和时间本身可能泄露数据，不要使用未经脱敏的现场内容。一次只发送一个样本，资源代号只在本题内有效。记录模型名不能代替固定权重摘要，调整采样或使用答案缓存也要单列。

## 如何读报告

- 单条结论必须提供可用的 `conclusion` 结构，并引用输入中的编号。未给出结构化结论时，不会把输入证据补成模型引用。接口失败和无法解析的输出计入 `execution_errors`，保留在原来的正负样本分母中。
- 正向用例要求根因命中、结论合格、实际引用覆盖至少一半的关键有效证据。`reference_supported` 是基于夹具和引用的机械交叉核对。对因果关系和动作安全性的判断仍需人工复核。
- `incorrect_attributions` 统计负样本中明确说中了不该断言的诱因，以及与参考答案不符且未明确拒答的非空归因。`false_positives` 单独统计前一项，两者有交集。别名匹配可能有误，逐例查看 `root_cause_status`、判定依据和原始结论。
- 应拒答的用例要求有效的 `blocked` 结论，使用“证据不足，无法归因”等明确拒答语句。只写 `blocked` 又给出另一项根因会失败。应存疑的用例要求 `unverified`，并以存疑措辞指出待复核的方向。正向判断、负样本拒答和存疑分别统计。
- 模型模式运行完成不会因低分自动返回失败。以 `passed / corpus_size` 和逐例失败原因判断质量。覆盖矩阵只记录本次执行的列，区分 `live_mode=llm` 与 `live_mode=blind`，保留缺失列的 `not_run`。
- 真实故障注入需要另存目标、负载、原始计数器以及处理前后时间窗。端到端还要核对发现、定位、采集、分析、规划、审批、执行和验证各环节。只为有完整记录的类别登记，单类成功不外推。用同一人两次均判断正确的手工与辅助任务计算节时，样本不足时明确标为未测。

[当前内嵌夹具覆盖矩阵](eval-coverage.md)只展示离线管线的确定性基线。
