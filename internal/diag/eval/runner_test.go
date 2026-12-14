package eval

// runner_test.go 评测回放与产物（CI 锚定 fake 模式 golden）。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// 固定时钟（产物可比）。
func fixedNow() time.Time {
	return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
}

// fake 模式 golden：全量通过、根因命中率 100%、可追溯率 100%、确定性可复跑。
func TestRunFakeModeGolden(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	rep, err := Run(context.Background(), cases, Config{Mode: ModeFake, Now: fixedNow})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Mode != ModeFake || rep.CorpusSize != len(cases) {
		t.Fatalf("mode=%s corpus=%d", rep.Mode, rep.CorpusSize)
	}
	if rep.Passed != rep.CorpusSize {
		for _, c := range rep.Cases {
			if !c.Pass {
				t.Errorf("用例 %s 未通过: err=%q reasons=%v", c.ID, c.Err, c.FailReasons)
			}
		}
		t.Fatalf("通过 %d/%d", rep.Passed, rep.CorpusSize)
	}
	if rep.RootCauseHitRate != 1 || rep.PassRate != 1 {
		t.Fatalf("命中率/通过率 = %v/%v want 1/1", rep.RootCauseHitRate, rep.PassRate)
	}
	if rep.TraceabilityRate != 1 || rep.InvalidConclusions != 0 {
		t.Fatalf("可追溯率=%v 不合格=%d", rep.TraceabilityRate, rep.InvalidConclusions)
	}
	if rep.MeanEvidenceRecall < MinEvidenceRecall {
		t.Fatalf("平均证据召回=%v", rep.MeanEvidenceRecall)
	}

	// 确定性：同一集多次评测产物逐字节可比（判据 1：结果可对比）。
	rep2, err := Run(context.Background(), cases, Config{Mode: ModeFake, Now: fixedNow})
	if err != nil {
		t.Fatalf("Run#2: %v", err)
	}
	b1, _ := rep.JSON()
	b2, _ := rep2.JSON()
	if string(b1) != string(b2) {
		t.Fatal("同集两次评测 JSON 产物不一致（不可比）")
	}
}

// 模式与配置门禁：未知模式 / llm 缺配置 → 明确报错。
func TestRunConfigGuards(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), cases, Config{Mode: "gold"}); err == nil {
		t.Fatal("未知模式应报错")
	}
	if _, err := Run(context.Background(), cases, Config{Mode: ModeLLM}); err == nil {
		t.Fatal("llm 缺配置应报错")
	}
	// fake 模式不需要 LLM 配置。
	if _, err := Run(context.Background(), cases, Config{Mode: ModeFake}); err != nil {
		t.Fatalf("fake 模式不应要求 LLM: %v", err)
	}
}

// 评分负路径：根因未命中 / 结论不合格 / 证据召回不足 → 不通过且原因可读。
func TestScoreCaseFailurePaths(t *testing.T) {
	c := &FaultCase{
		ID: "neg", Title: "负例", ExpectedRootCause: "内存耗尽触发 OOM Kill",
		ExpectedAliases:     []string{"oom"},
		ExpectedEvidenceIDs: []string{"ev_001", "ev_002"},
	}

	// 根因不命中（结论本身合格）。
	concl := &model.DiagnosisConclusion{
		Phenomenon: "p", RootCause: "DNS 解析失败",
		EvidenceIDs: []string{"ev_001"}, Status: model.ConclusionStatusUnverified,
	}
	if err := concl.Seal([]string{"ev_001", "ev_002"}); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	res := scoreCase(c, concl, "")
	if res.Pass || res.RootCauseHit {
		t.Fatalf("根因不命中却通过: %+v", res)
	}
	if len(res.FailReasons) == 0 || !strings.Contains(res.FailReasons[0], "未命中") {
		t.Fatalf("fail_reasons=%v", res.FailReasons)
	}

	// 结论不合格（无 evidence_id 引用）。
	bad := &model.DiagnosisConclusion{
		Phenomenon: "p", RootCause: "内存耗尽触发 OOM Kill",
		Status: model.ConclusionStatusUnverified,
	}
	_ = bad.Seal([]string{"ev_001"})
	res = scoreCase(c, bad, "")
	if res.Pass || res.ConclusionValid {
		t.Fatalf("不合格结论不应通过: %+v", res)
	}
	if !strings.Contains(strings.Join(res.FailReasons, ""), "不合格") {
		t.Fatalf("fail_reasons=%v", res.FailReasons)
	}

	// 证据召回不足（期望 2 条只引 1 条 < 0.5? 1/2=0.5 恰好达标 → 引 0 条）。
	low := &model.DiagnosisConclusion{
		Phenomenon: "p", RootCause: "内存耗尽触发 OOM Kill",
		EvidenceIDs: []string{"ev_001"}, Status: model.ConclusionStatusUnverified,
	}
	_ = low.Seal([]string{"ev_001", "ev_002", "ev_003"})
	c.ExpectedEvidenceIDs = []string{"ev_002", "ev_003"}
	res = scoreCase(c, low, "")
	if res.Pass {
		t.Fatalf("召回 0 不应通过: %+v", res)
	}
	if res.Evidence.Recall != 0 {
		t.Fatalf("recall=%v want 0", res.Evidence.Recall)
	}

	// 运行错误：只标错误，不panic。
	runErr := scoreCase(c, nil, "llm 调用失败")
	if runErr.Pass || runErr.Err == "" {
		t.Fatalf("运行错误用例: %+v", runErr)
	}
}

