package diagagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// WaitTask 超时后的最终查询若挂起，不应把返回时间拖到 HTTP Client 超时。
func TestWaitTask_TimeoutDoesNotBlockOnHangingFinalQuery(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			// 首轮返回 running，让 WaitTask 走到超时分支。
			_, _ = w.Write([]byte(`{"id":"t1","status":"running"}`))
			return
		}
		// 超时后的最终查询：一直挂起，直到测试结束。
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	c := NewDiagliteClient(srv.URL)
	c.Client.Timeout = 60 * time.Second // 远大于 finalQueryTimeout，用于暴露原缺陷

	// poll 大于 timeout：首轮查询后即越过 deadline，第二次请求必定是超时分支的最终查询。
	start := time.Now()
	_, err := c.WaitTask(context.Background(), "t1", 100*time.Millisecond, 50*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("超时应返回错误")
	}
	if elapsed > finalQueryTimeout+5*time.Second {
		t.Fatalf("耗时 %v，最终查询未受短超时约束", elapsed)
	}
}

// 调用方 ctx 已取消时，超时分支的最终查询仍应能发出（不被已取消的 ctx 连带失败）。
func TestWaitTask_FinalQueryDetachedFromCanceledCtx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`{"id":"t1","status":"running"}`))
	}))
	defer srv.Close()

	c := NewDiagliteClient(srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立即取消

	// timeout 为 0，直接进入超时分支；最终查询应仍然发出并带回 last_status。
	_, err := c.WaitTask(ctx, "t1", 10*time.Millisecond, 0)
	if err == nil {
		t.Fatal("超时应返回错误")
	}
	if atomic.LoadInt32(&calls) == 0 {
		t.Fatal("最终状态查询未发出（ctx 取消不应阻断补查）")
	}
}

// 任务进入终态时应正常返回，不受超时分支改动影响。
func TestWaitTask_ReturnsOnTerminalStatus(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) < 2 {
			_, _ = w.Write([]byte(`{"id":"t1","status":"running"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"t1","status":"success","exit_code":0}`))
	}))
	defer srv.Close()

	c := NewDiagliteClient(srv.URL)
	tv, err := c.WaitTask(context.Background(), "t1", 10*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatalf("WaitTask: %v", err)
	}
	if tv.Status != "success" {
		t.Fatalf("status=%q want success", tv.Status)
	}
}
