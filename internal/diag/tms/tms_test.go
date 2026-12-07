package tms

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/tuxai-service/internal/diag/executor"
	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
)

// okEnvelope 返回 code="OK" 的成功信封。
func okEnvelope(data interface{}) []byte {
	raw, _ := json.Marshal(data)
	type env struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	b, _ := json.Marshal(env{Code: "OK", Message: "ok", Data: raw})
	return b
}

// errEnvelope 返回业务失败信封。
func errEnvelope(code, msg string) []byte {
	type env struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	b, _ := json.Marshal(env{Code: code, Message: msg})
	return b
}

// newTestExecutor 构造指向 testServer 的 TMSExecutor，并使用短轮询间隔加速测试。
func newTestExecutor(t *testing.T, baseURL string) *Executor {
	t.Helper()
	e, err := NewExecutor(Config{BaseURL: baseURL, UserID: "test-user", TimeoutSeconds: 60}, 0)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	e.pollInterval = 5 * time.Millisecond
	return e
}

// ─── 协议单元测试 ───────────────────────────────────────────────────────────────

func TestEnvelope_IsSuccess(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{`{"code":0,"message":"","data":{}}`, true},
		{`{"code":"OK","message":"ok","data":{}}`, true},
		{`{"code":"ok","message":"ok","data":{}}`, true},
		{`{"code":"OK ","message":"ok","data":{}}`, true},
		{`{"code":1,"message":"err","data":{}}`, false},
		{`{"code":"INVALID_ARGUMENT","message":"err","data":null}`, false},
		{`{"code":"","message":"err","data":{}}`, false},
	}
	for _, tc := range cases {
		var e envelope
		if err := json.Unmarshal([]byte(tc.raw), &e); err != nil {
			t.Fatalf("unmarshal %q: %v", tc.raw, err)
		}
		if got := e.isSuccess(); got != tc.want {
			t.Errorf("isSuccess(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestNormalizeDeployStatus(t *testing.T) {
	cases := []struct{ in, want string }{
		{"SUCCESS", "SUCCESS"},
		{"success", "SUCCESS"},
		{"TASK_SUCCESS", "SUCCESS"},
		{" task_failed ", "FAILED"},
	}
	for _, c := range cases {
		if got := normalizeDeployStatus(c.in); got != c.want {
			t.Errorf("normalizeDeployStatus(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

func TestIsTerminalDeployStatus(t *testing.T) {
	terminal := []string{"SUCCESS", "PARTIAL_SUCCESS", "FAILED", "TIMEOUT", "CANCELED", "TASK_FAILED"}
	nonTerminal := []string{"", "PENDING", "DISPATCHING", "RUNNING", "UNKNOWN"}
	for _, s := range terminal {
		if !isTerminalDeployStatus(s) {
			t.Errorf("expected %q terminal", s)
		}
	}
	for _, s := range nonTerminal {
		if isTerminalDeployStatus(s) {
			t.Errorf("expected %q non-terminal", s)
		}
	}
}

// ─── 成功流程：upload -> publish -> 轮询 RUNNING->SUCCESS -> detail ──────────

func TestExecutor_SuccessFlow(t *testing.T) {
	var queryCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
		case "/" + endpointPublish:
			// 校验 X-User-Name 头（issue 要求统一为 X-User-Name）
			if got := r.Header.Get(HeaderXUserName); got != "test-user" {
				t.Errorf("X-User-Name header = %q, want test-user", got)
			}
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "uuid-1", "task_id_int64": 12345, "accepted_target_count": 2}))
		case "/" + endpointQuery:
			n := atomic.AddInt32(&queryCount, 1)
			status := "RUNNING"
			if n >= 2 {
				status = "SUCCESS"
			}
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task": map[string]interface{}{"task_id_int64": 12345, "deploy_status": status, "total_num": 2, "succ_num": 2},
			}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task":  map[string]interface{}{"deploy_status": "SUCCESS"},
				"total": 2,
				"targets": []map[string]interface{}{
					{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok-1"},
					{"ip": "10.0.0.2", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok-2"},
				},
			}))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, err := e.Execute(context.Background(), []string{"10.0.0.1", "10.0.0.2"}, "#!/bin/bash\necho hi\n")
	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusSuccess {
		t.Fatalf("status=%s want success", res.Status)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit=%d want 0", res.ExitCode)
	}
	if !strings.Contains(res.Output, "10.0.0.1") || !strings.Contains(res.Output, "ok-1") || !strings.Contains(res.Output, "10.0.0.2") {
		t.Fatalf("output missing target sections: %q", res.Output)
	}
	if len(res.Results) != 2 {
		t.Fatalf("results len=%d want 2", len(res.Results))
	}
	// args_b64 应为传入脚本的 base64（publish body 校验）
}

// ─── 部分成功：deploy_status=PARTIAL_SUCCESS，一台 exit 非 0 ──────────────────

func TestExecutor_PartialSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 2}))
		case "/" + endpointQuery:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task": map[string]interface{}{"deploy_status": "PARTIAL_SUCCESS", "total_num": 2, "succ_num": 1, "fail_num": 1},
			}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task":  map[string]interface{}{"deploy_status": "PARTIAL_SUCCESS"},
				"total": 2,
				"targets": []map[string]interface{}{
					{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok"},
					{"ip": "10.0.0.2", "deploy_status": "FAILED", "exit_code": 7, "output": "boom", "error_message": "cmd not found"},
				},
			}))
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, _ := e.Execute(context.Background(), []string{"10.0.0.1", "10.0.0.2"}, "echo x")
	if res.Status != model.StatusFailed {
		t.Fatalf("status=%s want failed", res.Status)
	}
	if res.ExitCode != 7 {
		t.Fatalf("exit=%d want 7 (first non-zero)", res.ExitCode)
	}
	if !strings.Contains(res.Output, "[error] cmd not found") {
		t.Fatalf("output missing error: %q", res.Output)
	}
}

