package chat

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// ConfirmBackend 确认流存储后端（内存缺省；ENABLE_REDIS 时走 Redis，TTL 600s
// 对齐上游 ai:user_confirm:{id} 语义，键名改为 ai:user_confirm:{id}）。
type ConfirmBackend interface {
	SavePending(p *PendingConfirm)
	Take(confirmID string) *PendingConfirm
	// Peek 只读探测待确认项是否还在有效期内（不消费），供历史回放判断卡片是否已过期。
	Peek(confirmID string) bool
}

// memoryConfirmStore 内存实现（单实例部署默认）。
type memoryConfirmStore struct {
	mu      sync.Mutex
	pending map[string]*PendingConfirm
	ttl     time.Duration
}

func newMemoryConfirmStore(ttl time.Duration) *memoryConfirmStore {
	return &memoryConfirmStore{pending: map[string]*PendingConfirm{}, ttl: ttl}
}

func (s *memoryConfirmStore) SavePending(p *PendingConfirm) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = time.Now().Add(s.ttl)
	}
	s.pending[p.ConfirmID] = p
}

func (s *memoryConfirmStore) Take(confirmID string) *PendingConfirm {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[confirmID]
	if !ok {
		return nil
	}
	delete(s.pending, confirmID)
	if time.Now().After(p.ExpiresAt) {
		return nil
	}
	return p
}

// Peek 只读判断，不消费待确认项。
func (s *memoryConfirmStore) Peek(confirmID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[confirmID]
	if !ok {
		return false
	}
	return p.ExpiresAt.IsZero() || time.Now().Before(p.ExpiresAt)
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

func (s *redisConfirmStore) SavePending(p *PendingConfirm) {
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = time.Now().Add(s.ttl)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return
	}
	_ = s.rdb.Set(context.Background(), confirmKey(p.ConfirmID), raw, s.ttl).Err()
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
