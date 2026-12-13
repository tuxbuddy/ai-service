package diagagent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEvidenceManage 按 manage-service 真实 handler 形态锚定的证据源：
// quick-search（IP→agent/project 桥接）+ bpf kernel-events / histograms。
func fakeEvidenceManage(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/instances/quick-search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":7,"ip":"10.0.0.7","hostname":"node-a","project_id":3}]}}`))
	})
	mux.HandleFunc("/api/v1/projects/3/bpf/kernel-events", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[` +
			`{"id":1,"event_id":"fp-oom","agent_id":7,"resource_id":"res_node_a","kind":"memory.oom",` +
			`"severity":"critical","value":2,"unit":"count","labels":"{\"comm\":\"java\"}","payload_json":"",` +
			`"quality":"valid","observed_at":"2026-12-13T00:00:05Z","ingested_at":"2026-12-13T00:00:06Z"},` +
			`{"id":2,"event_id":"fp-btf","agent_id":7,"resource_id":"","kind":"blockio.latency",` +
			`"severity":"info","value":0,"unit":"microseconds","labels":"","payload_json":"",` +
			`"quality":"unsupported","reason":"节点缺 BTF，无法观测块 IO 延迟",` +
			`"observed_at":"2026-12-13T00:00:04Z","ingested_at":"2026-12-13T00:00:06Z"}]}}`))
	})
	mux.HandleFunc("/api/v1/projects/3/bpf/histograms", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"kind":"sched.runqlat",` +
			`"unit":"nanoseconds","sample_count":2,"total_count":600,"p50":120,"p95":800,"p99":1500}]}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// scriptedLLM 记录收到的全部 messages 并按剧本逐轮回 JSON。
func scriptedLLM(t *testing.T, replies []string, seen *[][]ChatMessage) *httptest.Server {
	t.Helper()
	mu := sync.Mutex{}
	idx := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// diaglite 侧的 GET（catalog/rag 探测）不记入对话，直接回空 JSON。
		if r.Method != http.MethodPost {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var req struct {
			Messages []ChatMessage `json:"messages"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("llm 请求解析失败: %v", err)
		}
		mu.Lock()
		*seen = append(*seen, req.Messages)
		reply := replies[min(idx, len(replies)-1)]
		idx++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` +
			jsonQuote(reply) + `}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// jsonQuote JSON 字符串字面量（测试本地小工具）。
func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// diagTestRoot 组装最小可用 Root：LLM 指向剧本服务，diaglite 指向同服务
// （CatalogPresetSummary 失败会被 RunSession 容忍并降级提示）。
func diagTestRoot(llmURL string) *Root {
	cfg := &Root{}
	cfg.Listen = ""
	cfg.LLM.BaseURL = llmURL
	cfg.LLM.APIKey = "test-key"
	cfg.LLM.Model = "scripted"
	cfg.LLM.Temperature = 0.1
	cfg.LLM.MaxTokens = 64
	cfg.LLM.TimeoutSec = 10
	cfg.LLM.RetryTimes = 0
	cfg.LLM.RetryDelay = "10ms"
	cfg.Diaglite.BaseURL = llmURL
	cfg.Agent.MaxRounds = 3
	cfg.Agent.TaskPollInterval = 10 * time.Millisecond
	cfg.Agent.TaskTimeout = time.Second
	cfg.Agent.MaxOutputChars = 8000
	cfg.Server.DefaultSessionTimeout = 30 * time.Second
	return cfg
}

// ContextBlock：快照渲染 + quality 标注（unsupported 带原因、ev_### 编号）。
func TestEvidencePhaseContextBlock(t *testing.T) {
	srv := fakeEvidenceManage(t)
	phase := NewEvidencePhase(EvidenceConfig{BaseURL: srv.URL, MaxChars: 4000}, srv.Client())
	if phase == nil {
		t.Fatal("配置命中时阶段必须启用")
	}
	block := phase.ContextBlock(context.Background(), "10.0.0.7")
	for _, want := range []string{
		"内核证据", "硬规则", "ev_001", "memory.oom", "value=2",
		"unsupported", "节点缺 BTF", "不得推断为「该项正常」", "P95=800",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("注入块缺 %q:\n%s", want, block)
		}
	}
}

