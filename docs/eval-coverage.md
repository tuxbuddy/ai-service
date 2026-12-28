# 诊断覆盖矩阵

本次共 50 条样本，覆盖 30 类机制。只有同类内的全部记录通过，该类才计入通过数。

| 评测层 | 依据 | 通过记录 / 已执行 | 通过类别 / 全部 |
| --- | --- | --- | --- |
| 回放（fake） | 按夹具检查渲染、引用和判分 | 50/50 | 30/30 |
| 实测模型（llm） | 本次未提供模型结果 | 未执行 | 未执行 |
| 真实故障 | 实际目标、负载、原始观测和前后窗口 | 未执行 | 未执行 |
| 端到端（e2e） | 发现、定位、采集、分析、规划、审批、执行、验证的逐阶段记录 | 未执行 | 未执行 |

## 逐类覆盖

| 类别 | 样本（正/负） | 回放 | 实测模型（llm） | 真实故障 | 端到端 |
| --- | --- | --- | --- | --- | --- |
| cgroup-cpu-throttling | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| conntrack-full | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| cpu-steal-time | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| disk-await-bottleneck | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| disk-bad-sector | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| disk-full | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| dns-resolution-failure | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| fd-exhausted | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| fs-corruption | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| inode-exhausted | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| irq-migration-skew | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| listen-backlog-overflow | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| memcg-oom-kill | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| mtu-blackhole | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| nice-starvation | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| ntp-clock-drift | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| oom-kill | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| page-cache-squeeze | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| pid-exhausted | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| raid-degraded | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| reclaim-spike | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| retrans-storm | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| runq-saturation | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| skb-drop-flood | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| slab-memory-leak | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| smart-pending-sectors | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| softirq-storm | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| swap-thrash | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| thermal-throttling | 2（1/1） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |
| write-latency-backend-storage | 1（1/0） | passed | not_run（本次没有模型评测报告） | not_run（本次没有真实故障记录） | not_run（本次没有完整流程演练记录） |

未跑的项目保留 not_run 和原因。四层分别统计。
