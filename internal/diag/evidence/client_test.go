package evidence

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeManage 按真实 handler 形态（resp 信封 {code,message,data} + data.list）
// 锚定的假 manage-service：quick-search / kernel-events / histograms / kinds。
// 各路由处理函数可被单个测试覆盖（降级/错误注入），缺省形态见 newFakeManage。
type fakeManage struct {
	srv *httptest.Server

	// 观测点（handler 内写入，Execute 返回后读取——与仓内现有测试同约定）。
	eventsQuery string
	histQuery   string
	auth        string

	quick  http.HandlerFunc
	events http.HandlerFunc
	hist   http.HandlerFunc
	kinds  http.HandlerFunc

	quickResp  string
	eventsResp string
	histResp   string
	kindsResp  string
}

func newFakeManage(t *testing.T) *fakeManage {
	t.Helper()
	f := &fakeManage{
		// 真实形态：BPFKernelEvent JSON（labels/payload_json 是 JSON 字符串字段，
		// observed_at 为 RFC3339 时间）。含 spool 补发产生的同指纹重放行。
		eventsResp: `{"list":[` +
			`{"id":1,"event_id":"fp-oom","agent_id":7,"resource_id":"res_node_a","kind":"memory.oom",` +
			`"severity":"critical","value":2,"unit":"count","labels":"{\"pid\":1234,\"comm\":\"java\"}",` +
			`"payload_json":"{\"note\":\"oom kill\"}","artifact_ref":"","source":"system-monitor",` +
			`"quality":"valid","reason":"","observed_at":"2026-12-13T08:00:05.5+08:00","ingested_at":"2026-12-13T00:00:06Z"},` +
			`{"id":2,"event_id":"fp-stale","agent_id":7,"resource_id":"res_node_a","kind":"sched.runqlat",` +
			`"severity":"warning","value":9,"unit":"nanoseconds","labels":"","payload_json":"",` +
			`"quality":"stale","reason":"spool 补发的旧批次","observed_at":"2026-12-13T00:00:03Z","ingested_at":"2026-12-13T00:00:30Z"},` +
			`{"id":3,"event_id":"fp-btf","agent_id":7,"resource_id":"","kind":"blockio.latency",` +
			`"severity":"info","value":0,"unit":"microseconds","labels":"","payload_json":"",` +
			`"quality":"unsupported","reason":"节点缺 BTF，无法挂载 blockio 探针","observed_at":"2026-12-13T00:00:04Z","ingested_at":"2026-12-13T00:00:30Z"},` +
			`{"id":4,"event_id":"fp-oom","agent_id":7,"resource_id":"res_node_a","kind":"memory.oom",` +
			`"severity":"critical","value":2,"unit":"count","labels":"","payload_json":"",` +
			`"quality":"valid","observed_at":"2026-12-13T08:00:05.5+08:00","ingested_at":"2026-12-13T00:00:31Z"}` +
			`]}`,
		// 真实形态：HistogramDistribution JSON（P50/P95/P99 由服务端桶归并计算）。
		histResp: `{"list":[{"kind":"sched.runqlat","unit":"nanoseconds","sample_count":4,"total_count":600,` +
			`"sum":123456,"min":10,"max":90000,"p50":120,"p95":800,"p99":1500,` +
			`"buckets":[{"le":100,"count":300},{"le":1000,"count":550},{"le":100000,"count":600}],` +
			`"quality_counts":{"valid":3,"stale":1}}]}`,
		kindsResp: `{"list":[{"kind":"sched.runqlat","unit":"nanoseconds","agent_id":7,` +
			`"sample_count":4,"first_seen":"2026-12-13T00:00:00Z","last_seen":"2026-12-13T00:10:00Z"}]}`,
		quickResp: `{"list":[{"id":7,"ip":"10.0.0.7","hostname":"node-a","project_id":3}]}`,
	}
	f.quick = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.quickResp + `}`))
	}
	f.events = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		f.eventsQuery = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.eventsResp + `}`))
	}
	f.hist = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		f.histQuery = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.histResp + `}`))
	}
	f.kinds = func(w http.ResponseWriter, r *http.Request) {
		f.auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":` + f.kindsResp + `}`))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/instances/quick-search", func(w http.ResponseWriter, r *http.Request) { f.quick(w, r) })
	mux.HandleFunc("/api/v1/projects/3/bpf/kernel-events", func(w http.ResponseWriter, r *http.Request) { f.events(w, r) })
	mux.HandleFunc("/api/v1/projects/3/bpf/histograms", func(w http.ResponseWriter, r *http.Request) { f.hist(w, r) })
	mux.HandleFunc("/api/v1/projects/3/bpf/kinds", func(w http.ResponseWriter, r *http.Request) { f.kinds(w, r) })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

var testFrom = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

