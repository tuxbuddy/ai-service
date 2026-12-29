package model

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/diag/evidence"
)

func trendRecords() []*evidence.Record {
	// The order of injection is unrelated to RFC3339 event time.
	return []*evidence.Record{
		{EvidenceID: "ev_009", AgentID: 8, ResourceID: "web", Source: "probe", Kind: "http.request.duration.p95", Unit: "ms", Window: "40s", ObservedAt: "2026-01-01T00:00:40.125Z", Value: 21.525, Quality: "valid"},
		{EvidenceID: "ev_004", AgentID: 8, ResourceID: "web", Source: "probe", Kind: "http.request.duration.p95", Unit: "ms", Window: "40s", ObservedAt: "2026-01-01T08:00:00.125+08:00", Value: 77.789, Quality: "valid"},
		{EvidenceID: "ev_003", AgentID: 8, ResourceID: "web", Kind: "process.exit_code", Unit: "code", ObservedAt: "2026-01-01T00:02:30Z", Value: 137, Quality: "valid"},
	}
}

func TestObservationConsistency(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"descending values called a rise", "事务写入 P99 延迟从92.8ms升至6.2ms", "变化方向"},
		{"growing values called a drop", "耗时由 10 毫秒降低到 30 毫秒。", "变化方向"},
		{"percent", "占用从12%下降至50%", "变化方向"},
		{"english arithmetic", "Latency increased from 54 ms to 9 ms.", "变化方向"},
		{"full width", "延迟从 94.0 毫秒 上升至 6.0 毫秒", "变化方向"},
		{"rounded reversed P95", "r1 的 P95 延迟从 21.5ms 上升至 77.8ms，随后恢复", "先后顺序"},
		{"descending reversed P95", "p95 从21.525ms升至77.789ms", "先后顺序"},
		{"english reversed", "HTTP p95 rose from 21.5ms to 77.8ms", "先后顺序"},
		{"exit signal", "退出码 137（SIGSEGV）表明段错误", "信号"},
		{"english exit signal", "Exit code 137 (SIGTERM)", "信号"},
		{"normal exit reading", "进程退出码137（SIGKILL），仍需核对内存事件", ""},
		{"real trend", "p95 从77.8ms降至21.5ms", ""},
		{"same reported precision", "P95 从 77.789ms 下降至 21.525ms", ""},
		{"other metric", "p99 从21.5ms上升至77.8ms", ""},
		{"do not infer oom", "旧容器以退出码 137 结束，是否被 OOM kill 尚需进一步确认", ""},
		{"different units", "时延由 900ms 升至 1.2s", ""},
		{"different kinds", "内存从30MB上升至2GB", ""},
		{"different precision", "请求耗时从9.01ms升至12.19ms", ""},
		{"conditional", "如果 P95 从 21.5ms 上升至 77.8ms，再检查 CPU", ""},
		{"denied", "p95 并没有从 92.8ms 升至 6.2ms", ""},
		{"same value", "用量从2.1%降至2.1%，显示精度不足", ""},
		{"exit without matching data", "退出码 139（SIGSEGV）通常需要检查崩溃日志", ""},
		{"exit comparison", "退出码 137 与 SIGSEGV 的关系需要核对", ""},
		{"changed tracking", "吞吐量增加，延迟下降", ""},
		{"version number", "app95 从21.5ms升至77.8ms", ""},
		{"different percentile", "P950 从21.5ms升至77.8ms", ""},
		{"non time unit", "Latency rose from 10 s to 5 samples.", ""},
		{"unit suffix", "带宽从12MB增加到9MB/s", ""},
		{"independent clauses", "P95 没有异常。平均等待从21.5ms升至77.8ms", ""},
		{"separate metrics", "报告列出 P95，均值从21.5ms升至77.8ms", ""},
		{"negative clause", "P95 did not rise. Latency fell from 9 ms to 12 ms.", "变化方向"},
		{"conditional example", "假设 P95 从21.5ms上升至77.8ms，需要扩容", ""},
		{"incorrect citation denied", "把退出码137（SIGSEGV）这样标注是错误的", ""},
		{"simulated comparison", "如果退出码137（SIGSEGV）为真，则要检查日志", ""},
		{"Markdown", "从 **50ms** 降至 **110ms**", "变化方向"},
		{"qualifier without comparison", "P95 由上周的 20ms 逐步升高，峰值超过 75ms", ""},
		{"previous clause independent", "没有发生超时，P95 从21.5ms升至77.8ms", "先后顺序"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := DiagnosisConclusion{Phenomenon: "慢请求", RootCause: tc.text, EvidenceIDs: []string{"ev_004", "ev_009", "ev_003"}, Status: ConclusionStatusUnverified, Valid: true}
			err := c.SealObservation(trendRecords())
			if tc.want == "" {
				if err != nil || !c.Valid || c.InvalidReason != "" {
					t.Fatalf("unexpected rejection: %+v %v", c, err)
				}
			} else if err == nil || c.Valid || !strings.Contains(c.InvalidReason, tc.want) || c.RootCause != tc.text {
				t.Fatalf("expected rejection with %q and original answer retained: %+v %v", tc.want, c, err)
			}
		})
	}
}

