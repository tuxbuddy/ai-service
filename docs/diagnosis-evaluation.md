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

`blind/observations-v3` 只允许待复核和证据不足两种回答，要求按观测值和窗口判断。`observation_rule_version` 表示回答校验规则。比较不同提示时应重新推理。只改校验规则时可对同一批回答重评，需记录输入和输出摘要，并将重评与新推理分开计数。

- 单条结论必须提供可用的 `conclusion` 结构，并引用输入中的编号。未给出结构化结论时，不会把输入证据补成模型引用。接口失败和无法解析的输出计入 `execution_errors`，保留在原来的正负样本分母中。
- 正向用例要求根因命中、结论合格、实际引用覆盖至少一半的关键有效证据。`reference_supported` 是基于夹具和引用的机械交叉核对。对因果关系和动作安全性的判断仍需人工复核。
- 单次模型回答没有独立复核结果。返回 `verified` 的回答保留原状态，在 `unsupported_verifications` 中单列，判为不合格，不能计入通过。即使别名命中，仍需查看引用和失败原因。统计包含交集，切勿将错误数相加作为失败总数。
- 诊断会话和评测共用观测校验。只有完整展示的记录可以被引用。归因至少要引用一条质量为 `valid` 且通过校验的记录。没有可用证据时应以 `blocked` 说明缺失，没有可引用记录时可给出空引用。拒答和不合格的模型回复会保留原文，均不自动写入案例根因或行动计划。独立的人工复核与业务复测仍可更新案例。
- `incorrect_attributions` 统计负样本中明确说中了不该断言的诱因，以及与参考答案不符且未明确拒答的非空归因。`false_positives` 单独统计前一项，两者有交集。别名匹配可能有误，逐例查看 `root_cause_status`、判定依据和原始结论。
- 应拒答的用例要求有效的 `blocked` 结论，使用“证据不足，无法归因”等明确拒答语句。只写 `blocked` 又给出另一项根因会失败。应存疑的用例要求 `unverified`，并以存疑措辞指出待复核的方向。正向判断、负样本拒答和存疑分别统计。
- 模型模式运行完成不会因低分自动返回失败。以 `passed / corpus_size` 和逐例失败原因判断质量。覆盖矩阵只记录本次执行的列，区分 `live_mode=llm` 与 `live_mode=blind`，保留缺失列的 `not_run`。
- 真实故障注入需要另存目标、负载、原始计数器以及处理前后时间窗。端到端还要核对发现、定位、采集、分析、规划、审批、执行和验证各环节。只为有完整记录的类别登记，单类成功不外推。用同一人两次均判断正确的手工与辅助任务计算节时，样本不足时明确标为未测。

[当前内嵌夹具覆盖矩阵](eval-coverage.md)只展示离线管线的确定性基线。[B09 本机盲测](reports/b09/README.md)使用独立的 12 条合成样本，记录 CPU 节流、OOM 与 NFS 写时延的原答、反证和过期误用。原始报告使用 `root-cause-hit/v3`，现行 `root-cause-hit/v4` 识别“未触发”横跨别名起点的否定并按次判断重复提及。相同答复的两版结果分别保存，只计一次推理。

## 分开登记真实故障与完整演练

`-coverage-replay` 在同一批夹具上补跑脚本回放，不增加模型请求。`-coverage-drills` 只读取本地清单和演练产物，校验在调用模型之前完成。演练内容不会进入提示词。仅做离线登记时可用 `-mode fake`，不需要任何模型凭证。

```bash
go run ./cmd/diageval -mode fake \
  -coverage-drills logs/drills.json \
  -coverage-out logs/matrix.json -coverage-md logs/matrix.md
```

每项演练单独保存为 JSON 对象，顶层 `result` 取 `PASS` 或 `FAIL`。从同一目录下的 `drills.json` 引用文件。下面的摘要是占位说明，使用时填写该文件实际字节的 SHA-256 小写十六进制值。`fields` 右侧是演练文件中的顶层字段名。

```json
{
  "version": 1,
  "runs": [{
    "id": "checkout-with-wait",
    "class": "cgroup-cpu-throttling",
    "layer": "real_fault",
    "file": "checkout-wait.json",
    "sha256": "<64 位摘要>",
    "fields": {
      "target": "container_id",
      "load": "offered_rps",
      "observations": "observations",
      "before": "before",
      "after": "after"
    }
  }]
}
```

- `real_fault` 记录故障演练的对象、负载、原始观测和前后时间窗。把请求量、目标身份与时间戳写入证据，便于复核。对照组正确识别“业务没有改善”时，该保护性测试可以通过。业务复测本身仍保留失败结果。
- `e2e` 单独要求 `detection`、`localization`、`collection`、`analysis`、`plan`、`approval`、`execution`、`verification` 八个阶段。用于 AI 试点时，分析字段应包含模型版本、判断和证据引用，审批与执行应能回查原始记录。
- 阶段使用不同的顶层字段。成功记录必须齐全。失败演练保留已完成阶段和非空的 `reason`，进入已执行分母。同层同类有任一失败，该类记为失败。没有记录的格子显示 `not_run`，不计作已执行。
- `id` 在清单内唯一，`class` 与当前夹具的机制名一致。同一份文件只能计入一层。工具拒绝重复内容摘要、目录外引用和字段缺失。只存文件引用、摘要和判定结果。实施者仍应核验产物来源、证据真实性和判定条件。
- 每份清单上限 1 MiB 和 512 条记录，每个证据文件上限 32 MiB，合计上限 256 MiB。较大的原始日志可保存在单独的受控归档中，随演练摘要提供来源和摘要校验值。

`counts` 按记录统计各层的 `run` 和 `passed`。`*_classes_passed` 统计通过的机制数。每层的分母不同，不能把脚本回放、真实故障和端到端演练相加作为模型正确率。
