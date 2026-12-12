package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/redis/go-redis/v9"
)

// ConfirmBackend 确认流存储后端（内存缺省；ENABLE_REDIS 时走 Redis，TTL 600s
// 对齐上游 ai:user_confirm:{id} 语义，键名改为 ai:user_confirm:{id}）。
//
// SavePending 返回 error（fail-loud，issue #2）：写入失败静默丢弃时，用户点了
// 「确认」控制面却查不到待确认项——确认流无声卡死，工具永不执行也不报错。
type ConfirmBackend interface {
	SavePending(p *PendingConfirm) error
	Take(confirmID string) *PendingConfirm
	// Peek 只读探测待确认项是否还在有效期内（不消费），供历史回放判断卡片是否已过期。
	Peek(confirmID string) bool
}

// memorySweepInterval 内存实现后台过期清扫周期（未被消费也未被 Peek 的
// 过期条目由 sweepLoop 定期回收，map 不再无界增长，issue #2）。
const memorySweepInterval = 5 * time.Minute

// memoryConfirmStore 内存实现（单实例部署默认）。
// 过期回收双保险：Take/Peek 访问时惰性淘汰 + 后台 sweeper 定期清扫
// （与 diagagent/session_store 同款 async.GoSafe + ticker 惯用法）。
type memoryConfirmStore struct {
	mu          sync.Mutex
	pending     map[string]*PendingConfirm
	ttl         time.Duration
	cleanupStop chan struct{}
}

func newMemoryConfirmStore(ttl time.Duration) *memoryConfirmStore {
	s := &memoryConfirmStore{
		pending:     map[string]*PendingConfirm{},
		ttl:         ttl,
		cleanupStop: make(chan struct{}),
	}
	async.GoSafe(s.sweepLoop)
	return s
}

// Stop 停止后台清扫 goroutine（进程退出可不显式调用；换后端时应调用防泄漏）。
func (s *memoryConfirmStore) Stop() {
	select {
	case <-s.cleanupStop:
		// 已关闭，避免重复 close panic。
	default:
		close(s.cleanupStop)
	}
}

// sweepLoop 定期触发过期条目清扫。
func (s *memoryConfirmStore) sweepLoop() {
	ticker := time.NewTicker(memorySweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.cleanupStop:
			return
		case <-ticker.C:
			s.evictExpired()
		}
	}
}

// evictExpired 删除全部已过期条目（后台清扫入口）。
func (s *memoryConfirmStore) evictExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, p := range s.pending {
		if confirmExpired(p, now) {
			delete(s.pending, id)
		}
	}
}

// confirmExpired 过期判据（ExpiresAt 零值视为不过期，与旧 Peek 语义一致）。
func confirmExpired(p *PendingConfirm, now time.Time) bool {
	return !p.ExpiresAt.IsZero() && now.After(p.ExpiresAt)
}

func (s *memoryConfirmStore) SavePending(p *PendingConfirm) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = time.Now().Add(s.ttl)
	}
	s.pending[p.ConfirmID] = p
	return nil
}

func (s *memoryConfirmStore) Take(confirmID string) *PendingConfirm {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[confirmID]
	if !ok {
		return nil
	}
	delete(s.pending, confirmID)
	if confirmExpired(p, time.Now()) {
		return nil
	}
	return p
}

// Peek 只读判断，不消费待确认项；顺带惰性淘汰过期条目。
func (s *memoryConfirmStore) Peek(confirmID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[confirmID]
	if !ok {
		return false
	}
	if confirmExpired(p, time.Now()) {
		delete(s.pending, confirmID)
		return false
	}
	return true
}

// redisConfirmStore Redis 实现。
type redisConfirmStore struct {
	rdb redis.UniversalClient
	ttl time.Duration
}

// NewConfirmStore 构造确认存储：有 Redis 客户端时用 Redis，否则内存。
func NewConfirmStore(client *redis.Client, ttl time.Duration) ConfirmBackend {
	if ttl <= 0 {
		ttl = 600 * time.Second
	}
	if client != nil {
		return &redisConfirmStore{rdb: client, ttl: ttl}
	}
	return newMemoryConfirmStore(ttl)
}

func confirmKey(id string) string { return "ai:user_confirm:" + id }

// SavePending 写入待确认项。写入失败必须上抛（issue #2）：序列化或 Redis
// SET 失败时返回错误，由调用方决定终止该轮并给出用户可理解的提示。
func (s *redisConfirmStore) SavePending(p *PendingConfirm) error {
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = time.Now().Add(s.ttl)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("save confirm %s: marshal: %w", p.ConfirmID, err)
	}
	if err := s.rdb.Set(context.Background(), confirmKey(p.ConfirmID), raw, s.ttl).Err(); err != nil {
		return fmt.Errorf("save confirm %s: redis set: %w", p.ConfirmID, err)
	}
	return nil
}

// Peek 只读判断（EXISTS）；过期/不存在返回 false。
func (s *redisConfirmStore) Peek(confirmID string) bool {
	n, err := s.rdb.Exists(context.Background(), confirmKey(confirmID)).Result()
	return err == nil && n > 0
}

// Take 原子取出（GETDEL）；过期/不存在返回 nil。
func (s *redisConfirmStore) Take(confirmID string) *PendingConfirm {
	raw, err := s.rdb.GetDel(context.Background(), confirmKey(confirmID)).Result()
	if err != nil {
		return nil
	}
	var p PendingConfirm
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil
	}
	if !p.ExpiresAt.IsZero() && time.Now().After(p.ExpiresAt) {
		return nil
	}
	return &p
}
