package evidence

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func sampleEvent(eventID string) upstreamEvent {
	obs, _ := time.Parse(time.RFC3339, "2026-12-13T08:00:05.123456+08:00")
	return upstreamEvent{
		EventID:    eventID,
		AgentID:    7,
		ResourceID: "res_node_a",
		Kind:       "memory.oom",
		Severity:   "critical",
		Value:      new(0.0),
		Unit:       "count",
		Labels:     `{"pid":1234,"comm":"java"}`,
		Quality:    QualityValid,
		ObservedAt: obs,
		IngestedAt: obs,
	}
}

// 归一化：valid 事件保留 value、清空 reason、时间归一化为 RFC3339 UTC 秒精度，
// ev_### 编号按去重后的顺序分配。
func TestNormalizeEventsValidKeepsValue(t *testing.T) {
	recs := NormalizeEvents([]upstreamEvent{sampleEvent("fp-1")}, "15m0s")
	if len(recs) != 1 {
		t.Fatalf("len=%d want 1", len(recs))
	}
	r := recs[0]
	if r.EvidenceID != "ev_001" {
		t.Fatalf("evidence_id=%q want ev_001", r.EvidenceID)
	}
	if r.Quality != QualityValid {
		t.Fatalf("quality=%q want valid", r.Quality)
	}
	if r.Value == nil {
		t.Fatal("valid 事件必须保留 value")
	}
	if r.Reason != "" {
		t.Fatalf("valid 事件 reason 必须为空，got %q", r.Reason)
	}
	if r.ObservedAt != "2026-12-13T00:00:05Z" {
		t.Fatalf("observed_at=%q want RFC3339 UTC 秒精度", r.ObservedAt)
	}
	if r.ResourceID != "res_node_a" {
		t.Fatalf("resource_id=%q", r.ResourceID)
	}
	if r.Window != "15m0s" {
		t.Fatalf("window=%q", r.Window)
	}
	if r.Labels["pid"] == nil || r.Labels["comm"] != "java" {
		t.Fatalf("labels 解析失败: %v", r.Labels)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("归一化后应满足契约: %v", err)
	}
}

// 归一化（防误判核心）：unsupported/stale/error 绝不伪装成 0——value 必须丢弃，
// reason 必须存在（上游缺失时补说明性 reason，而不是编造读数）。
func TestNormalizeEventsNonValidDropsValueKeepsReason(t *testing.T) {
	stale := sampleEvent("fp-2")
	stale.Kind = "sched.runqlat"
	stale.Quality = QualityStale
	stale.Value = new(42.0)
	stale.Reason = "采样过期"

	unsupported := sampleEvent("fp-3")
	unsupported.Kind = "blockio.latency"
	unsupported.Quality = QualityUnsupported
	unsupported.Value = new(0.0)

	errRow := sampleEvent("fp-4")
	errRow.Kind = "net.tcp_retrans"
	errRow.Quality = QualityError
	errRow.Reason = "  "

	recs := NormalizeEvents([]upstreamEvent{stale, unsupported, errRow}, "15m0s")
	if len(recs) != 3 {
		t.Fatalf("len=%d want 3", len(recs))
	}
	for i, want := range []string{QualityStale, QualityUnsupported, QualityError} {
		r := recs[i]
		if r.Quality != want {
			t.Fatalf("rec[%d].quality=%q want %q", i, r.Quality, want)
		}
		if r.Value != nil {
			t.Fatalf("rec[%d] quality=%s 不得携带 value: %v", i, want, r.Value)
		}
		if r.Reason == "" {
			t.Fatalf("rec[%d] quality=%s 必须带 reason", i, want)
		}
		if err := r.Validate(); err != nil {
			t.Fatalf("rec[%d] 契约校验: %v", i, err)
		}
	}
	// 上游 reason 为空时补说明，不编造读数。
	if recs[2].Reason == "" || recs[2].Reason == "采集失败" && len(recs[2].Reason) < 5 {
		t.Fatalf("error 记录 reason 应有说明: %q", recs[2].Reason)
	}
}

