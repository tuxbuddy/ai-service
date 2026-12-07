package tms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
)

// newNeverTerminalServer 返回一个任务永不进入终态的 TMS 桩服务，用于验证超时路径。
func newNeverTerminalServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "uuid-1", "task_id_int64": 1, "accepted_target_count": 1}))
		default:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task": map[string]interface{}{"task_id_int64": 1, "deploy_status": "RUNNING", "total_num": 1},
			}))
		}
	}))
}

// ctx 未携带 deadline 时，NewExecutor 传入的 runTimeout 应作为兜底超时生效。
func TestExecutor_RunTimeoutFallbackWithoutDeadline(t *testing.T) {
	srv := newNeverTerminalServer(t)
	defer srv.Close()

	e, err := NewExecutor(Config{BaseURL: srv.URL, UserID: "test-user", TimeoutSeconds: 60}, 300*time.Millisecond)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	e.pollInterval = 10 * time.Millisecond

	start := time.Now()
	res, err := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi")
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusTimeout {
		t.Fatalf("status=%s want %s", res.Status, model.StatusTimeout)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("耗时 %v，runTimeout 兜底未生效", elapsed)
	}
}

// 调用方已带 deadline 时应以调用方 ctx 为准，不被 runTimeout 覆盖。
func TestExecutor_CallerDeadlineWins(t *testing.T) {
	srv := newNeverTerminalServer(t)
	defer srv.Close()

	// runTimeout 很长，但调用方 ctx 很短：应由调用方 ctx 决定。
	e, err := NewExecutor(Config{BaseURL: srv.URL, UserID: "test-user", TimeoutSeconds: 60}, time.Hour)
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}
	e.pollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	res, err := e.Execute(ctx, []string{"10.0.0.1"}, "echo hi")
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusTimeout {
		t.Fatalf("status=%s want %s", res.Status, model.StatusTimeout)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("耗时 %v，调用方 deadline 未生效", elapsed)
	}
	if !strings.Contains(res.Msg, "超时") {
		t.Fatalf("msg=%q 未体现超时", res.Msg)
	}
}

// runTimeout 为 0 时不应引入额外超时，行为与原先一致。
func TestExecutor_RunTimeoutZeroKeepsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
		case "/" + endpointPublish:
			_, _ = w.Write(okEnvelope(map[string]interface{}{"task_id": "uuid-1", "task_id_int64": 1, "accepted_target_count": 1}))
		case "/" + endpointQuery:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task": map[string]interface{}{"task_id_int64": 1, "deploy_status": "SUCCESS", "total_num": 1, "succ_num": 1},
			}))
		case "/" + endpointDetail:
			_, _ = w.Write(okEnvelope(map[string]interface{}{
				"task":    map[string]interface{}{"deploy_status": "SUCCESS"},
				"total":   1,
				"targets": []map[string]interface{}{{"ip": "10.0.0.1", "deploy_status": "SUCCESS", "exit_code": 0, "output": "ok"}},
			}))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	e := newTestExecutor(t, srv.URL) // runTimeout = 0
	res, err := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi")
	if err != nil {
		t.Fatalf("Execute err: %v", err)
	}
	if res.Status != model.StatusSuccess {
		t.Fatalf("status=%s want success, msg=%q", res.Status, res.Msg)
	}
}
