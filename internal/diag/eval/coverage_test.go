package eval

// coverage_test.go 覆盖矩阵一致性（#20）：矩阵必须与内嵌夹具和真实
// 回放报告一致；未跑的层必须标 not_run 并带原因；人读快照
// docs/eval-coverage.md 由本测试锚定（夹具或口径变化即红，重跑
// `go test ./internal/diag/eval -run TestCoverageDocSnapshot -update` 再生成）。

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 与 Makefile/CI 同口径的文档快照路径（相对本包目录）。
const coverageDocPath = "../../../docs/eval-coverage.md"

var updateCoverageDoc = flag.Bool("update", false, "重写 docs/eval-coverage.md 快照")

// buildReplayMatrix 用内嵌夹具 + fake 回放报告构建矩阵（未跑层全部
// not_run）——文档快照与一致性测试共用，保证「与夹具实际一致」。
func buildReplayMatrix(t *testing.T) (*CoverageMatrix, *Report) {
	t.Helper()
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	rep, err := Run(context.Background(), cases, Config{Mode: ModeFake, Now: fixedNow})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	m := BuildCoverage(cases, rep, nil, nil)
	if err := m.Validate(); err != nil {
		t.Fatalf("覆盖矩阵自洽校验失败: %v", err)
	}
	return m, rep
}

