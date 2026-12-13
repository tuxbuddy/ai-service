// runstore.go — 执行态共享存储后端（issue #1：执行领域模型外置）：
//   - TurnBackend：活跃轮注册表（跨副本可观测谁在执行哪个会话），
//     TTL + 心跳续期——另一副本的 Cancel / Steer 据此路由到执行副本；
//   - AnchorBackend：会话墙钟 deadline 锚点（首轮认领写锚点、续跑沿用余量、
//     过期 deny-by-default）——重启/换副本不再丢锚点。
//
// 双实现对齐 confirm_store.go 的 ConfirmBackend 惯用法：接口方法不带 ctx
// （Redis 操作内部用 Background + 客户端超时），有 Redis 走 Redis，无 Redis
// 内存实现兜底（单实例部署 = v1 口径）。进程内的活跃轮句柄（cancel/steerFn/
// steps）仍归 turnRegistry——共享存储只放「事实」，不放执行句柄。
package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	"github.com/redis/go-redis/v9"
)

// activeTurnTTL 活跃轮登记 TTL：心跳按 activeTurnHeartbeat 周期续期；
// 执行副本崩溃后登记至多再存活一个 TTL，跨副本判定自然收敛为无在途轮。
const (
	activeTurnTTL       = 30 * time.Second
	activeTurnHeartbeat = activeTurnTTL / 3
	// memoryTurnSweepInterval 内存实现后台过期清扫周期（与 confirm_store 同款）。
	memoryTurnSweepInterval = 10 * time.Second
	// anchorGrace deadline 锚点在超时之后的保留窗口：锚点键 TTL = timeout +
	// anchorGrace。锚点过期后该会话新轮重新认领全额预算——与 v1「重启即重置」
	// 同级取舍；保留窗口内 deny-by-default 不漂移。
	anchorGrace = 24 * time.Hour
)

// ActiveTurnRecord 共享注册表中的一条活跃轮事实。
type ActiveTurnRecord struct {
	SessionID string `json:"session_id"`
	// Agent 执行副本标识（hostname[pid]）：跨副本取消/接管时可在日志里定位执行方。
	Agent string `json:"agent"`
	// TurnID 轮次令牌（uuid）：条件续期/注销的判据——同会话新一轮覆盖旧登记后，
	// 旧轮的心跳与注销不会误伤新登记（对应 turnRegistry.removeTurn 的身份校验）。
	TurnID string `json:"turn_id"`
	// StartedAt / DeadlineAt 本轮起止（DeadlineAt 按锚点余量换算；无时限 = 零值）。
	StartedAt  time.Time `json:"started_at"`
	DeadlineAt time.Time `json:"deadline_at"`
	// Status 执行状态；当前仅 running——终态不登记（注销即移除）。
	Status string `json:"status"`
}

// TurnBackend 活跃轮注册表存储后端。
type TurnBackend interface {
	// Register 登记在途轮（同会话重复登记 = 新一轮覆盖，与 turnRegistry.add 同口径）。
	Register(rec ActiveTurnRecord, ttl time.Duration) error
	// Heartbeat 续期；turnID 不匹配（已被新一轮覆盖）时拒绝续期。
	Heartbeat(sessionID, turnID string, ttl time.Duration) error
	// Deregister 条件注销：turnID 匹配才删。返回是否真的注销了本轮的登记。
	Deregister(sessionID, turnID string) (bool, error)
	// Get 查询会话在途轮事实（nil, nil = 无在途轮）。
	Get(sessionID string) (*ActiveTurnRecord, error)
}

func activeTurnKey(sessionID string) string { return "ai:active_turn:" + sessionID }

// newTurnBackend 构造活跃轮注册表：有 Redis 客户端时用 Redis，否则内存。
func NewTurnBackend(client *redis.Client) TurnBackend {
	if client != nil {
		return &redisTurnBackend{rdb: client}
	}
	return newMemoryTurnBackend()
}