func TestObservationConsistencyMalformedSnapshot(t *testing.T) {
	rec := trendRecords()[0]
	for _, rows := range [][]*evidence.Record{{nil}, {rec, rec}} {
		c := &DiagnosisConclusion{Phenomenon: "写入", RootCause: "写盘过慢", EvidenceIDs: []string{"ev_009"}}
		result := FinalizeModelReply(c, rows, "原问题", "事务写入从48ms升至15ms")
		if result.Valid || result.ObservationConflict != "trend_direction" {
			t.Fatalf("inconsistent prose survived %+v", result)
		}
	}
	missing := FinalizeModelReply(nil, nil, "事务写入从48ms升至15ms", "尚待核对")
	if missing.Valid || missing.ObservationConflict != "" || missing.CitesEvidence() {
		t.Fatalf("mistook operator text for model claim: %+v", missing)
	}
}

func TestObservationConsistencyClaimsAndClientFields(t *testing.T) {
	const wrong = "写入从24ms升至8ms"
	for _, tc := range []struct {
		name   string
		edit   func(*DiagnosisConclusion)
		report string
	}{
		{"action", func(c *DiagnosisConclusion) { c.SuggestedActions = []string{"检查 I/O", wrong} }, ""},
		{"phenomenon", func(c *DiagnosisConclusion) { c.Phenomenon = wrong }, ""},
		{"missing citation", func(c *DiagnosisConclusion) { c.EvidenceIDs = nil }, wrong},
		{"no root", func(c *DiagnosisConclusion) { c.RootCause = "" }, wrong},
		{"self confirmed", func(c *DiagnosisConclusion) { c.Status = "verified" }, wrong},
		{"refusal narrative", func(c *DiagnosisConclusion) { c.Status = "blocked"; c.RootCause = "证据不足，无法归因" }, wrong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := DiagnosisConclusion{Phenomenon: "写入", RootCause: "写盘过慢", EvidenceIDs: []string{"ev_004"}, Valid: true, ObservationConflict: "spoof"}
			tc.edit(&c)
			if err := c.SealObservationWithReport(trendRecords(), tc.report); err == nil || c.Valid || c.ObservationConflict != "trend_direction" || strings.Contains(c.InvalidReason, wrong) {
				t.Fatalf("contradiction not isolated: %+v", c)
			}
		})
	}
	c := DiagnosisConclusion{Phenomenon: "写入", RootCause: "写盘过慢", EvidenceIDs: []string{"ev_004"}, ObservationConflict: "spoof", InvalidReason: "spoof"}
	if err := c.SealObservation(trendRecords()); err != nil || !c.Valid || c.ObservationConflict != "" || c.InvalidReason != "" {
		t.Fatalf("model controlled validation %+v", c)
	}
}

func TestObservationConsistencyComparesOnlyAnUnambiguousPair(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([]*evidence.Record) *evidence.Record
	}{
		{"different agent", func(r []*evidence.Record) *evidence.Record { r[0].AgentID++; return nil }},
		{"different target", func(r []*evidence.Record) *evidence.Record { r[0].ResourceID = "another"; return nil }},
		{"different window", func(r []*evidence.Record) *evidence.Record { r[0].Window = "3m"; return nil }},
		{"different kind", func(r []*evidence.Record) *evidence.Record { r[0].Kind = "request.p99"; return nil }},
		{"different source", func(r []*evidence.Record) *evidence.Record { r[0].Source = "other"; return nil }},
		{"different unit", func(r []*evidence.Record) *evidence.Record { r[0].Unit = "s"; return nil }},
		{"different labels", func(r []*evidence.Record) *evidence.Record { r[0].Labels = map[string]any{"pod": "a"}; return nil }},
		{"indistinguishable timestamps", func(r []*evidence.Record) *evidence.Record { r[0].ObservedAt = r[1].ObservedAt; return nil }},
		{"unusable point", func(r []*evidence.Record) *evidence.Record {
			r[0].Quality = "stale"
			r[0].Value = nil
			r[0].Reason = "gap"
			return nil
		}},
		{"uncited point", func(r []*evidence.Record) *evidence.Record { r[0].EvidenceID = "ev_042"; return nil }},
		{"unparseable reading", func(r []*evidence.Record) *evidence.Record { r[0].Value = "21.5ms per query"; return nil }},
		{"same endpoints again", func(r []*evidence.Record) *evidence.Record {
			other := *r[1]
			other.EvidenceID = "ev_010"
			other.ObservedAt = "2026-01-01T00:03:30Z"
			return &other
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := trendRecords()
			ids := []string{"ev_004"}
			if extra := tc.change(items); extra != nil {
				items = append(items, extra)
				ids = append(ids, extra.EvidenceID)
			}
			if items[0].EvidenceID == "ev_009" {
				ids = append(ids, "ev_009")
			}
			c := DiagnosisConclusion{Phenomenon: "慢请求", RootCause: "P95 从21.5ms上升至77.8ms", EvidenceIDs: ids}
			if err := c.SealObservation(items); err != nil || !c.Valid {
				t.Fatalf("ambiguous comparison rejected: %v", err)
			}
		})
	}
}
