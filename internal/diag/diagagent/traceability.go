package diagagent

// traceability.go 结论可追溯率度量（ai-service #8 判据 2：可追溯率可度量）。
//
// 口径（单源，eval 评测同口径）：
//   - 分母：产出 final_report 并定稿了结构化结论的会话数（每次定稿恰好一条）；
//   - 分子：合格（Valid）且引用了 ≥1 个 evidence_id 的结论数；
//   - traceability_rate = 分子 / 分母（门槛要求 100%——没有证据引用的
//     结论一律不计入分子，缺 conclusion / 引用为空 / 引用幻觉编号都算未达标）。
//
// 计数为进程级原子量（HTTP 服务与 CLI 同口径）；只增不减、无隐私数据，
// 通过 GET /v1/agent/traceability 读出（报告/看板消费）。

import (
	"sync/atomic"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// traceCounters 进程级原子计数（避免全局锁；单机诊断面吞吐低，够用）。
var traceCounters struct {
	total        atomic.Int64 // 定稿的结构化结论数（分母）
	cited        atomic.Int64 // 合格且引用 evidence_id（分子）
	valid        atomic.Int64 // 通过强制校验的结论数
	modelMissing atomic.Int64 // 模型未输出 conclusion（诚实占位）
	invalidCited atomic.Int64 // 不合格但仍携带 evidence_id 引用（拒收样本）
}

// TraceabilityStats 可追溯率快照（API JSON 形态）。
type TraceabilityStats struct {
	// ConclusionsTotal 定稿结论数（可追溯率分母）。
	ConclusionsTotal int64 `json:"conclusions_total"`
	// ConclusionsCited 合格且引用 evidence_id 的结论数（分子）。
	ConclusionsCited int64 `json:"conclusions_cited"`
	// ConclusionsValid 通过强制校验的结论数。
	ConclusionsValid int64 `json:"conclusions_valid"`
	// ConclusionsModelMissing 模型未输出结构化结论的次数。
	ConclusionsModelMissing int64 `json:"conclusions_model_missing"`
	// ConclusionsInvalidCited 不合格但携带 evidence_id 引用的次数（拒收留痕）。
	ConclusionsInvalidCited int64 `json:"conclusions_invalid_cited"`
	// TraceabilityRate 可追溯率（0~1；分母 0 时为 0，不伪装成 100%）。
	TraceabilityRate float64 `json:"traceability_rate"`
	// ValidRate 合格率（0~1）。
	ValidRate float64 `json:"valid_rate"`
}

// recordTraceability 结论定稿时记账（finalizeConclusion 单点调用）。
// modelProduced=false 表示模型未输出 conclusion（占位结论）。
func recordTraceability(c *model.DiagnosisConclusion, modelProduced bool) {
	traceCounters.total.Add(1)
	if !modelProduced {
		traceCounters.modelMissing.Add(1)
	}
	if c == nil {
		return
	}
	if c.Valid {
		traceCounters.valid.Add(1)
	}
	if c.CitesEvidence() {
		if c.Valid {
			traceCounters.cited.Add(1)
		} else {
			traceCounters.invalidCited.Add(1)
		}
	}
}

// TraceabilitySnapshot 读出当前计数并计算比率。
func TraceabilitySnapshot() TraceabilityStats {
	total := traceCounters.total.Load()
	cited := traceCounters.cited.Load()
	valid := traceCounters.valid.Load()
	s := TraceabilityStats{
		ConclusionsTotal:        total,
		ConclusionsCited:        cited,
		ConclusionsValid:        valid,
		ConclusionsModelMissing: traceCounters.modelMissing.Load(),
		ConclusionsInvalidCited: traceCounters.invalidCited.Load(),
	}
	if total > 0 {
		s.TraceabilityRate = float64(cited) / float64(total)
		s.ValidRate = float64(valid) / float64(total)
	}
	return s
}
