package model

import (
	"strings"
	"testing"
)

// 合格结论：现象/根因/证据引用齐全且引用落在会话证据集内。
func TestConclusionSealValid(t *testing.T) {
	c := &DiagnosisConclusion{
		Phenomenon:       "  机器负载高  ",
		EvidenceIDs:      []string{"ev_001", " ev_002 ", "ev_001", ""},
		RootCause:        "内存耗尽触发 OOM Kill",
		Confidence:       "HIGH",
		SuggestedActions: []string{"扩容内存", "限制 java 堆"},
	}
	if err := c.Seal([]string{"ev_001", "ev_002", "ev_003"}); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !c.Valid || c.InvalidReason != "" {
		t.Fatalf("valid=%v reason=%q", c.Valid, c.InvalidReason)
	}
	// 规整：去空去重（保序）、confidence 小写、status 缺省 unverified。
	if strings.Join(c.EvidenceIDs, ",") != "ev_001,ev_002" {
		t.Fatalf("evidence_ids=%v", c.EvidenceIDs)
	}
	if c.Confidence != ConfidenceHigh {
		t.Fatalf("confidence=%q", c.Confidence)
	}
	if c.Status != ConclusionStatusUnverified {
		t.Fatalf("status=%q", c.Status)
	}
	if !c.CitesEvidence() {
		t.Fatal("CitesEvidence 应为 true")
	}
}

// 强制口径：会话存在证据时，无 evidence_id 引用的结论必须判不合格。
func TestConclusionRejectMissingEvidenceIDs(t *testing.T) {
	c := &DiagnosisConclusion{Phenomenon: "负载高", RootCause: "CPU 饱和"}
	err := c.Seal([]string{"ev_001"})
	if err == nil {
		t.Fatal("无证据引用的结论必须被拒收")
	}
	if c.Valid {
		t.Fatal("Valid 必须为 false")
	}
	if !strings.Contains(c.InvalidReason, "evidence_ids") {
		t.Fatalf("invalid_reason=%q 应说明 evidence_ids", c.InvalidReason)
	}
}

// 强制口径：引用会话外编号（幻觉证据）必须拒收。
func TestConclusionRejectUnknownEvidenceID(t *testing.T) {
	c := &DiagnosisConclusion{
		Phenomenon:  "负载高",
		RootCause:   "CPU 饱和",
		EvidenceIDs: []string{"ev_001", "ev_999"},
	}
	err := c.Seal([]string{"ev_001", "ev_002"})
	if err == nil || !strings.Contains(err.Error(), "ev_999") {
		t.Fatalf("幻觉编号应被拒收: %v", err)
	}
	if c.Valid {
		t.Fatal("Valid 必须为 false")
	}
}

// 证据阶段关闭（available 为空）：证据引用可空，但引用了必须是 ev_ 形态。
func TestConclusionEvidenceOptionalWhenNoSessionEvidence(t *testing.T) {
	c := &DiagnosisConclusion{Phenomenon: "负载高", RootCause: "配置错误"}
	if err := c.Seal(nil); err != nil {
		t.Fatalf("证据阶段关闭时无引用不应判不合格: %v", err)
	}
	if !c.Valid {
		t.Fatal("valid 应为 true")
	}

	bad := &DiagnosisConclusion{
		Phenomenon:  "负载高",
		RootCause:   "配置错误",
		EvidenceIDs: []string{"证据A"},
	}
	if err := bad.Seal(nil); err == nil {
		t.Fatal("非 ev_ 形态的引用必须拒收")
	}
}

// 必填与枚举：空根因 / 非法 confidence / 非法 status 都不合格。
func TestConclusionRequiredAndEnums(t *testing.T) {
	cases := []struct {
		name string
		c    *DiagnosisConclusion
		want string
	}{
		{"空现象", &DiagnosisConclusion{RootCause: "x", EvidenceIDs: []string{"ev_001"}}, "phenomenon"},
		{"空根因", &DiagnosisConclusion{Phenomenon: "x", EvidenceIDs: []string{"ev_001"}}, "root_cause"},
		{"非法置信度", &DiagnosisConclusion{Phenomenon: "x", RootCause: "y", EvidenceIDs: []string{"ev_001"}, Confidence: "sure"}, "confidence"},
		{"非法状态", &DiagnosisConclusion{Phenomenon: "x", RootCause: "y", EvidenceIDs: []string{"ev_001"}, Status: "maybe"}, "status"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.Seal([]string{"ev_001"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v 应包含 %q", err, tc.want)
			}
			if tc.c.Valid {
				t.Fatal("Valid 必须为 false")
			}
		})
	}
}

// 模型未输出结论的占位：不编造根因、标 root_cause 未打通、始终不合格。
func TestNewMissingConclusion(t *testing.T) {
	c := NewMissingConclusion("磁盘 iowait 高", []string{"ev_001", "ev_001"})
	if c.Valid {
		t.Fatal("占位结论必须不合格")
	}
	if !strings.Contains(c.InvalidReason, "未输出") {
		t.Fatalf("invalid_reason=%q", c.InvalidReason)
	}
	if c.RootCause != "" {
		t.Fatal("不得编造根因")
	}
	if c.Status != ConclusionStatusBlocked {
		t.Fatalf("status=%q want blocked", c.Status)
	}
	if strings.Join(c.MissingStages, ",") != "root_cause" {
		t.Fatalf("missing_stages=%v", c.MissingStages)
	}
	if strings.Join(c.EvidenceIDs, ",") != "ev_001" {
		t.Fatalf("evidence_ids 应去重: %v", c.EvidenceIDs)
	}
}
