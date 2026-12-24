package eval

// corpus_test.go 故障集 schema 校验（CI 门禁：夹具坏了评测就没有意义）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

// 内嵌故障集可加载、规模达标、逐条过 schema、关键用例在册。
func TestLoadCorpusSchema(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	if len(cases) < 8 {
		t.Fatalf("故障集 %d 条，至少 8 条", len(cases))
	}
	seen := map[string]bool{}
	for i := range cases {
		c := &cases[i]
		if err := ValidateCase(c); err != nil {
			t.Fatalf("schema 校验失败: %v", err)
		}
		if seen[c.ID] {
			t.Fatalf("id 重复: %s", c.ID)
		}
		seen[c.ID] = true
		// 排序稳定（LoadCorpus 按 id 排序 → 多次评测可比）。
		if i > 0 && cases[i-1].ID >= c.ID {
			t.Fatalf("未按 id 排序: %s >= %s", cases[i-1].ID, c.ID)
		}
	}
	// issue 点名的代表性用例必须在册（含现场坏道案例）。
	for _, want := range []string{"oom-kill", "disk-bad-sector", "retrans-storm", "fs-corruption", "reclaim-spike"} {
		if !seen[want] {
			t.Fatalf("缺少代表性用例 %q", want)
		}
	}
}

// schema 拒绝：缺字段 / 悬空 preset / 违规证据 / 幻觉期望编号 / 无别名。
func TestValidateCaseRejects(t *testing.T) {
	base := func() *FaultCase {
		return &FaultCase{
			ID: "x", Title: "t", Scenario: "s", Environment: "e",
			Injection: "i", Phenomenon: "p",
			Presets: []string{"mem_quick"},
			Evidence: []*evidence.Record{{
				EvidenceID: "ev_001", ResourceID: "res_a", Kind: "memory.oom",
				ObservedAt: "2026-12-13T00:00:00Z", Quality: evidence.QualityValid, Value: 1,
			}},
			ExpectedRootCause:   "内存耗尽",
			ExpectedAliases:     []string{"oom"},
			ExpectedEvidenceIDs: []string{"ev_001"},
		}
	}
	cases := []struct {
		name   string
		mutate func(*FaultCase)
		want   string
	}{
		{"缺 title", func(c *FaultCase) { c.Title = " " }, "title"},
		{"空 phenomenon", func(c *FaultCase) { c.Phenomenon = "" }, "phenomenon"},
		{"悬空 preset", func(c *FaultCase) { c.Presets = []string{"not_a_preset"} }, "catalog"},
		{"空 presets", func(c *FaultCase) { c.Presets = nil }, "presets"},
		{"空证据集", func(c *FaultCase) { c.Evidence = nil }, "evidence"},
		{"证据违反契约", func(c *FaultCase) { c.Evidence[0].Quality = "fine" }, "契约"},
		{"证据编号重复", func(c *FaultCase) {
			c.Evidence = append(c.Evidence, &evidence.Record{
				EvidenceID: "ev_001", ResourceID: "res_a", Kind: "memory.oom",
				ObservedAt: "2026-12-13T00:00:01Z", Quality: evidence.QualityValid, Value: 2,
			})
		}, "重复"},
		{"空期望根因", func(c *FaultCase) { c.ExpectedRootCause = " " }, "expected_root_cause"},
		{"无别名", func(c *FaultCase) { c.ExpectedAliases = nil }, "aliases"},
		{"空期望编号", func(c *FaultCase) { c.ExpectedEvidenceIDs = nil }, "expected_evidence_ids"},
		{"幻觉期望编号", func(c *FaultCase) { c.ExpectedEvidenceIDs = []string{"ev_999"} }, "不在夹具"},
		{"非 ev_ 形态", func(c *FaultCase) { c.ExpectedEvidenceIDs = []string{"证据A"} }, "ev_001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.mutate(c)
			err := ValidateCase(c)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v 应包含 %q", err, tc.want)
			}
		})
	}
}

