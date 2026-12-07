package diagagent

import (
	"context"
	"sync"
	"testing"
	"time"
)

func newShutdownTestServer(t *testing.T) *HTTPServer {
	t.Helper()
	cfg := &Root{}
	cfg.Server.DefaultSessionTimeout = 30 * time.Second
	return NewHTTPServer(cfg)
}

// Shutdown 应等待在途会话 goroutine 结束后再返回，并把会话落为终态。
func TestHTTPServer_ShutdownWaitsRunningSession(t *testing.T) {
	s := newShutdownTestServer(t)

	sess, err := s.store.Create("10.0.0.1", "why slow")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	started := make(chan struct{})
	var once sync.Once
	// 用受控的 runner 替代真实 LLM 调用：阻塞直到 ctx 取消。
	s.trackSession(func(ctx context.Context) {
		s.store.MarkRunning(sess.ID)
		once.Do(func() { close(started) })
		<-ctx.Done()
		s.store.FinishFailed(sess.ID, "会话被取消: "+ctx.Err().Error())
	})

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("会话未启动")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	got, ok := s.store.Get(sess.ID)
	if !ok {
		t.Fatal("会话不存在")
	}
	if got.Status == SessionRunning || got.Status == SessionPending {
		t.Errorf("Shutdown 后会话状态仍为 %s，应已落终态", got.Status)
	}
}

// 会话卡住不退出时，Shutdown 应在 ctx 到期后返回错误而非永久阻塞。
func TestHTTPServer_ShutdownRespectsContextDeadline(t *testing.T) {
	s := newShutdownTestServer(t)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	s.trackSession(func(ctx context.Context) {
		once.Do(func() { close(started) })
		<-release // 忽略 ctx，模拟无法及时退出
	})

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("会话未启动")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := s.Shutdown(ctx)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("会话未退出时 Shutdown 应返回错误")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Shutdown 耗时 %v，未遵守 ctx 截止时间", elapsed)
	}
	close(release)
}

// 无在途会话时 Shutdown 应立即返回。
func TestHTTPServer_ShutdownWithNoSessions(t *testing.T) {
	s := newShutdownTestServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("无会话时 Shutdown 耗时 %v，应立即返回", elapsed)
	}
}

// 关闭后不应再接受新会话。
func TestHTTPServer_TrackSessionRejectedAfterShutdown(t *testing.T) {
	s := newShutdownTestServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	if s.trackSession(func(ctx context.Context) {}) {
		t.Error("Shutdown 后 trackSession 应返回 false，不再启动新会话")
	}
}

// 重复 Shutdown 应幂等。
func TestHTTPServer_ShutdownIdempotent(t *testing.T) {
	s := newShutdownTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		if err := s.Shutdown(ctx); err != nil {
			t.Fatalf("第 %d 次 Shutdown: %v", i+1, err)
		}
	}
}
