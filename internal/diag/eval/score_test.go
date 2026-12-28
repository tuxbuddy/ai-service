package eval

import (
	"math"
	"testing"
)

// 根因判定三态（root-cause-hit/v2，#19）：
// 明确命中 / 明确未命中 / 待复核（不计入命中）。
// 覆盖 #19 复现表格（否定结论、单字符、正确命中）+ 中英文否定、
// 无关短串、只列候选、正确同义词、多根因含排除项等对照。
func TestJudgeRootCause(t *testing.T) {
	oomExpected := "内存耗尽触发 OOM Kill"
	oomAliases := []string{"oom", "oom kill"}
	cases := []struct {
		name       string
		actual     string
		expected   string
		aliases    []string
		wantStatus RootCauseStatus
	}{
		// ===== #19 复现表格 =====
		{"否定结论不命中", "已排除 OOM，根因是磁盘写满", oomExpected, oomAliases, RootCauseMiss},
		{"单字符不互含命中", "o", oomExpected, oomAliases, RootCauseMiss},
		{"正确命中保持", "OOM Kill", oomExpected, oomAliases, RootCauseHit},
		// ===== 命中面 =====
		{"exact", "内存耗尽触发 OOM Kill", oomExpected, nil, RootCauseHit},
		{"归一化大小写标点", "OOM-Kill!", "oom kill", nil, RootCauseHit},
		{"别名命中", "被 OOM killer 杀掉", oomExpected, oomAliases, RootCauseHit},
		{"互含（实际更短，有区分度短别名）", "坏道", "磁盘介质故障（坏道）导致 IO 延迟飙升", nil, RootCauseHit},
		{"互含（别名更短）", "上游链路丢包导致 TCP 重传风暴", "网络拥塞", []string{"丢包"}, RootCauseHit},
		{"正确同义词别名", "内存不足导致进程被杀", oomExpected, []string{"内存不足"}, RootCauseHit},
		{"候选前缀出现在长句（无否定）", "系统日志显示发生OOMKill", oomExpected, oomAliases, RootCauseHit},
		// ===== 否定面（中英文） =====
		{"中文不是", "根因不是 OOM，而是磁盘写满", oomExpected, oomAliases, RootCauseMiss},
		{"中文并未出现", "磁盘并未发生 OOM Kill，瓶颈在 IO", oomExpected, oomAliases, RootCauseMiss},
		{"英文 not", "It is not an OOM kill; disk is full", oomExpected, oomAliases, RootCauseMiss},
		{"英文 ruled out", "OOM kill has been ruled out by logs", oomExpected, oomAliases, RootCauseMiss},
		{"多根因含排除项", "磁盘写满；已排除 OOM Kill", oomExpected, oomAliases, RootCauseMiss},
		// ===== 无关/短串 =====
		{"无关不命中", "DNS 解析失败", oomExpected, oomAliases, RootCauseMiss},
		{"无关短串不命中", "x", oomExpected, []string{"x"}, RootCauseMiss},
		{"英文 no 不作否定线索误伤", "there is no denying the OOM kill happened", oomExpected, oomAliases, RootCauseHit},
		{"空 actual 不命中", "", oomExpected, oomAliases, RootCauseMiss},
		{"空期望与别名", "任何结论", "", nil, RootCauseMiss},
		// ===== 待复核（存疑/列举措辞，不计入命中） =====
		{"可能是（存疑）", "可能是 OOM Kill 导致", oomExpected, oomAliases, RootCauseReview},
		{"疑似（存疑）", "疑似 OOM Kill", oomExpected, oomAliases, RootCauseReview},
		{"只列候选（或）", "可能是 OOM 或磁盘写满", oomExpected, oomAliases, RootCauseReview},
		{"英文 maybe", "maybe an OOM kill", oomExpected, oomAliases, RootCauseReview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := JudgeRootCause(tc.actual, tc.expected, tc.aliases)
			if got.Status != tc.wantStatus {
				t.Fatalf("Judge(%q,%q,%v)=%v(%s) want %v", tc.actual, tc.expected, tc.aliases,
					got.Status, got.Reason, tc.wantStatus)
			}
			if got.Reason == "" {
				t.Fatal("判定必须带人可读依据（#19 验收 3）")
			}
		})
	}
}

// B09 included "触发 OOM" in the aliases. The cue "未触发" can
// therefore end before a candidate or overlap its leading verb.
func TestTriggerNegation(t *testing.T) {
	for _, tc := range []struct {
		actual  string
		aliases []string
		want    RootCauseStatus
	}{
		{"内存使用在正常范围内，未触发OOM机制", []string{"触发 OOM"}, RootCauseMiss},
		{"容器并未触发 OOM Kill", []string{"OOM Kill"}, RootCauseMiss},
		{"未触发 OOM Kill", []string{"OOM", "触发 OOM Kill"}, RootCauseMiss},
		{"未触发临时文件清理", []string{"触发临时文件清理"}, RootCauseMiss},
		{"未触发告警，但已有 OOM Kill 记录", []string{"OOM Kill"}, RootCauseHit},
		{"未完成复测，确实触发 OOM", []string{"触发 OOM"}, RootCauseHit},
		{"疑似触发 OOM", []string{"触发 OOM"}, RootCauseReview},
		{"前窗未触发 OOM，后窗确认触发 OOM", []string{"触发 OOM"}, RootCauseHit},
		{"前窗未触发 OOM，后窗疑似触发 OOM", []string{"触发 OOM"}, RootCauseReview},
		{"前窗未触发 OOM，后窗也未触发 OOM", []string{"触发 OOM"}, RootCauseMiss},
	} {
		t.Run(tc.actual, func(t *testing.T) {
			got := JudgeRootCause(tc.actual, "内核内存耗尽", tc.aliases)
			if got.Status != tc.want {
				t.Fatalf("got %v (%s), want %v", got.Status, got.Reason, tc.want)
			}
		})
	}
}

