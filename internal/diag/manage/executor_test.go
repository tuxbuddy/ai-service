package manage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

const testToken = "tok-test"

// fakeManage 是 manage-service 桩：记录上传/创建/轮询行为，按脚本推进任务状态。
type fakeManage struct {
	mu sync.Mutex

	uploads        int    // POST /api/v1/artifacts 次数
	uploadBody     []byte // 最近一次上传的原始请求体（multipart）
	artifactHits   int    // GET /api/v1/artifacts/:id 次数
	creates        []map[string]any
	createProjects []uint64
	polls          int

	// taskStatuses 按轮询次数返回状态；超出后取最后一个。
	taskStatuses []string
	// targets 返回的逐机目标（终态轮询时使用）。
	targets []TargetView

	authOK bool // 最近一次请求是否携带正确 Bearer
}

func (f *fakeManage) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.authOK = r.Header.Get("Authorization") == "Bearer "+testToken
		f.mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/artifacts":
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.uploads++
			f.uploadBody = body
			f.mu.Unlock()
			_, _ = w.Write(okEnvelope(map[string]any{
				"artifact": map[string]any{"id": 42, "md5": "abc123", "sha256": "cafebabe", "size": len(body)},
			}))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/artifacts/42":
			f.mu.Lock()
			f.artifactHits++
			f.mu.Unlock()
			_, _ = w.Write(okEnvelope(map[string]any{
				"artifact": map[string]any{"id": 42, "md5": "abc123", "sha256": "cafebabe", "size": 111},
			}))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/instances/quick-search":
			keyword := r.URL.Query().Get("keyword")
			if keyword == "" {
				t.Errorf("quick-search 缺少 keyword 参数: %s", r.URL.RawQuery)
			}
			if keyword == "10.0.0.99" {
				_, _ = w.Write(okEnvelope(map[string]any{"list": []any{}}))
				return
			}
			_, _ = w.Write(okEnvelope(map[string]any{"list": []any{
				map[string]any{"id": 7, "ip": keyword, "hostname": "node-a", "project_id": 3},
				map[string]any{"id": 8, "ip": "10.9.9.9", "hostname": "node-b", "project_id": 3},
			}}))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/projects/") &&
			strings.HasSuffix(r.URL.Path, "/ops-tasks"):
			seg := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/projects/"), "/ops-tasks")
			pid, perr := strconv.ParseUint(seg, 10, 64)
			if perr != nil {
				t.Fatalf("解析 project 路径失败: %v", perr)
			}
			var body struct {
				Action   string          `json:"action"`
				AgentIDs []uint64        `json:"agent_ids"`
				Payload  json.RawMessage `json:"payload"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.creates = append(f.creates, map[string]any{
				"action": body.Action, "agent_ids": body.AgentIDs, "payload": body.Payload,
			})
			f.createProjects = append(f.createProjects, pid)
			f.mu.Unlock()
			_, _ = w.Write(okEnvelope(map[string]any{
				"task": map[string]any{"id": 100, "project_id": pid, "action": "run_artifact", "attempt_id": 1, "status": "pending",
					"targets": []map[string]any{}},
			}))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ops-tasks/100":
			f.mu.Lock()
			f.polls++
			idx := f.polls - 1
			if idx >= len(f.taskStatuses) {
				idx = len(f.taskStatuses) - 1
			}
			status := f.taskStatuses[idx]
			targets := append([]TargetView(nil), f.targets...)
			for i := range targets {
				targets[i].TaskID = 100
			}
			f.mu.Unlock()
			_, _ = w.Write(okEnvelope(map[string]any{
				"task": map[string]any{"id": 100, "project_id": 3, "action": "run_artifact", "attempt_id": 1, "status": status, "targets": targets},
			}))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func okEnvelope(data map[string]any) []byte {
	raw, _ := json.Marshal(data)
	out, _ := json.Marshal(map[string]any{"code": 0, "message": "", "data": json.RawMessage(raw)})
	return out
}

func newTestExecutor(t *testing.T, srvURL string, mutate func(*Config)) *Executor {
	t.Helper()
	cfg := Config{
		BaseURL:        srvURL,
		Token:          testToken,
		TimeoutSeconds: 300,
		WrapperFormat:  WrapperFormatTarGz,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	e, err := NewExecutor(cfg, 0)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	e.pollInterval = 5 * time.Millisecond
	return e
}

// 验证 tar_gz 默认形态的完整流程：上传 tar.gz(run.sh) → quick-search 解析 →
// 创建 run_artifact 任务（args=base64(script)）→ 轮询终态 → 聚合逐机结果。
func TestExecutor_HappyPathTarGz(t *testing.T) {
	f := &fakeManage{
		taskStatuses: []string{"running", "success"},
		targets: []TargetView{
			{AgentID: 7, IP: "10.0.0.10", Status: "success",
				Result: json.RawMessage(`{"exit_code":0,"stdout":"ok\n"}`)},
		},
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL, nil)
	res, err := e.Execute(context.Background(), []string{"10.0.0.10"}, "echo hi")
	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusSuccess {
		t.Fatalf("status=%s want success, msg=%q", res.Status, res.Msg)
	}
	if res.ExitCode != 0 || len(res.Results) != 1 || res.Results[0].IP != "10.0.0.10" {
		t.Fatalf("exit=%d results=%+v", res.ExitCode, res.Results)
	}
	if !strings.Contains(res.Output, "=== 10.0.0.10 (exit=0, status=success) ===") ||
		!strings.Contains(res.Output, "ok") {
		t.Fatalf("output=%q", res.Output)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.authOK {
		t.Error("请求未携带正确的 Bearer token")
	}
	if f.uploads != 1 {
		t.Fatalf("上传次数=%d want 1", f.uploads)
	}
	if len(f.creates) != 1 {
		t.Fatalf("创建任务次数=%d want 1", len(f.creates))
	}
	if got := f.createProjects[0]; got != 3 {
		t.Fatalf("project=%d want 3（从目标 agent 解析）", got)
	}
	if f.creates[0]["action"] != "run_artifact" {
		t.Fatalf("action=%v", f.creates[0]["action"])
	}
	ids, _ := f.creates[0]["agent_ids"].([]uint64)
	if len(ids) != 1 || ids[0] != 7 {
		t.Fatalf("agent_ids=%v want [7]", f.creates[0]["agent_ids"])
	}

	var payload RunArtifactPayload
	raw, _ := json.Marshal(f.creates[0]["payload"])
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析 payload: %v", err)
	}
	if payload.ArtifactID != 42 || payload.TimeoutSec != 300 {
		t.Fatalf("payload=%+v", payload)
	}
	if payload.Interpreter != "" {
		t.Fatalf("tar_gz 形态 interpreter=%q want 空（legacy agent 固定 sh run.sh $1）", payload.Interpreter)
	}
	if payload.Filename != tarGzRunnerArtifactName {
		t.Fatalf("filename=%q", payload.Filename)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload.Args[0])
	if err != nil || string(decoded) != "echo hi" {
		t.Fatalf("args[0] 解码=%q err=%v", decoded, err)
	}

	// 上传的制品应为 tar.gz 且归档内含 run.sh。
	gz, err := gzip.NewReader(bytes.NewReader(f.uploadBody[bytes.Index(f.uploadBody, []byte("\r\n\r\n"))+4:]))
	if err != nil {
		t.Fatalf("上传体不是 gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "run.sh" {
		t.Fatalf("归档内文件=%s err=%v want run.sh", hdrName(hdr), err)
	}
}

func hdrName(h *tar.Header) string {
	if h == nil {
		return "<nil>"
	}
	return h.Name
}

// raw 形态：上传单文件脚本，payload 携带 interpreter=bash 与落盘文件名。
func TestExecutor_RawFormat(t *testing.T) {
	f := &fakeManage{
		taskStatuses: []string{"success"},
		targets: []TargetView{
			{AgentID: 7, IP: "10.0.0.10", Status: "success",
				Result: json.RawMessage(`{"exit_code":0,"stdout":"hi\n"}`)},
		},
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL, func(c *Config) { c.WrapperFormat = WrapperFormatRaw })
	res, err := e.Execute(context.Background(), []string{"10.0.0.10"}, "echo hi")
	if err != nil || res.Status != model.StatusSuccess {
		t.Fatalf("status=%s err=%v msg=%q", res.Status, err, res.Msg)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	body := f.uploadBody[bytes.Index(f.uploadBody, []byte("\r\n\r\n"))+4:]
	if !bytes.HasPrefix(body, []byte("#!/bin/sh")) {
		t.Fatalf("raw 制品应以 shebang 开头, got %q", body[:16])
	}
	var payload RunArtifactPayload
	raw, _ := json.Marshal(f.creates[0]["payload"])
	_ = json.Unmarshal(raw, &payload)
	if payload.Interpreter != "bash" || payload.Filename != rawRunnerFilename {
		t.Fatalf("interpreter=%q filename=%q", payload.Interpreter, payload.Filename)
	}
}

// 部分 IP 无法解析 + 任务 partial_success：整体 failed，未解析 IP 逐机补录失败。
func TestExecutor_PartialAndUnresolved(t *testing.T) {
	f := &fakeManage{
		taskStatuses: []string{"partial_success"},
		targets: []TargetView{
			{AgentID: 7, IP: "10.0.0.10", Status: "failed", Message: "artifact exited with code 2",
				Result: json.RawMessage(`{"exit_code":2,"stdout":"out\n","stderr":"boom\n"}`)},
		},
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL, nil)
	res, err := e.Execute(context.Background(), []string{"10.0.0.10", "10.0.0.99"}, "echo hi")
	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusFailed {
		t.Fatalf("status=%s want failed", res.Status)
	}
	if res.ExitCode != 2 {
		t.Fatalf("exit=%d want 2", res.ExitCode)
	}
	if len(res.Results) != 2 {
		t.Fatalf("results=%d want 2", len(res.Results))
	}
	un := res.Results[1]
	if un.IP != "10.0.0.99" || un.ExitCode != 1 || !strings.Contains(un.Error, "10.0.0.99") {
		t.Fatalf("未解析目标结果=%+v", un)
	}
	if !strings.Contains(res.Output, "boom") || !strings.Contains(res.Output, "status=unresolved") {
		t.Fatalf("output=%q", res.Output)
	}
}

// 任务一直 running：ctx 超时后整体置 timeout 并尽力带上 partial 逐机结果。
func TestExecutor_TimeoutPartial(t *testing.T) {
	f := &fakeManage{
		taskStatuses: []string{"running"}, // 永不终态
		targets: []TargetView{
			{AgentID: 7, IP: "10.0.0.10", Status: "running"},
		},
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL, Token: testToken, TimeoutSeconds: 300}
	e, err := NewExecutor(cfg, 80*time.Millisecond)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	e.pollInterval = 10 * time.Millisecond

	res, err := e.Execute(context.Background(), []string{"10.0.0.10"}, "echo hi")
	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusTimeout {
		t.Fatalf("status=%s want timeout, msg=%q", res.Status, res.Msg)
	}
	if !strings.Contains(res.Msg, "task_id=100") {
		t.Fatalf("msg=%q", res.Msg)
	}
	if len(res.Results) != 1 || res.Results[0].IP != "10.0.0.10" {
		t.Fatalf("partial results=%+v", res.Results)
	}
}

// 预配置 artifact_id：跳过上传，仅查询补齐 md5/sha256。
func TestExecutor_PreconfiguredArtifact(t *testing.T) {
	f := &fakeManage{
		taskStatuses: []string{"success"},
		targets: []TargetView{
			{AgentID: 7, IP: "10.0.0.10", Status: "success",
				Result: json.RawMessage(`{"exit_code":0,"stdout":"ok"}`)},
		},
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL, func(c *Config) { c.ArtifactID = 42 })
	for i := 0; i < 2; i++ {
		if _, err := e.Execute(context.Background(), []string{"10.0.0.10"}, "echo hi"); err != nil {
			t.Fatalf("Execute #%d err: %v", i, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads != 0 {
		t.Fatalf("上传次数=%d want 0（应使用预配置制品）", f.uploads)
	}
	if f.artifactHits != 1 {
		t.Fatalf("制品查询次数=%d want 1（结果应缓存）", f.artifactHits)
	}
	var payload RunArtifactPayload
	raw, _ := json.Marshal(f.creates[0]["payload"])
	_ = json.Unmarshal(raw, &payload)
	if payload.ArtifactID != 42 || payload.MD5 != "abc123" || payload.SHA256 != "cafebabe" {
		t.Fatalf("payload=%+v", payload)
	}
}

// 上传成功后缓存制品引用，后续任务不再重复上传。
func TestExecutor_ArtifactCachedAcrossRuns(t *testing.T) {
	f := &fakeManage{
		taskStatuses: []string{"success"},
		targets: []TargetView{
			{AgentID: 7, IP: "10.0.0.10", Status: "success",
				Result: json.RawMessage(`{"exit_code":0,"stdout":"ok"}`)},
		},
	}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL, nil)
	for i := 0; i < 3; i++ {
		if _, err := e.Execute(context.Background(), []string{"10.0.0.10"}, "echo hi"); err != nil {
			t.Fatalf("Execute #%d err: %v", i, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uploads != 1 {
		t.Fatalf("上传次数=%d want 1", f.uploads)
	}
}

// NewExecutor 配置校验。
func TestNewExecutor_Validation(t *testing.T) {
	if _, err := NewExecutor(Config{Token: "t"}, 0); err == nil || !strings.Contains(err.Error(), "base_url") {
		t.Fatalf("err=%v", err)
	}
	if _, err := NewExecutor(Config{BaseURL: "http://x"}, 0); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("err=%v", err)
	}
	if _, err := NewExecutor(Config{BaseURL: "http://x", Token: "t", WrapperFormat: "zip"}, 0); err == nil ||
		!strings.Contains(err.Error(), "wrapper_format") {
		t.Fatalf("err=%v", err)
	}
	if _, err := NewExecutor(Config{BaseURL: "http://x", Token: "t"}, 0); err != nil {
		t.Fatalf("默认 tar_gz 应可用: %v", err)
	}
}

// parseTargetResult 兼容两类 agent 的 result 形状。
func TestParseTargetResult(t *testing.T) {
	code, out := parseTargetResult(json.RawMessage(`{"exit_code":3,"stdout":"o\n","stderr":"e\n"}`))
	if code != 3 || out != "o\ne\n" {
		t.Fatalf("httpreport 形状: code=%d out=%q", code, out)
	}
	code, out = parseTargetResult(json.RawMessage(`{"exit_code":9,"output_preview":"prev"}`))
	if code != 9 || out != "prev" {
		t.Fatalf("tcp 形状: code=%d out=%q", code, out)
	}
	code, out = parseTargetResult(json.RawMessage(`{"content":"raw ack"}`))
	if code != 0 || out != "raw ack" {
		t.Fatalf("bridge 兜底形状: code=%d out=%q", code, out)
	}
	if code, out := parseTargetResult(nil); code != 0 || out != "" {
		t.Fatalf("空 result: code=%d out=%q", code, out)
	}
}