// 归一化：非法 quality 按 error 处理并说明；resource_id 缺失回退 agent:<id>；
// observed_at 缺失降级 error 并以入库时间代替（时间必须可判）。
func TestNormalizeEventsDegradedFields(t *testing.T) {
	bad := sampleEvent("fp-5")
	bad.Quality = "looks-fine"
	recs := NormalizeEvents([]upstreamEvent{bad}, "15m")
	if recs[0].Quality != QualityError {
		t.Fatalf("quality=%q want error", recs[0].Quality)
	}
	if recs[0].Value != nil {
		t.Fatal("非法 quality 不得保留 value")
	}
	if recs[0].Reason == "" {
		t.Fatal("非法 quality 必须说明")
	}

	noRes := sampleEvent("fp-6")
	noRes.ResourceID = ""
	recs = NormalizeEvents([]upstreamEvent{noRes}, "15m")
	if recs[0].ResourceID != "agent:7" {
		t.Fatalf("resource_id=%q want agent:7", recs[0].ResourceID)
	}

	noTime := sampleEvent("fp-7")
	noTime.ObservedAt = time.Time{}
	recs = NormalizeEvents([]upstreamEvent{noTime}, "15m")
	if recs[0].ObservedAt == "" {
		t.Fatal("observed_at 缺失时必须以入库时间代替（时间必须可判）")
	}
	if recs[0].Quality == QualityValid {
		t.Fatal("观测时间缺失不得保持 valid（读数时间不可判）")
	}
	if err := recs[0].Validate(); err != nil {
		t.Fatalf("降级后应仍满足契约: %v", err)
	}
}

// 去重：event_id 指纹首个胜出，保持顺序；无 event_id 的行不去重。
func TestDedupByEventID(t *testing.T) {
	rows := []upstreamEvent{sampleEvent("fp-a"), sampleEvent("fp-a"), sampleEvent("fp-b")}
	recs := NormalizeEvents(rows, "15m")
	if len(recs) != 2 {
		t.Fatalf("len=%d want 2（spool 补发产生的重复必须被指纹去重）", len(recs))
	}
	if recs[0].EventID != "fp-a" || recs[1].EventID != "fp-b" {
		t.Fatalf("顺序错误: %s, %s", recs[0].EventID, recs[1].EventID)
	}
	if recs[0].EvidenceID == recs[1].EvidenceID {
		t.Fatal("ev_### 编号必须唯一")
	}
	// 记录级去重（工具链二次防御）。
	recs2 := DedupByEventID([]*Record{
		{EventID: "x", Kind: "memory.oom"}, {EventID: "x", Kind: "memory.oom"}, {Kind: "memory.oom"},
	})
	if len(recs2) != 2 {
		t.Fatalf("len=%d want 2", len(recs2))
	}
}

// 契约校验器本身的边界。
func TestRecordValidate(t *testing.T) {
	valid := &Record{EvidenceID: "ev_001", ResourceID: "res_a", Kind: "cpu.throttling",
		ObservedAt: "2026-12-12T00:00:00Z", Quality: QualityValid, Value: 35.2}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid 记录应通过: %v", err)
	}
	if err := (&Record{EvidenceID: "ev_001", ResourceID: "res_a", Kind: "cpu.throttling",
		ObservedAt: "2026-12-12T00:00:00Z", Quality: QualityValid}).Validate(); err == nil {
		t.Fatal("quality=valid 无 value 必须拒绝（没有读数就不能声称正常）")
	}
	if err := (&Record{EvidenceID: "ev_001", ResourceID: "res_a", Kind: "cpu.throttling",
		ObservedAt: "2026-12-12T00:00:00Z", Quality: QualityUnsupported}).Validate(); err == nil {
		t.Fatal("非 valid 无 reason 必须拒绝")
	}
	if err := (&Record{EvidenceID: "ev_001", ResourceID: "", Kind: "cpu.throttling",
		ObservedAt: "2026-12-12T00:00:00Z", Quality: QualityValid, Value: 1}).Validate(); err == nil {
		t.Fatal("resource_id 缺失必须拒绝")
	}
	if err := (&Record{EvidenceID: "ev_001", ResourceID: "res_a", Kind: "cpu.throttling",
		ObservedAt: "2026-12-12 00:00:00", Quality: QualityValid, Value: 1}).Validate(); err == nil {
		t.Fatal("observed_at 非 RFC3339 必须拒绝")
	}
}