// turnHeartbeatScript 条件续期（GET+比对 turn_id+SETEX 原子）：旧轮心跳不得
// 续到新一轮的登记上，纯 GET/SETEX 两步之间会被 Register 插队复活旧登记。
var turnHeartbeatScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur == false then return 0 end
local ok, rec = pcall(cjson.decode, cur)
if not ok then return 0 end
if rec['turn_id'] ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], cur, 'PX', tonumber(ARGV[2]))
return 1
`)

// turnDeregisterScript 条件注销（GET+比对 turn_id+DEL 原子）：先完成的旧轮
// 注销不得摘掉新一轮刚覆盖的登记（同 removeTurn 的身份校验语义）。
var turnDeregisterScript = redis.NewScript(`
local cur = redis.call('GET', KEYS[1])
if cur == false then return 0 end
local ok, rec = pcall(cjson.decode, cur)
if not ok then return 0 end
if rec['turn_id'] ~= ARGV[1] then return 0 end
redis.call('DEL', KEYS[1])
return 1
`)

// redisTurnBackend Redis 实现（键 ai:active_turn:{session_id}，JSON + TTL）。
type redisTurnBackend struct {
	rdb *redis.Client
}

func (b *redisTurnBackend) Register(rec ActiveTurnRecord, ttl time.Duration) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("register turn %s: marshal: %w", rec.TurnID, err)
	}
	if err := b.rdb.Set(context.Background(), activeTurnKey(rec.SessionID), raw, ttl).Err(); err != nil {
		return fmt.Errorf("register turn %s: redis set: %w", rec.TurnID, err)
	}
	return nil
}

// Heartbeat 脚本内比对 turn_id 后续期（PX 毫秒精度）：返回 0 = 键不存在或
// 已被新一轮覆盖，不视为错误（旧轮的心跳就此静默退场）。
func (b *redisTurnBackend) Heartbeat(sessionID, turnID string, ttl time.Duration) error {
	if err := turnHeartbeatScript.Run(context.Background(), b.rdb,
		[]string{activeTurnKey(sessionID)}, turnID, ttl.Milliseconds()).Err(); err != nil {
		return fmt.Errorf("heartbeat turn %s: redis: %w", turnID, err)
	}
	return nil
}

func (b *redisTurnBackend) Deregister(sessionID, turnID string) (bool, error) {
	v, err := turnDeregisterScript.Run(context.Background(), b.rdb,
		[]string{activeTurnKey(sessionID)}, turnID).Int()
	if err != nil {
		return false, fmt.Errorf("deregister turn %s: redis: %w", turnID, err)
	}
	return v == 1, nil
}

func (b *redisTurnBackend) Get(sessionID string) (*ActiveTurnRecord, error) {
	raw, err := b.rdb.Get(context.Background(), activeTurnKey(sessionID)).Result()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get active turn %s: redis: %w", sessionID, err)
	}
	var rec ActiveTurnRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return nil, fmt.Errorf("get active turn %s: unmarshal: %w", sessionID, err)
	}
	return &rec, nil
}

// memoryTurnEntry 内存条目：TTL 用绝对到期时间表达（惰性淘汰 + 后台清扫）。
type memoryTurnEntry struct {
	rec       ActiveTurnRecord
	expiresAt time.Time
}

// memoryTurnBackend 内存实现（无 Redis 的单实例兜底 = v1 口径：登记不可跨进程）。
type memoryTurnBackend struct {
	mu      sync.Mutex
	entries map[string]memoryTurnEntry // sessionID → 登记
	stop    chan struct{}
}

func newMemoryTurnBackend() *memoryTurnBackend {
	b := &memoryTurnBackend{entries: map[string]memoryTurnEntry{}, stop: make(chan struct{})}
	async.GoSafe(b.sweepLoop)
	return b
}

// Stop 停止后台清扫 goroutine（换后端时调用防泄漏）。
func (b *memoryTurnBackend) Stop() {
	select {
	case <-b.stop:
	default:
		close(b.stop)
	}
}

func (b *memoryTurnBackend) sweepLoop() {
	ticker := time.NewTicker(memoryTurnSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-ticker.C:
			b.evictExpired()
		}
	}
}

func (b *memoryTurnBackend) evictExpired() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for sid, e := range b.entries {
		if now.After(e.expiresAt) {
			delete(b.entries, sid)
		}
	}
}

func (b *memoryTurnBackend) Register(rec ActiveTurnRecord, ttl time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries[rec.SessionID] = memoryTurnEntry{rec: rec, expiresAt: time.Now().Add(ttl)}
	return nil
}

func (b *memoryTurnBackend) Heartbeat(sessionID, turnID string, ttl time.Duration) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[sessionID]
	if !ok || e.rec.TurnID != turnID {
		return nil
	}
	e.expiresAt = time.Now().Add(ttl)
	b.entries[sessionID] = e
	return nil
}

func (b *memoryTurnBackend) Deregister(sessionID, turnID string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[sessionID]
	if !ok || e.rec.TurnID != turnID {
		return false, nil
	}
	delete(b.entries, sessionID)
	return true, nil
}

func (b *memoryTurnBackend) Get(sessionID string) (*ActiveTurnRecord, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, ok := b.entries[sessionID]
	if !ok {
		return nil, nil
	}
	if time.Now().After(e.expiresAt) {
		delete(b.entries, sessionID)
		return nil, nil
	}
	rec := e.rec
	return &rec, nil
}

// AnchorBackend 会话墙钟锚点存储后端。语义（kernel/deadline）：
// 首轮认领写锚点、续跑沿用余量、过期返回 0（调用方 timed_out 收敛，
// deny-by-default）。*deadlineAnchors（kernel.go）为内存实现。
type AnchorBackend interface {
	Remaining(sessionID string, timeout time.Duration) time.Duration
}

func anchorKey(sessionID string) string { return "ai:deadline_anchor:" + sessionID }

// NewAnchorBackend 构造锚点存储：有 Redis 客户端时用 Redis，否则内存。
func NewAnchorBackend(client *redis.Client) AnchorBackend {
	if client != nil {
		return &redisAnchors{rdb: client}
	}
	return newDeadlineAnchors()
}

// redisAnchors Redis 实现（键 ai:deadline_anchor:{session_id}，值为锚点时刻
// unix nano；SETNX 认领，并发首轮只有一副本写成功，败者沿用胜者锚点）。
// 锚点持久窗口 = timeout + anchorGrace（见常量注释）。
type redisAnchors struct {
	rdb *redis.Client
}

// remainingFrom 锚点余量换算：过期 0（deny-by-default），未过期返回余量。
func remainingFrom(at time.Time, now time.Time) time.Duration {
	rem := at.Sub(now)
	if rem < 0 {
		return 0
	}
	return rem
}

func (a *redisAnchors) Remaining(sessionID string, timeout time.Duration) time.Duration {
	ctx := context.Background()
	now := time.Now()
	if raw, err := a.rdb.Get(ctx, anchorKey(sessionID)).Result(); err == nil {
		if at, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			return remainingFrom(time.Unix(0, at), now)
		}
	} else if err != redis.Nil {
		// 读失败 fail-open（存储故障 ≠ 会话超期）：按无锚点处理继续执行并告警。
		// deny-by-default 只对「锚点已过期」生效，不对基础设施故障生效。
		logx.Default().Warn("deadline anchor read failed, fallback to full budget",
			"session_id", sessionID, logx.ErrKey, err)
	}
	at := now.Add(timeout)
	ttl := timeout + anchorGrace
	ok, err := a.rdb.SetNX(ctx, anchorKey(sessionID), strconv.FormatInt(at.UnixNano(), 10), ttl).Result()
	if err != nil {
		logx.Default().Warn("deadline anchor claim failed, fallback to full budget",
			"session_id", sessionID, logx.ErrKey, err)
		return timeout
	}
	if !ok {
		// 另一副本先认领：沿用其锚点余量（锚点只写一次，新超时值不重置）。
		if raw, err := a.rdb.Get(ctx, anchorKey(sessionID)).Result(); err == nil {
			if at2, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
				return remainingFrom(time.Unix(0, at2), now)
			}
		}
	}
	return timeout
}

// agentIdentity 执行副本标识（登记到 ActiveTurnRecord.Agent，跨副本排查用）。
func agentIdentity() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "unknown-host"
	}
	return fmt.Sprintf("%s[%d]", h, os.Getpid())
}