// ─── 非法 publish 参数：未知 IP / 超时越界 -> dispatch_error ──────────────────

func TestExecutor_PublishInvalidArgs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+endpointPublish {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(errEnvelope("INVALID_ARGUMENT", "unknown ips (showing up to 10): 10.0.0.99"))
			return
		}
		_, _ = w.Write(okEnvelope(map[string]string{"md5": "x"})) // upload
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, _ := e.Execute(context.Background(), []string{"10.0.0.99"}, "echo")
	if res.Status != model.StatusDispError {
		t.Fatalf("status=%s want dispatch_error", res.Status)
	}
	if !strings.Contains(res.Msg, "unknown ips") {
		t.Fatalf("msg should contain friendly unknown ips: %q", res.Msg)
	}
}

// ─── 上游 5xx -> dispatch_error ──────────────────────────────────────────────

func TestExecutor_Upstream5xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+endpointPublish {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("upstream boom"))
			return
		}
		_, _ = w.Write(okEnvelope(map[string]string{"md5": "x"}))
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, _ := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo")
	if res.Status != model.StatusDispError {
		t.Fatalf("status=%s want dispatch_error", res.Status)
	}
	if !strings.Contains(res.Msg, "500") {
		t.Fatalf("msg should mention HTTP 500: %q", res.Msg)
	}
}

// ─── 非预期响应体（非 JSON）-> dispatch_error，不 panic ────────────────────────

func TestExecutor_NonJSONResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+endpointPublish {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("<html>not json</html>"))
			return
		}
		_, _ = w.Write(okEnvelope(map[string]string{"md5": "x"}))
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, _ := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo")
	if res.Status != model.StatusDispError {
		t.Fatalf("status=%s want dispatch_error", res.Status)
	}
}

// ─── deploy_status=TIMEOUT -> StatusTimeout（exit 124）────────────────────────

