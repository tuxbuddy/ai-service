package incident

// conclusion_test.go 结构化结论的案例侧接缝（ai-service #8）：
// root_cause 与 evidence_ids 强绑定（阶段口径）、导出时合格结论并入案例
// 字段 / 不合格结论只留痕不冒充。

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// 阶段口径：root_cause 与 evidence_ids 强绑定——只有文本没有证据引用不算打通。
func TestRefreshStagesRootCauseBindsEvidence(t *testing.T) {
	c := &Case{
		Title:        "根因绑定",
		Phenomenon:   "现象",
		RootCause:    "sda 队列饱和",
		Verification: Verification{Status: VerifyUnverified},
	}
	c.RefreshStages()
	joined := strings.Join(c.StagesCompleted, ",")
	if strings.Contains(joined, StageRootCause) {
		t.Fatalf("无 evidence_id 引用的根因不得打通 root_cause 阶段: %v", c.StagesCompleted)
	}
	if !strings.Contains(joined, StagePhenomenon) {
		t.Fatalf("phenomenon 应打通: %v", c.StagesCompleted)
	}
	if !c.Partial {
		t.Fatal("未打通全链 partial 必须 true")
	}

	// 补上证据引用 → root_cause 打通。
	c.EvidenceIDs = []string{"ev_001"}
	c.RefreshStages()
	if !strings.Contains(strings.Join(c.StagesCompleted, ","), StageRootCause) {
		t.Fatalf("有证据引用的根因应打通: %v", c.StagesCompleted)
	}
}

// 导出接缝：合格结论的根因/建议动作并入案例，证据取并集，结论原样携带。
func TestNewFromDiagSessionValidConclusion(t *testing.T) {
	concl := &model.DiagnosisConclusion{
		Phenomenon:       "机器负载高",
		EvidenceIDs:      []string{"ev_001"},
		RootCause:        "内存耗尽触发 OOM Kill",
		SuggestedActions: []string{"扩容内存"},
		Status:           model.ConclusionStatusUnverified,
		Valid:            true,
	}
	v := DiagSessionView{
		ID: "sess-1", IP: "10.0.0.7", Q: "负载高", Status: "success",
		Report:      "报告",
		EvidenceIDs: []string{"ev_002"}, // 会话快照另一条
		Conclusion:  concl,
	}
	c, err := NewFromDiagSession(v, ExportInput{Tags: []string{"diagagent"}})
	if err != nil {
		t.Fatalf("NewFromDiagSession: %v", err)
	}
	if c.RootCause != "内存耗尽触发 OOM Kill" {
		t.Fatalf("root_cause=%q", c.RootCause)
	}
	if !strings.Contains(c.Plan, "扩容内存") {
		t.Fatalf("plan=%q 应含建议动作", c.Plan)
	}
	// 证据并集（快照 ∪ 结论引用）。
	if strings.Join(c.EvidenceIDs, ",") != "ev_002,ev_001" {
		t.Fatalf("evidence_ids=%v", c.EvidenceIDs)
	}
	if c.Conclusion == nil || !c.Conclusion.Valid {
		t.Fatalf("案例应携带合格结论: %+v", c.Conclusion)
	}
	if !strings.Contains(strings.Join(c.StagesCompleted, ","), StageRootCause) {
		t.Fatalf("阶段=%v 应含 root_cause", c.StagesCompleted)
	}
}

// 导出接缝：不合格结论（无 evidence_id 引用）被拒收为权威块——
// 根因/动作不进案例字段，结论仅留痕（InvalidReason 可见）。
func TestNewFromDiagSessionInvalidConclusionRejected(t *testing.T) {
	concl := &model.DiagnosisConclusion{
		Phenomenon:    "机器负载高",
		RootCause:     "CPU 饱和",
		Status:        model.ConclusionStatusUnverified,
		Valid:         false,
		InvalidReason: "evidence_ids 不能为空：会话存在证据时结论必须引用 evidence_id",
	}
	v := DiagSessionView{
		ID: "sess-2", IP: "10.0.0.7", Q: "负载高", Status: "success",
		EvidenceIDs: []string{"ev_001"},
		Conclusion:  concl,
	}
	c, err := NewFromDiagSession(v, ExportInput{})
	if err != nil {
		t.Fatalf("NewFromDiagSession: %v", err)
	}
	if c.RootCause != "" {
		t.Fatalf("不合格结论不得写入根因: %q", c.RootCause)
	}
	if c.Plan != "" {
		t.Fatalf("不合格结论不得写入计划: %q", c.Plan)
	}
	if c.Conclusion == nil || c.Conclusion.Valid || c.Conclusion.InvalidReason == "" {
		t.Fatalf("结论应留痕且带原因: %+v", c.Conclusion)
	}
	if strings.Contains(strings.Join(c.StagesCompleted, ","), StageRootCause) {
		t.Fatalf("阶段=%v 不应含 root_cause", c.StagesCompleted)
	}
}

// 人工入参优先：in.RootCause 非空时覆盖结构化结论的根因。
func TestNewFromDiagSessionManualRootCauseWins(t *testing.T) {
	concl := &model.DiagnosisConclusion{
		Phenomenon: "x", EvidenceIDs: []string{"ev_001"},
		RootCause: "模型根因", Status: model.ConclusionStatusUnverified, Valid: true,
	}
	v := DiagSessionView{ID: "sess-3", Q: "q", Status: "success", Conclusion: concl}
	c, err := NewFromDiagSession(v, ExportInput{RootCause: "人工复核根因"})
	if err != nil {
		t.Fatalf("NewFromDiagSession: %v", err)
	}
	if c.RootCause != "人工复核根因" {
		t.Fatalf("root_cause=%q 人工入参应优先", c.RootCause)
	}
}

func TestBlockedOrRejectedConclusionCannotPopulateCaseFacts(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		valid        bool
		citation     string
	}{
		{"fabricated", "unverified", false, "ev_999"},
		{"blocked", "blocked", true, "ev_001"},
		{"self verified", "verified", false, "ev_001"},
		{"legacy model verdict", "verified", true, "ev_001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := &model.DiagnosisConclusion{Phenomenon: "test", RootCause: "未确认", Status: tc.status, Valid: tc.valid,
				EvidenceIDs: []string{tc.citation}, SuggestedActions: []string{"不应成为处置计划"}}
			view := DiagSessionView{ID: "test", Q: "test", Status: "success", EvidenceIDs: []string{"ev_001"}, Conclusion: reply}
			c, err := NewFromDiagSession(view, ExportInput{})
			if err != nil {
				t.Fatal(err)
			}
			if c.RootCause != "" || c.Plan != "" || c.Conclusion == nil || c.Conclusion.EvidenceIDs[0] != tc.citation ||
				strings.Join(c.EvidenceIDs, ",") != "ev_001" || c.Verification.Status != VerifyUnverified {
				t.Fatalf("untrusted judgment escaped its record %+v", c)
			}
		})
	}
}