// 快照级校验（#8 生产路径入口）：违规记录逐条给出说明（带 evidence_id），
// 全合规 / 空快照返回 nil。
func TestSnapshotValidateRecords(t *testing.T) {
	good := &Record{EvidenceID: "ev_001", ResourceID: "res_a", Kind: "memory.oom",
		ObservedAt: "2026-12-13T00:00:05Z", Quality: QualityValid, Value: 2}
	bad := &Record{EvidenceID: "ev_002", ResourceID: "", Kind: "memory.oom",
		ObservedAt: "2026-12-13T00:00:05Z", Quality: QualityValid, Value: 1}
	snap := &Snapshot{Records: []*Record{good, bad}}
	viol := snap.ValidateRecords()
	if len(viol) != 1 {
		t.Fatalf("violations=%v want 1 条", viol)
	}
	if !strings.Contains(viol[0], "ev_002") || !strings.Contains(viol[0], "resource_id") {
		t.Fatalf("违规说明应带编号与原因: %q", viol[0])
	}
	ok := &Snapshot{Records: []*Record{good}}
	if got := ok.ValidateRecords(); got != nil {
		t.Fatalf("全合规应返回 nil: %v", got)
	}
	var empty *Snapshot
	if got := empty.ValidateRecords(); got != nil {
		t.Fatalf("空快照应返回 nil: %v", got)
	}
}

// 渲染：quality 全程显式；unsupported/stale 带原因出现（绝不静默丢弃）；
// 聚合视图按资源分组；分布带非 valid 样本提示。
func TestSnapshotRenderPrompt(t *testing.T) {
	recs := NormalizeEvents([]upstreamEvent{
		sampleEvent("fp-a"),
		func() upstreamEvent {
			r := sampleEvent("fp-b")
			r.Quality = QualityUnsupported
			r.Value = new(0.0)
			r.Kind = "blockio.latency"
			return r
		}(),
		func() upstreamEvent {
			r := sampleEvent("fp-c")
			r.Quality = QualityStale
			r.Reason = "采样过期"
			r.Kind = "net.tcp_retrans"
			r.ResourceID = "res_node_b"
			return r
		}(),
	}, "15m0s")
	snap := &Snapshot{
		ProjectID: 3, AgentID: 7, From: "2026-12-13T00:00:00Z", To: "2026-12-13T00:15:00Z",
		Records: recs,
		Distributions: []*Distribution{
			{Kind: "sched.runqlat", Unit: "nanoseconds", SampleCount: 3, TotalCount: 900,
				P50: 120, P95: 800, P99: 1500, QualityCounts: map[string]int{QualityStale: 1}},
		},
		Warnings: []string{"延迟分布查询失败（本路无证据）：超时"},
	}
	block := snap.RenderPrompt(0)
	for _, want := range []string{
		"硬规则", "ev_001", "ev_002", "ev_003",
		"unsupported", "stale", "上游未说明原因", "采样过期",
		"不得推断为「该项正常」",
		"P95=800",
		"非 valid 样本 1/3",
		"延迟分布查询失败",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("渲染块缺少 %q\n%s", want, block)
		}
	}

	agg := snap.AggregateByResource()
	if len(agg) != 2 {
		t.Fatalf("聚合资源数=%d want 2", len(agg))
	}
	if agg[0].ResourceID != "res_node_a" || agg[0].Total != 2 || agg[0].Valid != 1 || agg[0].Unsupported != 1 {
		t.Fatalf("res_node_a 聚合错误: %+v", agg[0])
	}
	if agg[1].ResourceID != "res_node_b" || agg[1].Stale != 1 {
		t.Fatalf("res_node_b 聚合错误: %+v", agg[1])
	}
	if len(snap.QualityCounts()) != 3 {
		t.Fatalf("quality 计数: %v", snap.QualityCounts())
	}
}