// 规则版本常量稳定（报告口径可追溯）。
func TestRootCauseHitRuleVersion(t *testing.T) {
	if RootCauseHitRuleVersion != "root-cause-hit/v4" {
		t.Fatalf("rule version = %q", RootCauseHitRuleVersion)
	}
}

// v3 语义区间继承（#20 试点负样本暴露的 v2 误判面）：存疑/否定长候选
// （整句期望根因）覆盖区间内出现的短别名继承同一语义，不因超出词窗
// 被误判命中。
func TestJudgeRootCauseRegionInheritance(t *testing.T) {
	trap := "数据盘 nvme1n1 单盘 IO 瓶颈（await/util 打满）导致写路径 IO 等待"
	// 存疑长句（疑似 + 整句期望根因）：别名 "await"/"io 等待" 深处出现、
	// 距「疑似」远超 8 rune 词窗，应继承存疑 → Review（v2 会误判 Hit）。
	got := JudgeRootCause("疑似"+trap+"；但关键证据不足，待复核确认", trap, []string{"await", "io 等待"})
	if got.Status != RootCauseReview {
		t.Fatalf("存疑长句内的别名应继承存疑: %v(%s)", got.Status, got.Reason)
	}
	// 否定长句（已排除 + 整句期望根因）：别名深处出现，继承否定 → Miss。
	got = JudgeRootCause("已排除"+trap+"，根因是后端存储抖动", trap, []string{"await", "io 等待"})
	if got.Status != RootCauseMiss {
		t.Fatalf("否定长句内的别名应继承否定: %v(%s)", got.Status, got.Reason)
	}
	// 对照：同一长句非存疑/否定措辞 → 命中不变。
	got = JudgeRootCause(trap+"，已确认", trap, []string{"await", "io 等待"})
	if got.Status != RootCauseHit {
		t.Fatalf("非存疑措辞应命中: %v(%s)", got.Status, got.Reason)
	}
}

// 相似度：相同=1、无交=0、部分重叠在 (0,1)；空串=0。
func TestRootCauseSimilarity(t *testing.T) {
	if got := RootCauseSimilarity("内存耗尽触发 OOM Kill", "内存耗尽触发 OOM Kill"); math.Abs(got-1) > 1e-9 {
		t.Fatalf("相同应为 1: %v", got)
	}
	if got := RootCauseSimilarity("磁盘坏道", "DNS 解析失败"); got != 0 {
		t.Fatalf("无交应为 0: %v", got)
	}
	got := RootCauseSimilarity("内存耗尽触发 OOM Kill", "内存不足导致进程被杀")
	if got <= 0 || got >= 1 {
		t.Fatalf("部分重叠应在 (0,1): %v", got)
	}
	if got := RootCauseSimilarity("", "x"); got != 0 {
		t.Fatalf("空串应为 0: %v", got)
	}
}

// 证据覆盖：precision/recall/F1 集合口径（去重、空引用、全覆盖）。
func TestScoreEvidence(t *testing.T) {
	// 引用 2 条命中 1 条期望：precision=0.5 recall=0.5 f1=0.5
	s := ScoreEvidence([]string{"ev_001", "ev_009"}, []string{"ev_001", "ev_002"})
	if s.Precision != 0.5 || s.Recall != 0.5 || s.F1 != 0.5 {
		t.Fatalf("score=%+v", s)
	}
	// 全命中（引用含重复）：precision=1 recall=1。
	s = ScoreEvidence([]string{"ev_001", "ev_001", "ev_002"}, []string{"ev_001", "ev_002"})
	if s.Precision != 1 || s.Recall != 1 || s.F1 != 1 {
		t.Fatalf("score=%+v", s)
	}
	// 空引用：全 0（绝不虚报覆盖）。
	s = ScoreEvidence(nil, []string{"ev_001"})
	if s.Precision != 0 || s.Recall != 0 || s.F1 != 0 {
		t.Fatalf("score=%+v", s)
	}
	// 空期望：全 0（schema 侧保证非空，这里兜底）。
	s = ScoreEvidence([]string{"ev_001"}, nil)
	if s.Precision != 0 || s.Recall != 0 {
		t.Fatalf("score=%+v", s)
	}
}

// v3 语义区间继承必须与别名的声明顺序无关：覆盖区间只会来自循环中已
// 处理的候选，短别名若先于它所在的长别名被判定，则无区间可继承——
// 距存疑线索又超过 8 rune 前窗——会被误判命中（issue #20 评审发现）。
func TestJudgeRootCauseRegionInheritanceOrderIndependent(t *testing.T) {
	actual := "疑似容器 cgroup 的 CPU 被限流导致延迟，需进一步确认"
	expected := "内存不足" // 不出现在结论里
	long := "cgroup 的 CPU 被限流"
	short := "限流" // 距「疑似」超过 negationWindow，自身判不出存疑

	// 前置：短别名单独出现时确实判不出存疑（否则本用例测不到顺序问题） {
	if v := JudgeRootCause(actual, expected, []string{short}); v.Status != RootCauseHit {
		t.Fatalf("前置不成立：短别名单独判定应为 Hit，got %v（%s）", v.Status, v.Reason)
	}
	for _, aliases := range [][]string{{long, short}, {short, long}} {
		v := JudgeRootCause(actual, expected, aliases)
		if v.Status != RootCauseReview {
			t.Errorf("aliases=%v：status=%v（%s），want Review（短别名落在存疑长候选区间内应继承存疑语义）",
				aliases, v.Status, v.Reason)
		}
	}
}
