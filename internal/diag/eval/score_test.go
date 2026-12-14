package eval

import (
	"math"
	"testing"
)

// 根因命中：归一化 exact / 别名 / 互含命中；无关与空串不命中。
func TestRootCauseHit(t *testing.T) {
	cases := []struct {
		name     string
		actual   string
		expected string
		aliases  []string
		want     bool
	}{
		{"exact", "内存耗尽触发 OOM Kill", "内存耗尽触发 OOM Kill", nil, true},
		{"归一化大小写标点", "OOM-Kill!", "oom kill", nil, true},
		{"别名命中", "被 OOM killer 杀掉", "内存耗尽触发 OOM Kill", []string{"oom", "oom kill"}, true},
		{"互含（实际更短）", "坏道", "磁盘介质故障（坏道）导致 IO 延迟飙升", nil, true},
		{"互含（别名更短）", "上游链路丢包导致 TCP 重传风暴", "网络拥塞", []string{"丢包"}, true},
		{"无关不命中", "DNS 解析失败", "内存耗尽触发 OOM Kill", []string{"oom"}, false},
		{"空 actual 不命中", "", "内存耗尽触发 OOM Kill", []string{"oom"}, false},
		{"空期望与别名", "任何结论", "", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RootCauseHit(tc.actual, tc.expected, tc.aliases); got != tc.want {
				t.Fatalf("RootHit(%q,%q,%v)=%v want %v", tc.actual, tc.expected, tc.aliases, got, tc.want)
			}
		})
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