// 渲染：截断保护 + 空窗口语义（无记录 ≠ 无异常，必须写明）。
func TestSnapshotRenderPromptTruncateAndEmpty(t *testing.T) {
	empty := &Snapshot{From: "2026-12-13T00:00:00Z", To: "2026-12-13T00:15:00Z", Records: []*Record{}}
	block := empty.RenderPrompt(0)
	if !strings.Contains(block, "无记录") || !strings.Contains(block, "未观测到事件 ≠ 不存在") {
		t.Fatalf("空窗口语义缺失:\n%s", block)
	}
	var recs []*Record
	for i := 0; i < 200; i++ {
		recs = append(recs, &Record{EvidenceID: "ev_x", ResourceID: "r", Kind: "k.x",
			ObservedAt: "2026-12-13T00:00:00Z", Quality: QualityValid, Value: 1})
	}
	big := &Snapshot{From: "a", To: "b", Records: recs}
	out := big.RenderPrompt(600)
	if len(out) > 800 {
		t.Fatalf("截断失效: %d", len(out))
	}
	if !strings.Contains(out, "collect_kernel_evidence") {
		t.Fatal("截断提示应指路工具")
	}
}

// 契约 JSON 视图可被标准库往返（字段名对齐 Evidence Contract）。
func TestRecordJSONRoundtrip(t *testing.T) {
	r := &Record{EvidenceID: "ev_001", EventID: "fp-1", AgentID: 7, ResourceID: "res_a",
		Source: "system-monitor", Kind: "memory.oom", Severity: "critical",
		ObservedAt: "2026-12-13T00:00:05Z", Value: 2, Unit: "count", Window: "15m0s",
		Quality: QualityValid}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back Record
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.EvidenceID != r.EvidenceID || back.Quality != r.Quality || back.EventID != r.EventID {
		t.Fatalf("roundtrip 不一致: %+v", back)
	}
	if raw[0] != '{' {
		t.Fatal("应为 JSON 对象")
	}
}

func TestPromptCitationsRequireCompleteRows(t *testing.T) {
	records := NormalizeEvents([]upstreamEvent{sampleEvent("one"), sampleEvent("two")}, "15m")
	records[0].Labels = map[string]any{"related": "[ev_002]"}
	s := &Snapshot{Records: records}
	all, shown := s.RenderPromptWithRecords(0)
	if len(shown) != 2 || all != s.RenderPrompt(0) {
		t.Fatal("unbounded snapshot")
	}
	boundary := strings.Index(all, "- [ev_002]")
	if boundary < 1 {
		t.Fatal(all)
	}
	for _, limit := range []int{boundary, boundary + len("- [ev_002]"), len(all) - 1} {
		text, full := s.RenderPromptWithRecords(limit)
		if len(full) != 1 || full[0] != records[0] || !strings.Contains(text, "[ev_002]") || strings.Contains(text, "- [ev_002]") || !strings.Contains(text, "截断") {
			t.Fatalf("limit=%d, visible=%d, block=%s", limit, len(full), text)
		}
	}
	if _, full := s.RenderPromptWithRecords(boundary - 1); len(full) != 0 {
		t.Fatal("partial row authorized")
	}
	if _, full := s.RenderPromptWithRecords(len(all)); len(full) != 2 || len(s.Records) != 2 {
		t.Fatal("changed snapshot")
	}
}
