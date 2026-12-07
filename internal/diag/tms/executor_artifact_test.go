package tms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/tuxbuddy/tuxai-service/internal/diag/model"
)

// newFlowServer 返回 publish/query/detail 均成功的 TMS 桩服务，
// uploadHandler 用于自定义制品上传行为。
func newFlowServer(t *testing.T, uploadHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + endpointUpload:
			uploadHandler(w, r)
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
}

// 制品上传首次失败后，后续任务应能重新尝试上传并恢复，而不是永久返回同一个错误。
func TestExecutor_ArtifactUploadRetriesAfterFailure(t *testing.T) {
	var uploads int32
	srv := newFlowServer(t, func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&uploads, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
	})
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)

	res, err := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi")
	if err != nil {
		t.Fatalf("首次 Execute 返回 err: %v", err)
	}
	if res.Status != model.StatusDispError {
		t.Fatalf("首次 status=%s want %s", res.Status, model.StatusDispError)
	}

	res, err = e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi")
	if err != nil {
		t.Fatalf("重试 Execute 返回 err: %v", err)
	}
	if res.Status != model.StatusSuccess {
		t.Fatalf("重试 status=%s want success（上传失败不应被永久缓存），msg=%q", res.Status, res.Msg)
	}
	if got := atomic.LoadInt32(&uploads); got != 2 {
		t.Fatalf("上传次数=%d want 2", got)
	}
}

// 上传成功后应缓存 md5，后续任务不再重复上传。
func TestExecutor_ArtifactUploadCachedOnSuccess(t *testing.T) {
	var uploads int32
	srv := newFlowServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&uploads, 1)
		_, _ = w.Write(okEnvelope(map[string]string{"md5": "deadbeef"}))
	})
	defer srv.Close()

	e := newTestExecutor(t, srv.URL)
	for i := 0; i < 3; i++ {
		if _, err := e.Execute(context.Background(), []string{"10.0.0.1"}, "echo hi"); err != nil {
			t.Fatalf("Execute #%d err: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&uploads); got != 1 {
		t.Fatalf("上传次数=%d want 1（成功结果应被缓存）", got)
	}
}