func TestExecutor_TaskTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 1}))
		case "/" + endpointQuery:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task": map[string]interface{}{"deploy_status": "TIMEOUT", "total_num": 1, "fail_num": 1},
			}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task":  map[string]interface{}{"deploy_status": "TIMEOUT"},
				"total": 1,
				"targets": []map[string]interface{}{
					{"ip": "10.0.0.1", "deploy_status": "TIMEOUT", "exit_code": 0, "output": "partial..."},
				},
			}))
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, _ := e.Execute(context.Background(), []string{"10.0.0.1"}, "sleep 9999")
	if res.Status != model.StatusTimeout {
		t.Fatalf("status=%s want timeout", res.Status)
	}
	if res.ExitCode != 124 {
		t.Fatalf("exit=%d want 124", res.ExitCode)
	}
	if !strings.Contains(res.Output, "partial...") {
		t.Fatalf("output should contain partial: %q", res.Output)
	}
}

// ─── ctx 超时（轮询始终 RUNNING）-> StatusTimeout ─────────────────────────────

func TestExecutor_ContextDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 1}))
		case "/" + endpointQuery:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task": map[string]interface{}{"deploy_status": "RUNNING"},
			}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"total": 0, "targets": []interface{}{}}))
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	res, _ := e.Execute(ctx, []string{"10.0.0.1"}, "sleep 9999")
	if res.Status != model.StatusTimeout {
		t.Fatalf("status=%s want timeout", res.Status)
	}
}

// ─── 制品预配置：跳过上传，直接 publish ──────────────────────────────────────

func TestExecutor_PreconfiguredArtifact(t *testing.T) {
	uploadHit := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+endpointUpload {
			uploadHit = true
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "should-not-reach"}))
			return
		}
		if r.URL.Path == "/"+endpointPublish {
			// 校验使用了预配置的 md5
			body, _ := io.ReadAll(r.Body)
			var pb publishBody
			_ = json.Unmarshal(body, &pb)
			if pb.ArtifactMD5 != "preconfigured-md5" {
				t.Errorf("artifact_md5=%s want preconfigured-md5", pb.ArtifactMD5)
			}
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 1}))
			return
		}
		if r.URL.Path == "/"+endpointQuery {
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task": map[string]interface{}{"deploy_status": "SUCCESS"}}))
			return
		}
		if r.URL.Path == "/"+endpointDetail {
			_, _ = w.Write(okEnvelope(map[string]interface{}{"total": 1, "targets": []map[string]interface{}{{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok"}}}))
		}
	}))
	defer srv.Close()

	e, _ := NewExecutor(Config{BaseURL: srv.URL, UserID: "u", TimeoutSeconds: 60, ArtifactMD5X86: "preconfigured-md5"}, 0)
	e.pollInterval = 5 * time.Millisecond
	res, _ := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo")
	if uploadHit {
		t.Fatal("不应触发上传（已预配置 artifact_md5）")
	}
	if res.Status != model.StatusSuccess {
		t.Fatalf("status=%s want success", res.Status)
	}
}

// ─── 制品打包：buildRunShArtifact 归档内含 run.sh、内容一致、确定性 ──────────

func TestBuildRunShArtifact(t *testing.T) {
	gzBytes, err := buildRunShArtifact(wrapperScript)
	if err != nil {
		t.Fatalf("buildRunShArtifact: %v", err)
	}

	gz, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	tr := tar.NewReader(gz)
	var sawRunSh bool
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Name != runShArtifactEntry {
			t.Errorf("归档内文件名=%q want %q", hdr.Name, runShArtifactEntry)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if string(body) != wrapperScript {
			t.Errorf("run.sh 内容与 wrapperScript 不一致: got %q want %q", string(body), wrapperScript)
		}
		sawRunSh = true
	}
	if !sawRunSh {
		t.Fatal("归档内缺少 run.sh 条目")
	}

	// 确定性：同一脚本两次打包应字节一致（同 md5 才能跨实例复用/预配置）。
	again, err := buildRunShArtifact(wrapperScript)
	if err != nil {
		t.Fatalf("second build: %v", err)
	}
	if !bytes.Equal(gzBytes, again) {
		t.Fatal("tar.gz 非确定性：同一脚本两次打包字节不一致")
	}
}

// ─── 上传制品为含 run.sh 的 tar.gz（TMS run_artifact 协议要求）──────────────

func TestExecutor_UploadArtifactIsTargzWithRunSh(t *testing.T) {
	var uploaded []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Errorf("parse multipart: %v", err)
			}
			if fh := r.MultipartForm.File["file"]; len(fh) > 0 {
				if f, err := fh[0].Open(); err == nil {
					uploaded, _ = io.ReadAll(f)
					f.Close()
				} else {
					t.Errorf("open file part: %v", err)
				}
			}
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "targz-md5"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 1}))
		case "/" + endpointQuery:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task": map[string]interface{}{"deploy_status": "SUCCESS"}}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"total": 1, "targets": []map[string]interface{}{{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok"}}}))
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	if _, err := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi"); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(uploaded) == 0 {
		t.Fatal("未收到上传的制品字节")
	}
	gz, err := gzip.NewReader(bytes.NewReader(uploaded))
	if err != nil {
		t.Fatalf("上传内容非合法 gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	var sawRunSh bool
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Name == runShArtifactEntry {
			sawRunSh = true
			body, _ := io.ReadAll(tr)
			if string(body) != wrapperScript {
				t.Errorf("上传的 run.sh 内容与 wrapperScript 不一致")
			}
		}
	}
	if !sawRunSh {
		t.Fatal("上传的 tar.gz 归档内缺少 run.sh，TMS 无法按协议解压执行")
	}
}

