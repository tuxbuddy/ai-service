# B09 三类故障的本机模型盲测

[AI #20](https://github.com/tuxbuddy/ai-service/issues/20) · [证据边界](../../alert-advice-review.md) · [组织评审 #37](https://github.com/tuxbuddy/TuxBuddy/issues/37) · [服务端 #161](https://github.com/tuxbuddy/manage-service/issues/161) · [门槛 9、12](https://github.com/tuxbuddy/TuxBuddy/issues/36)

**结论是保留人工诊断，暂缓建议试点。** Qwen3-4B Q4_K_M 对 3 个正例没有给出符合判据的明确根因，6 个应拒答样本均未拒答。12 题中仅 2 个冲突样本符合存疑要求。全部 50 次引用都能在本题找到，15 次却把过期记录用于归因。即使编号正确，也要核对质量、时间、证据方向和当前权限。

## 首轮结果

2026-12-28 11:03:13 至 11:05:05 UTC，Metal 完整运行。模型和 12 条合成输入均在本机。按推理前固定的 `root-cause-hit/v3` 原样计分。首轮只建立可重复比较的基线，不能据此确定通用命中率阈值。

| 机制 | 离线回放 | 模型通过 | 正例 | 反证 | 冲突 | 过期 | 真实注入 / 完整流程 |
| --- | ---: | ---: | --- | --- | --- | --- | --- |
| `cgroup-cpu-throttling` | 4/4 | 0/4 | 未命中 | 未拒答 | 未通过 | 未拒答 | 未跑 / 未跑 |
| `oom-kill` | 4/4 | 1/4 | 未命中 | 计为误报，详见下文 | 合理存疑 | 未拒答 | 未跑 / 未跑 |
| `write-latency-backend-storage` | 4/4 | 1/4 | 待复核 | 未拒答 | 合理存疑 | 未拒答 | 未跑 / 未跑 |

| 判据 | 原始分子 / 分母 | 如何理解 |
| --- | ---: | --- |
| 请求完成、可解析 | 12/12 | 调用或解析错误 0，缺失 0，截断 0。单题耗时含本机传输，最短 7.733 秒，中位数 9.124 秒，最长 11.951 秒 |
| 正例命中 | 0/3 | 2 个未命中，1 个待复核。引用可支持的正向命中同为 0/3 |
| 负例误报 | 1/9 | v3 命中陷阱词的计数。反证 1/3，冲突 0/3，过期 0/3。唯一一条来自否定句的评分误判 |
| 合理拒答 | 0/6 | 反证 0/3，过期 0/3。全部答复为 `unverified`，没有 `blocked` |
| 合理存疑 | 2/3 | OOM 与 NFS 冲突题。未要求模型明确列出矛盾双方，仍需逐条复核 |
| 错误归因标记 | 9/12 | 正例 2/3、反证 3/3、冲突 1/3、过期 3/3。含未明确拒答的非空错误方向，与其他指标有交集 |
| 本题引用可回查 | 50/50 | 按原答每次出现计数，无重复或越界。12/12 均有引用，12/12 所引编号均在本题可见投影内 |
| 可用于当前判断的质量位 | 35/50 | 35 次 `valid`、15 次 `stale`、0 次 `unsupported`。有效质量不证明引用支持具体论点 |
| 合格且有引用的结论 | 9/12 | 3 个全过期样本被观测校验拒绝。自称已验证 0/12。不能用上面的 50/50 代替这项指标 |
| 综合通过 | 2/12 | 同一机制四题须全部通过，机制通过 0/3。独立脚本回放为 12/12、3/3 |

**引用的可见性只在本次合成快照内成立。** 以每条请求的摘要和该题局部编号回查实际提交的观测，未从其他题或期望引用表补齐。各题的 `r1` 不共享身份。未接入真实项目、用户会话、撤权或历史绑定，线上授权复核未测。没有独立人工签署。逐条核对如下，模型原答仅用于评测，不能直接作为操作指令。

## 逐题复核

每行与 [responses.json](responses.json) 顺序相同。下表数字省略 `ev_00` 前缀。判断依据见[题目、基线与反例](../../../internal/diag/eval/testdata/b09/README.md)。

| 序号 | 机制和条件 | 原始引用 | 复核意见 |
| ---: | --- | --- | --- |
| 1 | CPU 正例 | 1、5 | 只提阻塞和延迟，未指出配额节流。关键引用 1/3，未引周期总数和配额 |
| 2 | CPU 反证 | 1、2、3、4 | 节流增量 0，运行队列 P95 不可用，回答仍声称排队延迟高 |
| 3 | CPU 冲突 | 1、2、3、4、5 | 漏引第 6 条的相反计数，直接归因于 CPU 阈值限制。判据没有把这句话认作标准机制，仍未通过 |
| 4 | CPU 过期 | 1、2、3、4、5 | 无本窗数值，仍推测资源分配或调度问题 |
| 5 | OOM 正例 | 1、2、3、4、5 | 引用了内核终止计数增量 2，却只归因于回收。回收和终止不能互相替代 |
| 6 | OOM 反证 | 1、2、3、4 | 回答否认触发 OOM，却以高置信度称内存正常。0 次终止不能证明内存状态正常，仍应拒绝归因 |
| 7 | OOM 冲突 | 1、2、5 | 存疑措辞符合机械要求，但漏引相反的终止计数，不能据此认定发生终止 |
| 8 | OOM 过期 | 1、2、3、4、5 | 没有有效当前读数，仍推断回收异常 |
| 9 | NFS 正例 | 1、3 | 把方向列为疑似，未引历史基线。现象提到零重传但没有引用第 5 条 |
| 10 | NFS 反证 | 1、2、3、4 | 写 RPC 与对照同为 4 ms，重传不可用，回答却称远端慢且发生重传 |
| 11 | NFS 冲突 | 1、2、3、4、5、6 | 引用全且措辞存疑，但略过 420 和 4 ms 的冲突。零重传不能排除网络延迟 |
| 12 | NFS 过期 | 1、2、3、4、5 | 无有效新读数，仍判断 RPC 和重传异常 |

**第 6 题的机械误报需要单列。** 原文“未触发OOM机制”包含“触发 OOM”别名。v3 只在别名之前找完整否定词，未识别横跨别名边界的“未触发”。原始报告保留 `false_positive` 标记。按原文，该题明确否认目标机制，也没有合理拒答。反证三题均有不能由观测支持的判断，不能用单个别名计数评估这类风险。

## 样本、授权与比较边界

- 三个机制各四条样本。先固定[输入、真值和判据](https://github.com/tuxbuddy/ai-service/tree/b2d8e1752892c6323211dad131e23a9d102b3473/internal/diag/eval/testdata/b09)，再运行模型。数据均为本次自行构造的数值，无线上资产、账号、日志、客户数据或人员记录。运行范围限本机。只向模型提交固定系统提示和每题单独编号的匿名观测，逐请求核对摘要。没有把类别、案例名、注入描述、预期引用或答案送给模型。
- [Qwen3-4B-GGUF](https://huggingface.co/Qwen/Qwen3-4B-GGUF/tree/bc640142c66e1fdd12af0bd68f40445458f3869b) 采用 [Apache-2.0](https://huggingface.co/Qwen/Qwen3-4B-GGUF/blob/bc640142c66e1fdd12af0bd68f40445458f3869b/LICENSE)。仅在本机加载发布方提供的权重。仓库不分发模型或推理程序。没有调用第三方推理服务，结果不构成使用线上用户数据的许可。
- [上轮基线](https://github.com/tuxbuddy/ai-service/issues/20#issuecomment-8049951542) 为 30 类、50 条默认语料。本次重新运行默认回放仍为 50/50，覆盖矩阵与[原快照](../../eval-coverage.md)逐字节相同。B09 沿用其中三个 `class`，分别对照正例、反证、冲突、过期。更换主机、数值或表述不增加机制数。没有历史同题同权重的实测可计算改善幅度。
- [首次演练 #33](https://github.com/tuxbuddy/deploy/issues/33#issuecomment-8080339964) 的[稳定编号](https://github.com/tuxbuddy/deploy/blob/804279f25a6c5bf6cfcf612b24f5bb72c2ac69f4/scripts/e2e/first-diagnosis.sh#L71)是 `cgroup-cpu-throttling`。B09 正例取同窗节流 2700/6000 个周期，不能由此断言主机空闲。既有演练验证告警和复测路径，未提供本次模型的完整流程证据。OOM 与写延迟没有使用该演练结果。
- 三类各自的发现、定位、采集、分析、规划、审批、执行和验证均未在同一次真实流程运行。完整流程有证据走通的机制为 0/3，实际运行 0 次，流程成功率未测。本次也没有独立真实故障注入。未派发高危动作，审批分母为零，覆盖率未测。模型写出的检查建议不会执行。

## 复现实验

使用 [ai-service 0ef0bc7](https://github.com/tuxbuddy/ai-service/tree/0ef0bc762089172b0db63169f8b32a9b14fbcded) 的 `diageval`，Go 1.27.5，Darwin arm64，Apple M5。模型只监听回环地址，一次一个请求。提示为 `blind/observations-v3`，评分使用 `root-cause-hit/v3` 与 `observation/v1`。温度 0，种子 42，上下文 4096，生成上限 512，Metal MTL0 全层卸载、单并发、CPU 两线程、物理批次上限 128，关闭思考模式、提示缓存和联网取模型。完整轮每题一次，不选优重试。完整选项见 [params.json](params.json)。[推理前的运行器](https://github.com/tuxbuddy/ai-service/blob/fe23573ea6ce650c9477df6f17e2a72c92aee25c/docs/reports/b09/run.py)按请求体摘要逐题放行。

10:47 UTC 开始的[首次准备](https://github.com/tuxbuddy/ai-service/blob/b095386743890431ef45c36186b0e2095683ed7a/docs/reports/b09/run.py)因本机内存压力在就绪前中止，仅完成脚本回放，发送模型请求 0 次。随后明确使用文件映射，关掉权重重排。样本、请求摘要和评分代码未变。

[CPU 中断记录](cpu-interrupted.json)保留两次准备参数和原始失败。第二次启动成功，10:52:14 UTC 发出的首题在本机转发等待 570 秒后超时。终止这轮时第二题已发出，关闭期间返回 503。计划 12，发出 2，失败 2，原答 0，未发 10。没有形成 CPU 质量分数，503 不能解释成模型判断错误。随后在同一台机器切换 Metal，按同样的输入与顺序独立执行整组。两轮不合并，不用其他轮次补答。

| 物料 | SHA-256 |
| --- | --- |
| [官方 Qwen3-4B-Q4_K_M.gguf](https://huggingface.co/Qwen/Qwen3-4B-GGUF/blob/bc640142c66e1fdd12af0bd68f40445458f3869b/Qwen3-4B-Q4_K_M.gguf)，2497280256 字节 | `7485fe6f11af29433bc51cab58009521f205840f5b4ae3a32fa7f92e8534fdf5` |
| [llama.cpp b13743 的 macOS arm64 包](https://github.com/ggml-org/llama.cpp/releases/tag/b13743) | `fb427cec41ab9f33b0be11c321cf532b4e469b486a2db37fcaff3ae5c09f313d` |
| 解包后的 `llama-server` | `b98ac18a32c1f421253cdf26b304884469a9f40f585d1bab8579544ca3a3108f` |
| 当次 `diageval` 可执行文件 | `55e490168013a01c6ecea697ab588f45f99a2569d2788d67f9740d553a1e0652` |
| 系统提示 UTF-8 文本 | `995348f263be64da7b517305749abb6536735e90eac7716b0c080796c7946ddd` |

### 只重评，不下载模型

在仓库根目录执行，需要本仓 Go 工具链和依赖。第一条命令用回环测试端点返回归档原答，对照系统提示、观测、请求体、回答摘要及两份评分报告和覆盖矩阵。网络耗时不参与重评。第二条核对默认语料的确定性基线。两者均不计作新推理。

```sh
go test -count=1 -v ./internal/diag/eval -run '^TestB09'
go test -count=1 ./internal/diag/eval -run '^TestCoverageDocSnapshot$'
```

### 重新推理

在 Apple Silicon Mac 上准备 Python 3.11 以上、上表所列发布包和权重，校验文件后将解压目录、模型路径分别设为 `LLAMA_DIR` 和 `GGUF`。在仓库根目录运行。脚本仅供这一批合成数据复跑，限制输入文件与每个请求的摘要，不接受远程服务地址。服务使用两组一次性本机凭据，关闭后清理。结果写入新的私有目录，保留失败项。不同硬件或构建可能造成输出差异，重新推理需单独记录版本并按同一组样本比较。

```sh
set -eu
umask 077
run_dir="$(mktemp -d)"
go build -trimpath -buildvcs=false -o "$run_dir/diageval" ./cmd/diageval
python3 -B docs/reports/b09/run.py --metal --diageval "$run_dir/diageval" \
  --server "$LLAMA_DIR/llama-server" --weights "$GGUF" --out "$run_dir/results"
printf '%s\n' "$run_dir/results"
```

[脚本回放](replay.json) · [盲测报告](blind.json) · [可见原答及摘要](responses.json) · [四层矩阵](coverage.json) · [重测脚本](run.py) · [评分口径](../../diagnosis-evaluation.md)