// ContextBlock：目标解析失败 → 「证据不可用」块（不静默消失，也不编造无异常）。
func TestEvidencePhaseContextBlockUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":403,"message":"forbidden"}`))
	}))
	t.Cleanup(srv.Close)
	phase := NewEvidencePhase(EvidenceConfig{BaseURL: srv.URL}, srv.Client())
	block := phase.ContextBlock(context.Background(), "10.0.0.7")
	if !strings.Contains(block, "证据不可用") || !strings.Contains(block, "不是「无异常」") {
		t.Fatalf("失败语义错误:\n%s", block)
	}
}

// NewEvidencePhase：base_url 空 = 阶段关闭；参数夹紧（记录上限封顶 500）。
func TestNewEvidencePhaseGating(t *testing.T) {
	if NewEvidencePhase(EvidenceConfig{}, nil) != nil {
		t.Fatal("base_url 空 = 阶段关闭")
	}
	p := NewEvidencePhase(EvidenceConfig{BaseURL: " http://x/ ", MaxRecords: 9999, MaxChars: 0, WindowMin: -3}, nil)
	if p == nil {
		t.Fatal("配置命中应启用")
	}
	if p.MaxRecords != 500 || p.MaxChars != 4000 || p.Window != 15*time.Minute {
		t.Fatalf("夹紧错误: %d/%d/%v", p.MaxRecords, p.MaxChars, p.Window)
	}
}

// 编排注入：RunSession 会话开始即拉取内核证据注入 prompt——首轮 LLM
// messages 必须包含【内核证据】块与 system 硬规则；unsupported 记录带
// 原因出现（绝不静默丢弃）。
func TestRunSessionInjectsKernelEvidence(t *testing.T) {
	evSrv := fakeEvidenceManage(t)
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"证据已足够","tool_calls":[],"final_report":"## 结论\n内核证据显示 OOM 2 次（ev_001）。"}`,
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{
		BaseURL: evSrv.URL, Token: "svc-token", MaxChars: 4000,
	}, evSrv.Client())

	report, err := RunSession(context.Background(), cfg, "10.0.0.7", "机器负载高", nil)
	if err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	if !strings.Contains(report, "ev_001") {
		t.Fatalf("报告异常: %s", report)
	}
	if len(seen) == 0 {
		t.Fatal("LLM 未被调用")
	}
	first := seen[0]
	if len(first) < 3 {
		t.Fatalf("首轮消息数=%d，证据消息未注入: %d", len(first), len(first))
	}
	if first[0].Role != "system" {
		t.Fatalf("首消息角色=%q", first[0].Role)
	}
	joined := ""
	for _, m := range first {
		joined += m.Role + "\n" + m.Content + "\n"
	}
	for _, want := range []string{
		"【内核证据（manage-service bpf 遥测", "硬规则", "unsupported",
		"节点缺 BTF", "不得推断为「该项正常」",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("首轮上下文缺 %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(first[0].Content, "内核证据硬规则") {
		t.Fatal("system prompt 缺防误判硬规则")
	}
}

// 证据源整体不可用：会话不失败，上下文出现「证据不可用」说明（不静默）。
func TestRunSessionEvidenceUnavailableStillSucceeds(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(dead.Close)

	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"内核证据暂不可得，仅基于主机侧检查。"}`,
	}, &seen)

	cfg := diagTestRoot(llm.URL)
	cfg.EvidencePhase = NewEvidencePhase(EvidenceConfig{BaseURL: dead.URL}, dead.Client())

	report, err := RunSessionWithTimeout(cfg, "10.0.0.7", "延迟高", 10*time.Second, nil)
	if err != nil {
		t.Fatalf("证据不可用不应拖垮会话: %v", err)
	}
	if !strings.Contains(report, "暂不可得") {
		t.Fatalf("报告异常: %s", report)
	}
	joined := ""
	for _, m := range seen[0] {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "证据不可用") {
		t.Fatalf("上下文缺「证据不可用」说明:\n%s", joined)
	}
}

// 证据阶段关闭（EvidencePhase=nil）：行为与既有链路完全一致（无证据消息）。
func TestRunSessionWithoutEvidencePhase(t *testing.T) {
	var seen [][]ChatMessage
	llm := scriptedLLM(t, []string{
		`{"reasoning":"","tool_calls":[],"final_report":"ok"}`,
	}, &seen)
	cfg := diagTestRoot(llm.URL)
	if _, err := RunSession(context.Background(), cfg, "10.0.0.7", "q", nil); err != nil {
		t.Fatalf("RunSession: %v", err)
	}
	for _, m := range seen[0] {
		if strings.Contains(m.Content, "内核证据（manage-service") {
			t.Fatal("阶段关闭时不应注入证据消息")
		}
	}
}