// FetchKernelEvents：信封解包 + 归一化 + 指纹去重 + quality 处理，
// 查询参数按真实 handler 的解析约定（unix 秒 from/to、limit、可选过滤）。
func TestFetchKernelEventsNormalizeAndDedup(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "svc-token", f.srv.Client())

	recs, err := c.FetchKernelEvents(context.Background(), Scope{
		ProjectID: 3, AgentID: 7, Kind: "memory.oom", Limit: 50,
	}, testFrom, testFrom.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("FetchKernelEvents: %v", err)
	}
	// fp-oom 重放被去重：4 行 → 3 条。
	if len(recs) != 3 {
		t.Fatalf("去重后 len=%d want 3", len(recs))
	}
	if recs[0].EventID != "fp-oom" || recs[0].EvidenceID != "ev_001" {
		t.Fatalf("rec[0]=%s/%s", recs[0].EventID, recs[0].EvidenceID)
	}
	if recs[0].Value == nil || recs[0].Labels["comm"] != "java" {
		t.Fatalf("valid 事件 value/labels 错误: %+v", recs[0])
	}
	if recs[0].ObservedAt != "2026-12-13T00:00:05Z" {
		t.Fatalf("observed_at=%q want RFC3339 UTC 秒精度", recs[0].ObservedAt)
	}
	if recs[1].Quality != QualityStale || recs[1].Value != nil || recs[1].Reason != "spool 补发的旧批次" {
		t.Fatalf("stale 事件必须丢 value 留 reason: %+v", recs[1])
	}
	// unsupported + 空 resource_id：回退 agent:<id>，reason 保留。
	if recs[2].Quality != QualityUnsupported || recs[2].ResourceID != "agent:7" {
		t.Fatalf("unsupported 归一化错误: %+v", recs[2])
	}
	if !strings.Contains(recs[2].Reason, "BTF") {
		t.Fatalf("unsupported reason 应保留上游说明: %q", recs[2].Reason)
	}

	// 查询串契约锚定：from/to 为 unix 秒，过滤参数透传。
	for _, want := range []string{"from=1797120000", "to=1797120900", "agent_id=7", "kind=memory.oom", "limit=50"} {
		if !strings.Contains(f.eventsQuery, want) {
			t.Fatalf("查询串缺 %q: %s", want, f.eventsQuery)
		}
	}
	if f.auth != "Bearer svc-token" {
		t.Fatalf("服务令牌未携带: %q", f.auth)
	}
}

// 服务令牌为空时转发用户 JWT（WithToken）。
func TestClientWithTokenForwardsUserJWT(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "", f.srv.Client())
	_, err := c.WithToken("user-jwt").ResolveAgent(context.Background(), "10.0.0.7")
	if err != nil {
		t.Fatalf("ResolveAgent: %v", err)
	}
	if f.auth != "Bearer user-jwt" {
		t.Fatalf("用户 JWT 未转发: %q", f.auth)
	}
}

// SnapshotForIP：quick-search 桥接（ip→agent/project）+ 双路合并 + 部分降级
// 进 Warnings（绝不静默丢数据）。
func TestSnapshotForIPMergesAndWarns(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "svc-token", f.srv.Client())

	snap, err := c.SnapshotForIP(context.Background(), "10.0.0.7", Scope{Window: 15 * time.Minute})
	if err != nil {
		t.Fatalf("SnapshotForIP: %v", err)
	}
	if snap.ProjectID != 3 || snap.AgentID != 7 {
		t.Fatalf("作用域未桥接: project=%d agent=%d", snap.ProjectID, snap.AgentID)
	}
	if len(snap.Records) != 3 || len(snap.Distributions) != 1 {
		t.Fatalf("快照合并错误: events=%d dists=%d", len(snap.Records), len(snap.Distributions))
	}
	if snap.Distributions[0].P95 != 800 {
		t.Fatalf("P95=%v want 800", snap.Distributions[0].P95)
	}
	if len(snap.Warnings) != 0 {
		t.Fatalf("不应有警告: %v", snap.Warnings)
	}
	// 查询断言走参数解析，不写死日期前缀：from/to 是秒级时间戳，硬编码
	// 前缀跨天/跨年即碎（原断言 from=17971 在 17972 起失效）。
	u, perr := url.ParseRequestURI(f.histQuery)
	if perr != nil {
		t.Fatalf("直方图查询串解析失败: %s", f.histQuery)
	}
	pq := u.Query()
	if pq.Get("agent_id") != "7" {
		t.Fatalf("直方图查询串缺 agent_id=7: %s", f.histQuery)
	}
	from, ferr := strconv.ParseInt(pq.Get("from"), 10, 64)
	to, terr := strconv.ParseInt(pq.Get("to"), 10, 64)
	if ferr != nil || terr != nil {
		t.Fatalf("from/to 需为秒级时间戳: %s", f.histQuery)
	}
	if span := to - from; span != int64((15 * time.Minute).Seconds()) {
		t.Fatalf("窗口跨度=%ds want 900: %s", span, f.histQuery)
	}
	if age := time.Now().Unix() - from; age < 0 || age > 20*60 {
		t.Fatalf("from=%d 距现在 %ds，不在 15m 回看窗口附近: %s", from, age, f.histQuery)
	}

	// 部分降级：事件路 500 → Warnings 说明，分布照常返回。
	f.events = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":500,"message":"clickhouse down"}`))
	}
	snap2, err := c.SnapshotForIP(context.Background(), "10.0.0.7", Scope{Window: 15 * time.Minute})
	if err != nil {
		t.Fatalf("部分降级不应整体失败: %v", err)
	}
	if len(snap2.Records) != 0 || len(snap2.Distributions) != 1 {
		t.Fatalf("降级快照错误: %+v", snap2)
	}
	if len(snap2.Warnings) != 1 || !strings.Contains(snap2.Warnings[0], "内核事件查询失败") {
		t.Fatalf("降级必须进 Warnings: %v", snap2.Warnings)
	}
}