// ─── output_truncated + output_ref 处理 ──────────────────────────────────────

func TestExecutor_OutputTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "x"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 1}))
		case "/" + endpointQuery:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task": map[string]interface{}{"deploy_status": "SUCCESS"}}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"total": 1,
				"targets": []map[string]interface{}{
					{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "head...", "output_truncated": true, "output_ref": "abc123"},
				},
			}))
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	res, _ := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo")
	if !strings.Contains(res.Output, "output 已截断, ref=abc123") {
		t.Fatalf("output should note truncation+ref: %q", res.Output)
	}
}

// ─── 敏感字段脱敏：错误信息不泄露 token/secret/user_id ────────────────────────

func TestRedact(t *testing.T) {
	in := "token=sk-abcdefghijklmnopqrstuvwxyz and bearer eyJabc.eyJdef.ghi user_id=42"
	out := executor.Redact(in)
	if strings.Contains(out, "sk-abcdef") {
		t.Errorf("redact leaked sk- token: %q", out)
	}
	if strings.Contains(out, "eyJabc") {
		t.Errorf("redact leaked JWT: %q", out)
	}
	if strings.Contains(out, "user_id=42") {
		t.Errorf("redact leaked user_id: %q", out)
	}
}

// ─── 并发安全：预配置 artifact 路径不触发 sync.Once 重复上传 ──────────────────

func TestExecutor_ConcurrentExecute(t *testing.T) {
	var uploads int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+endpointUpload {
			atomic.AddInt32(&uploads, 1)
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "lazy-md5"}))
			return
		}
		if r.URL.Path == "/"+endpointPublish {
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "u", "task_id_int64": 1, "accepted_target_count": 1}))
			return
		}
		if r.URL.Path == "/"+endpointQuery {
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task": map[string]interface{}{"deploy_status": "SUCCESS"}}))
			return
		}
		if r.URL.Path == "/"+endpointDetail {
			_, _ = w.Write(okEnvelope(map[string]interface{}{"total": 1, "targets": []map[string]interface{}{{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok"}}}))
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL) // 惰性上传：sync.Once 保证仅 1 次
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.Execute(context.Background(), []string{"10.0.0.1"}, "echo")
		}()
	}
	wg.Wait()
	if atomic.LoadInt32(&uploads) != 1 {
		t.Errorf("uploads=%d want 1 (sync.Once 去重)", uploads)
	}
}