// llm 输出解析：围栏 JSON / 前后废话均可提取；缺 conclusion 返回 nil。
func TestParseLLMConclusion(t *testing.T) {
	raw := "```json\n{\"final_report\":\"x\",\"conclusion\":{\"phenomenon\":\"p\"," +
		"\"root_cause\":\"内存耗尽触发 OOM Kill\",\"evidence_ids\":[\"ev_001\"]," +
		"\"status\":\"unverified\"}}\n```"
	concl, err := parseLLMConclusion(raw)
	if err != nil || concl == nil {
		t.Fatalf("parse: %v %+v", err, concl)
	}
	if concl.RootCause == "" || len(concl.EvidenceIDs) != 1 {
		t.Fatalf("conclusion=%+v", concl)
	}

	if _, err := parseLLMConclusion("没有任何 JSON"); err == nil {
		t.Fatal("无 JSON 应报错")
	}
	onlyReport := `{"final_report":"只有报告"}`
	concl, err = parseLLMConclusion(onlyReport)
	if err != nil || concl != nil {
		t.Fatalf("缺 conclusion 应返回 nil: %v %+v", err, concl)
	}
}

// 产物：Markdown 含汇总与逐用例行；JSON 可往返。
func TestReportArtifacts(t *testing.T) {
	results := []CaseResult{
		{ID: "a", Title: "A", RootCauseHit: true, RootCauseSimilarity: 1,
			Evidence:        EvidenceScore{Precision: 1, Recall: 1, F1: 1},
			ConclusionValid: true, CitesEvidence: true, Pass: true},
		{ID: "b", Title: "B", RootCauseHit: false, RootCauseSimilarity: 0.2,
			Evidence:        EvidenceScore{Precision: 0.5, Recall: 0.5, F1: 0.5},
			ConclusionValid: false, InvalidReason: "evidence_ids 不能为空",
			ActualRootCause: "无关结论", Pass: false,
			FailReasons: []string{"结论不合格: evidence_ids 不能为空"}},
	}
	rep := buildReport(ModeFake, fixedNow(), results)
	if rep.Passed != 1 || rep.RootCauseHits != 1 {
		t.Fatalf("passed=%d hits=%d", rep.Passed, rep.RootCauseHits)
	}
	if rep.PassRate != 0.5 || rep.RootCauseHitRate != 0.5 {
		t.Fatalf("rates=%v/%v", rep.PassRate, rep.RootCauseHitRate)
	}
	if rep.TraceabilityRate != 0.5 || rep.InvalidConclusions != 1 {
		t.Fatalf("traceability=%v invalid=%d", rep.TraceabilityRate, rep.InvalidConclusions)
	}

	md := rep.Markdown()
	for _, want := range []string{"诊断故障集评测报告", "根因命中率", "| a |", "| b |", "结论不合格"} {
		if !strings.Contains(md, want) {
			t.Fatalf("Markdown 缺 %q:\n%s", want, md)
		}
	}

	raw, err := rep.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	var back Report
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.CorpusSize != 2 || len(back.Cases) != 2 {
		t.Fatalf("roundtrip: %+v", back)
	}
	if !back.GeneratedAt.Equal(fixedNow()) {
		t.Fatalf("generated_at=%v", back.GeneratedAt)
	}
}