// 两路全挂：返回错误，快照仍带 Warnings（不静默）。
func TestSnapshotBothPathsFail(t *testing.T) {
	f := newFakeManage(t)
	f.events = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":500,"message":"down"}`))
	}
	f.hist = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":403,"message":"forbidden"}`))
	}
	c := NewClient(f.srv.URL, "svc-token", f.srv.Client())
	snap, err := c.Snapshot(context.Background(), Scope{ProjectID: 3, AgentID: 7, Window: 15 * time.Minute})
	if err == nil {
		t.Fatal("两路全挂必须返回错误")
	}
	if snap == nil || len(snap.Warnings) != 2 {
		t.Fatalf("快照与警告必须同时返回: snap=%v warnings=%v", snap, snap == nil)
	}
}

// FetchKinds 解包与时间归一化；project_id 缺失 fail-fast。
func TestFetchKinds(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "", f.srv.Client())
	kinds, err := c.FetchKinds(context.Background(), 3, testFrom, testFrom.Add(time.Hour))
	if err != nil {
		t.Fatalf("FetchKinds: %v", err)
	}
	if len(kinds) != 1 || kinds[0].Kind != "sched.runqlat" || kinds[0].SampleN != 4 {
		t.Fatalf("kinds 解析错误: %+v", kinds)
	}
	if kinds[0].FirstSeen != "2026-12-13T00:00:00Z" {
		t.Fatalf("first_seen=%q", kinds[0].FirstSeen)
	}
	if _, err := c.FetchKinds(context.Background(), 0, testFrom, testFrom); err == nil {
		t.Fatal("project_id 为空必须报错")
	}
}

// 业务错误信封（code!=0）→ EnvelopeError。
func TestEnvelopeError(t *testing.T) {
	f := newFakeManage(t)
	f.quick = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":40301,"message":"login required","data":null}`))
	}
	c := NewClient(f.srv.URL, "", f.srv.Client())
	_, err := c.ResolveAgent(context.Background(), "10.0.0.7")
	envErr, ok := err.(*EnvelopeError)
	if !ok {
		t.Fatalf("want EnvelopeError, got %T: %v", err, err)
	}
	if envErr.Code != 40301 {
		t.Fatalf("code=%d", envErr.Code)
	}
}

// quick-search 精确 IP 命中优先；无实例时报错（不编造目标）。
func TestResolveAgentExactMatch(t *testing.T) {
	f := newFakeManage(t)
	f.quickResp = `{"list":[{"id":8,"ip":"10.0.0.70","hostname":"near","project_id":3},` +
		`{"id":7,"ip":"10.0.0.7","hostname":"node-a","project_id":3}]}`
	c := NewClient(f.srv.URL, "", f.srv.Client())
	ref, err := c.ResolveAgent(context.Background(), "10.0.0.7")
	if err != nil {
		t.Fatalf("ResolveAgent: %v", err)
	}
	if ref.ID != 7 {
		t.Fatalf("精确匹配未优先: id=%d", ref.ID)
	}
	f.quickResp = `{"list":[]}`
	if _, err := c.ResolveAgent(context.Background(), "10.0.0.9"); err == nil {
		t.Fatal("无实例必须报错")
	}
}

// 快照 JSON 视图（工具回包形态）：契约字段键齐全。
func TestSnapshotJSONShape(t *testing.T) {
	f := newFakeManage(t)
	c := NewClient(f.srv.URL, "", f.srv.Client())
	snap, err := c.Snapshot(context.Background(), Scope{ProjectID: 3, AgentID: 7, Window: 15 * time.Minute})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// 注入一条降级说明，验证 warnings 键随快照序列化。
	snap.Warnings = append(snap.Warnings, "内核事件查询失败（本路无证据）：超时")
	raw, merr := json.Marshal(snap)
	if merr != nil {
		t.Fatalf("marshal: %v", merr)
	}
	var view map[string]any
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"project_id", "from", "to", "records", "warnings"} {
		if _, ok := view[key]; !ok {
			t.Fatalf("快照 JSON 缺 %q 键", key)
		}
	}
	records := view["records"].([]any)
	if len(records) != 3 {
		t.Fatalf("records=%d want 3", len(records))
	}
	first := records[0].(map[string]any)
	if first["evidence_id"] != "ev_001" || first["quality"] != "valid" {
		t.Fatalf("契约字段缺失: %v", first)
	}
}