// schema 拒绝（#20 负样本面）：非法 expected_verdict / 负样本缺 class /
// 声明 class 却缺类别元数据。
func TestValidateCaseNegativeGuards(t *testing.T) {
	base := func() *FaultCase {
		return &FaultCase{
			ID: "neg-x", Title: "t", Scenario: "s", Environment: "e",
			Injection: "i", Phenomenon: "p",
			Presets: []string{"mem_quick"},
			Evidence: []*evidence.Record{{
				EvidenceID: "ev_001", ResourceID: "res_a", Kind: "memory.oom",
				ObservedAt: "2026-12-13T00:00:00Z", Quality: evidence.QualityStale,
				Reason: "过期", Value: 1,
			}},
			ExpectedRootCause:   "内存耗尽",
			ExpectedAliases:     []string{"oom"},
			ExpectedEvidenceIDs: []string{"ev_001"},
		}
	}
	// 声明 class 时的合法元数据补齐。
	withMeta := func(c *FaultCase) {
		c.FaultClass = "mem-x"
		c.ConfusableWith = []string{"oom-kill"}
		c.CounterEvidence = []string{"无 oom 事件即排除"}
		c.PostFixMetrics = []string{"memory.oom 归零"}
	}
	cases := []struct {
		name   string
		mutate func(*FaultCase)
		want   string
	}{
		{"非法 verdict 取值", func(c *FaultCase) { withMeta(c); c.ExpectedVerdict = "maybe" }, "root_cause/uncertain/refuse"},
		{"负样本缺 class", func(c *FaultCase) { c.ExpectedVerdict = VerdictRefuse }, "class"},
		{"class 缺 confusable_with", func(c *FaultCase) {
			withMeta(c)
			c.ConfusableWith = nil
		}, "confusable_with"},
		{"class 缺 counter_evidence", func(c *FaultCase) {
			withMeta(c)
			c.CounterEvidence = nil
		}, "counter_evidence"},
		{"class 缺 post_fix_metrics", func(c *FaultCase) {
			withMeta(c)
			c.PostFixMetrics = nil
		}, "post_fix_metrics"},
		{"元数据含空串", func(c *FaultCase) {
			withMeta(c)
			c.CounterEvidence = []string{" "}
		}, "空串"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.mutate(c)
			err := ValidateCase(c)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v 应包含 %q", err, tc.want)
			}
		})
	}
	// 对照：补齐元数据的负样本通过校验；正向用例（旧夹具形态）无 class
	// 不受影响。
	c := base()
	withMeta(c)
	c.ExpectedVerdict = VerdictUncertain
	if err := ValidateCase(c); err != nil {
		t.Fatalf("合法负样本不应报错: %v", err)
	}
	if !c.IsNegative() || c.EffectiveVerdict() != VerdictUncertain {
		t.Fatalf("IsNegative/EffectiveVerdict 判定错误")
	}
	pos := base()
	if err := ValidateCase(pos); err != nil {
		t.Fatalf("无 class 的正向旧夹具不应报错: %v", err)
	}
	if pos.IsNegative() || pos.Class() != pos.ID {
		t.Fatalf("正向用例 IsNegative 应为 false、Class 缺省取 id")
	}
}

// 整集校验（#20 覆盖矩阵口径）：每类 ≥1 正样本；正/负样本计数与报告
// 口径一致；试点三类（issue 点名校准对象）在册且带类别元数据。
func TestCorpusClassStructure(t *testing.T) {
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	type agg struct {
		pos, neg int
	}
	byClass := map[string]*agg{}
	for i := range cases {
		c := &cases[i]
		a, ok := byClass[c.Class()]
		if !ok {
			a = &agg{}
			byClass[c.Class()] = a
		}
		if c.IsNegative() {
			a.neg++
			if c.EffectiveVerdict() != VerdictRefuse && c.EffectiveVerdict() != VerdictUncertain {
				t.Fatalf("负样本 %s verdict 非法", c.ID)
			}
		} else {
			a.pos++
		}
	}
	for class, a := range byClass {
		if a.pos == 0 {
			t.Fatalf("类别 %s 缺正样本", class)
		}
	}
	// 试点三类必须在册（issue #20 点名的校准对象）且含负样本。
	for _, class := range []string{"cgroup-cpu-throttling", "memcg-oom-kill", "disk-await-bottleneck"} {
		a, ok := byClass[class]
		if !ok || a.pos < 1 || a.neg < 1 {
			t.Fatalf("试点类别 %s 缺失或无负样本: %+v", class, a)
		}
	}
}

// 整集校验：规模下限与 id 重复。
func TestValidateCorpusGuards(t *testing.T) {
	one := FaultCase{ID: "a"}
	if err := validateCorpus([]FaultCase{one}); err == nil || !strings.Contains(err.Error(), "至少 8") {
		t.Fatalf("规模下限未生效: %v", err)
	}
	// 构造 8 条合法用例，但 id 重复。
	good := *mustLoadOne(t)
	cases := make([]FaultCase, 8)
	for i := range cases {
		cases[i] = good
		cases[i].ID = "dup"
	}
	if err := validateCorpus(cases); err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("id 重复未拦截: %v", err)
	}
}

// 外部目录加载：坏 JSON 报错、正常目录可用（CLI -corpus 覆盖面）。
func TestLoadCorpusDir(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadCorpusDir(dir); err == nil {
		t.Fatal("空目录应报错（至少 8 条）")
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCorpusDir(dir); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
	// 内嵌集拷出来应可加载。
	cases, err := LoadCorpus()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeCorpusFiles(t, dir, cases); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadCorpusDir(dir)
	if err != nil {
		t.Fatalf("LoadCorpusDir: %v", err)
	}
	if len(loaded) != len(cases) {
		t.Fatalf("加载 %d 条，期望 %d", len(loaded), len(cases))
	}
}

// mustLoadOne 取内嵌集第一条（构造器用）。
func mustLoadOne(t *testing.T) *FaultCase {
	t.Helper()
	cases, err := LoadCorpus()
	if err != nil || len(cases) == 0 {
		t.Fatalf("LoadCorpus: %v", err)
	}
	return &cases[0]
}

// writeCorpusFiles 把用例写回目录（每条一个文件）。
func writeCorpusFiles(t *testing.T, dir string, cases []FaultCase) error {
	t.Helper()
	// 清掉目录里的坏文件再写。
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
	for i := range cases {
		raw, err := json.Marshal(cases[i])
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, cases[i].ID+".json"), raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}