// 矩阵与夹具集一一对应：每类 ≥1 正样本；回放列 = 真实报告推导（全绿）；
// 实测/端到端未跑 → not_run + 原因，不得出现已跑状态。
func TestCoverageMatrixConsistency(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	m, rep := buildReplayMatrix(t)

	// 类聚合与夹具集双向一致。
	want := map[string]int{}
	for i := range cases {
		want[cases[i].Class()]++
	}
	got := map[string]int{}
	for _, cc := range m.Classes {
		if cc.Positives == 0 {
			t.Fatalf("类别 %s 缺正样本", cc.Class)
		}
		got[cc.Class] += len(cc.Cases)
		for _, id := range cc.Cases {
			found := false
			for i := range cases {
				if cases[i].ID == id && cases[i].Class() == cc.Class {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("矩阵类别 %s 含不存在/错类的用例 %s", cc.Class, id)
			}
		}
	}
	if len(want) != len(got) || m.ClassCount != len(want) {
		t.Fatalf("类数 want %d got %d（matrix %d）", len(want), len(got), m.ClassCount)
	}
	for class, n := range want {
		if got[class] != n {
			t.Fatalf("类别 %s 用例数 want %d got %d", class, n, got[class])
		}
	}
	if m.CorpusSize != len(cases) {
		t.Fatalf("corpus_size=%d want %d", m.CorpusSize, len(cases))
	}

	// 四层口径：回放全绿由真实报告推导；实测/端到端本机未跑。
	if m.ReplayClassesPassed != m.ClassCount {
		t.Fatalf("回放全绿类数 %d/%d（fake golden 应全绿）", m.ReplayClassesPassed, m.ClassCount)
	}
	if m.LiveClassesPassed != 0 || m.E2EClassesPassed != 0 {
		t.Fatalf("实测/端到端未跑却计已跑: live=%d e2e=%d", m.LiveClassesPassed, m.E2EClassesPassed)
	}
	for _, cc := range m.Classes {
		if cc.Replay.Status != CoveragePassed {
			t.Fatalf("类别 %s 回放未通过: %+v", cc.Class, cc.Replay)
		}
		if cc.LiveModel.Status != CoverageNotRun || cc.LiveModel.Reason == "" {
			t.Fatalf("类别 %s 实测模型应 not_run+原因: %+v", cc.Class, cc.LiveModel)
		}
		if cc.E2E.Status != CoverageNotRun || cc.E2E.Reason == "" {
			t.Fatalf("类别 %s 端到端应 not_run+原因: %+v", cc.Class, cc.E2E)
		}
	}
	_ = rep
}

// 报告推导：nil 报告 → not_run；有失败/运行错误的报告 → failed + 原因。
func TestCoverageCellFromReport(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{cases[0].ID, cases[1].ID}
	if cell := cellFromReport(nil, ids, "回放"); cell.Status != CoverageNotRun || cell.Reason == "" {
		t.Fatalf("nil 报告应 not_run+原因: %+v", cell)
	}

	failing := &Report{Mode: ModeFake, CorpusSize: 2, Cases: []CaseResult{
		{ID: ids[0], Pass: true},
		{ID: ids[1], Pass: false, FailReasons: []string{"根因未命中[miss]"}},
	}}
	cell := cellFromReport(failing, ids, "回放")
	if cell.Status != CoverageFailed || !strings.Contains(cell.Reason, ids[1]) {
		t.Fatalf("失败报告应 failed+原因: %+v", cell)
	}

	errRun := &Report{Cases: []CaseResult{{ID: ids[0], Err: "llm 调用失败: timeout"}}}
	cell = cellFromReport(errRun, ids, "实测模型")
	if cell.Status != CoverageFailed || !strings.Contains(cell.Reason, "llm 调用失败") {
		t.Fatalf("运行错误应 failed+原因: %+v", cell)
	}

	passing := &Report{Cases: []CaseResult{{ID: ids[0], Pass: true}, {ID: ids[1], Pass: true}}}
	if cell := cellFromReport(passing, ids, "回放"); cell.Status != CoveragePassed {
		t.Fatalf("全绿报告应 passed: %+v", cell)
	}
}

// Validate 门禁：not_run / not_applicable 缺原因即红；非法状态即红。
func TestCoverageValidateGuards(t *testing.T) {
	m := &CoverageMatrix{Counts: map[string]CoverageCount{"replay": {1, 1}, "live_model": {}, RealFaultLayer: {}, E2ELayer: {}}, CorpusSize: 1, ReplayClassesPassed: 1, ClassCount: 1, Classes: []ClassCoverage{{
		Class: "x", Cases: []string{"x"}, Positives: 1,
		Replay:    CoverageCell{Status: CoveragePassed},
		LiveModel: CoverageCell{Status: CoverageNotRun},
		RealFault: CoverageCell{Status: CoverageNotRun, Reason: NotRunReasonFault},
		E2E:       CoverageCell{Status: CoverageNotApplicable},
	}}}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "live_model") {
		t.Fatalf("not_run 缺原因应报错: %v", err)
	}
	m.Classes[0].LiveModel.Reason = "未跑：无配置"
	m.Classes[0].E2E.Reason = "不适用：无演练环境"
	if err := m.Validate(); err != nil {
		t.Fatalf("带原因不应报错: %v", err)
	}
	m.Classes[0].Replay.Status = "done"
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "非法状态") {
		t.Fatalf("非法状态应报错: %v", err)
	}
}

// 人读快照锚定：docs/eval-coverage.md 必须与「当前夹具 + fake 回放」
// 重新生成的矩阵逐字节一致（保证文档与夹具实际一致，#20 验收）。
func TestCoverageDocSnapshot(t *testing.T) {
	m, _ := buildReplayMatrix(t)
	want := m.Markdown()
	if *updateCoverageDoc {
		path := filepath.Clean(coverageDocPath)
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatalf("写快照失败: %v", err)
		}
		return
	}
	raw, err := os.ReadFile(filepath.Clean(coverageDocPath))
	if err != nil {
		t.Fatalf("读 %s 失败（快照缺失？重跑 go test ./internal/diag/eval -run TestCoverageDocSnapshot -update）: %v",
			coverageDocPath, err)
	}
	if string(raw) != want {
		t.Fatal("docs/eval-coverage.md 与当前夹具/回放口径不一致：重跑 go test ./internal/diag/eval -run TestCoverageDocSnapshot -update 重新生成")
	}
}
