package chat

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
)

// failingConfirmStore 恒写失败的桩：模拟确认存储不可用（issue #2 回归——
// SavePending 失败必须上抛，调用方不得静默继续 ask）。
type failingConfirmStore struct{}

func (failingConfirmStore) SavePending(*PendingConfirm) error { return errors.New("redis down") }
func (failingConfirmStore) Take(string) *PendingConfirm       { return nil }
func (failingConfirmStore) Peek(string) bool                  { return false }

// assertConfirmBackendContract 两种实现的 TTL 行为契约（issue #2 验收）：
//   - 存活条目：Peek=true，Take 原子消费一次，再 Peek/Take 均空；
//   - 过期条目：Peek=false，Take=nil（过期后不可复活）。
//
// expire 由各实现触发自己的过期机制（内存回拨 ExpiresAt；Redis 快进 TTL）。
func assertConfirmBackendContract(t *testing.T, store ConfirmBackend, expire func()) {
	t.Helper()
	p := &PendingConfirm{ConfirmID: "cf_c1", ToolName: "t"}
	if err := store.SavePending(p); err != nil {
		t.Fatalf("save live pending: %v", err)
	}
	if p.ExpiresAt.IsZero() {
		t.Fatal("save must stamp ExpiresAt when absent")
	}
	if !store.Peek("cf_c1") {
		t.Fatal("fresh pending must peek true")
	}
	if got := store.Take("cf_c1"); got == nil || got.ToolName != "t" {
		t.Fatalf("take should consume once: %+v", got)
	}
	if store.Take("cf_c1") != nil || store.Peek("cf_c1") {
		t.Fatal("consumed pending must be gone")
	}

	if err := store.SavePending(&PendingConfirm{ConfirmID: "cf_c2", ToolName: "t"}); err != nil {
		t.Fatalf("save expiring pending: %v", err)
	}
	expire()
	if store.Peek("cf_c2") {
		t.Fatal("expired pending must peek false")
	}
	if store.Take("cf_c2") != nil {
		t.Fatal("expired pending must take nil")
	}
}

// TestConfirmStoreTTLContract 内存与 Redis 两种实现共用同一 TTL 契约。
func TestConfirmStoreTTLContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		st := newMemoryConfirmStore(time.Minute)
		defer st.Stop()
		assertConfirmBackendContract(t, st, func() {
			// 模拟时间流逝：全部待确认项推过有效期。
			st.mu.Lock()
			for _, p := range st.pending {
				p.ExpiresAt = time.Now().Add(-time.Second)
			}
			st.mu.Unlock()
		})
	})
	t.Run("redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		st := &redisConfirmStore{
			rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()}),
			ttl: time.Minute,
		}
		assertConfirmBackendContract(t, st, func() { mr.FastForward(2 * time.Minute) })
	})
}

// TestMemoryConfirmStoreSweepRemovesExpired 内存实现主动清扫：过期条目被
// 后台 sweeper（evictExpired 同判据）回收，未过期条目保留（issue #2）。
func TestMemoryConfirmStoreSweepRemovesExpired(t *testing.T) {
	st := newMemoryConfirmStore(time.Minute)
	defer st.Stop()
	_ = st.SavePending(&PendingConfirm{ConfirmID: "cf_e1", ToolName: "t"})
	_ = st.SavePending(&PendingConfirm{ConfirmID: "cf_live", ToolName: "t"})

	// 仅 cf_e1 推过有效期（未被消费也未被 Peek 的形态）。
	st.mu.Lock()
	st.pending["cf_e1"].ExpiresAt = time.Now().Add(-time.Second)
	st.mu.Unlock()

	st.evictExpired()

	st.mu.Lock()
	_, e1 := st.pending["cf_e1"]
	_, live := st.pending["cf_live"]
	st.mu.Unlock()
	if e1 {
		t.Fatal("sweep must remove expired entry")
	}
	if !live {
		t.Fatal("sweep must keep live entry")
	}
}

// TestMemoryConfirmStorePeekLazilyEvictsExpired 惰性清理：Peek 命中过期
// 条目时顺带删除，不再只读滞留（issue #2）。
func TestMemoryConfirmStorePeekLazilyEvictsExpired(t *testing.T) {
	st := newMemoryConfirmStore(time.Minute)
	defer st.Stop()
	_ = st.SavePending(&PendingConfirm{ConfirmID: "cf_lz", ToolName: "t",
		ExpiresAt: time.Now().Add(-time.Second)})

	if st.Peek("cf_lz") {
		t.Fatal("expired entry must peek false")
	}
	st.mu.Lock()
	_, still := st.pending["cf_lz"]
	st.mu.Unlock()
	if still {
		t.Fatal("peek must lazily evict expired entry")
	}
}

// TestMemoryConfirmStoreStopIdempotent Stop 可重复调用（换后端时收 sweeper）。
func TestMemoryConfirmStoreStopIdempotent(t *testing.T) {
	st := newMemoryConfirmStore(time.Minute)
	st.Stop()
	st.Stop() // 不 panic
}

// TestRedisConfirmStoreSaveFailureReturnsError Redis 不可用/序列化失败时
// SavePending 必须返回错误，不得静默丢弃（issue #2）。
func TestRedisConfirmStoreSaveFailureReturnsError(t *testing.T) {
	// 指向必然拒绝连接的端口：模拟 Redis 不可用。
	rdb := redis.NewClient(&redis.Options{
		Addr: "127.0.0.1:1", DialTimeout: 2 * time.Second,
		ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second,
	})
	st := &redisConfirmStore{rdb: rdb, ttl: time.Minute}
	if err := st.SavePending(&PendingConfirm{ConfirmID: "cf_x", ToolName: "t"}); err == nil {
		t.Fatal("save to unreachable redis must return error")
	}

	// 序列化失败同样不得静默返回（接口假定可能失败）。
	bad := &PendingConfirm{ConfirmID: "cf_bad", Arguments: json.RawMessage("{invalid")}
	if err := st.SavePending(bad); err == nil {
		t.Fatal("marshal failure must return error")
	}
}

// TestAskConfirmSaveFailureDeniesToolCall 确认项落库失败 → deny（带用户可
// 理解原因）而非静默 ask：工具回合能感知并终止该轮（issue #2 验收）。
func TestAskConfirmSaveFailureDeniesToolCall(t *testing.T) {
	svc, _ := newGateFixture(t, conf.PermgateConfig{})
	svc.SetConfirmBackend(failingConfirmStore{})
	sess := &session.Session{SessionID: "s1", UserID: "u1"}
	tc := llmToolCall("confirm_thing", "{}")
	verdict, confirmID, dec := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict != verdictDeny {
		t.Fatalf("save failure must deny tool call, got %v", verdict)
	}
	if confirmID != "" {
		t.Fatalf("failed save must not hand out confirm id, got %q", confirmID)
	}
	if dec.Reason == "" {
		t.Fatal("deny decision must carry user-understandable reason")
	}
}
