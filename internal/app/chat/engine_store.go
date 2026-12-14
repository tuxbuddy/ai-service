// engine_store.go — runtime 引擎的两份存储参考实现。
//
// # 为什么是进程内实现（如实说明，不装作跨进程）
//
// goagent-runtime/sqliteadapter 的参考存储 blank-import modernc.org/sqlite，
// 与本服务 gorm 入口（oekit/gormx/sqlitedrv → glebarez，同名驱动 "sqlite"）
// 在同一二进制里 init 即 panic（sqlitedrv 文档明示的注册者唯一性约束）。
// 故两份存储落进程内实现，作用域如实声明：
//
//   - rtSnapStore（checkpoint.StoreCAS）：序号 CAS 的进程内基线。本宿主的
//     Load **每次从会话存储重建历史**（engine_checkpoint.go），快照 Fields
//     不是真相面 ⇒ 跨重启的序号持久化没有消费者；进程内 CAS 挡住的是同
//     进程并发提交的回退，跨副本的并发由 turnStore（Redis 在途登记）挡。
//   - rtEffectStore（sideeffect.Store）：**每轮一个实例**（pipeline 随轮
//     构建）。作用域 = 单轮串行施加：同轮同 callID 的重复调用取回既有
//     结果（replayed），跨轮不共享——模型可能跨轮复用 call_id，共享反而
//     会误重放/撞身份。崩溃续跑（Journal/Resume）本宿主不装配，对账面
//     （ResolveUncertain/BeginReconcile）为契约完整性实现、运行期不可达。
package chat

import (
	"context"
	"sync"
	"time"

	"github.com/yi-nology/goagent-kernel/checkpoint"
	"github.com/yi-nology/goagent-kernel/sideeffect"
)

// rtSnapStore checkpoint.StoreCAS 的进程内实现（序号单调，seq=0 拒收）。
type rtSnapStore struct {
	mu    sync.Mutex
	snaps map[string]checkpoint.Snapshot
}

func newRTSnapStore() *rtSnapStore {
	return &rtSnapStore{snaps: map[string]checkpoint.Snapshot{}}
}

// SaveIfNewer 仅当已持久化序号严格小于本次时写入；seq=0 不是真实提交，拒。
func (s *rtSnapStore) SaveIfNewer(_ context.Context, snap checkpoint.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if snap.Seq == 0 {
		return checkpoint.ErrStaleSeq
	}
	cur, ok := s.snaps[snap.RunID]
	if ok && cur.Seq >= snap.Seq {
		return checkpoint.ErrStaleSeq
	}
	s.snaps[snap.RunID] = snap.Clone()
	return nil
}

// Load 无记录返回 ErrNotFound（首次执行的合法形态）。
func (s *rtSnapStore) Load(_ context.Context, runID string) (checkpoint.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.snaps[runID]
	if !ok {
		return checkpoint.Snapshot{}, checkpoint.ErrNotFound
	}
	return cur.Clone(), nil
}

// rtEffectStore sideeffect.Store 的进程内实现（每轮一个实例，作用域见文件头）。
//
// 判据顺序照 kernel Store 契约：已完成 > 结果未知 > 对账占用 > 执行意图
// > 资源被占 > 授予；凭据三项联查（资源 + 持有者 + 栅栏）。
type rtEffectStore struct {
	mu        sync.Mutex
	keys      map[sideeffect.Key]*rtKeyState
	resources map[string]*rtResourceState
	now       func() time.Time
}

// rtKeyState Key 级状态（做过/未知/意图/对账/身份）。
type rtKeyState struct {
	identSet      bool
	resource      string
	safety        sideeffect.RetrySafety
	payloadHash   string
	done          bool
	result        sideeffect.Result
	uncertain     bool
	uncertainWhy  string
	intent        *rtIntent
	recon         *rtReconcile
}

// rtIntent 执行意图（本次尝试的凭据锚点）。
type rtIntent struct {
	holder   string
	fence    sideeffect.Fence
	resource string
	expires  time.Time
}

// rtReconcile 对账占用。
type rtReconcile struct {
	holder  string
	expires time.Time
}

// rtResourceState 资源级状态（谁占着、第几代栅栏）。
type rtResourceState struct {
	holder string
	fence  sideeffect.Fence
	until  time.Time
}

// newRTEffectStore 建一轮的副作用闸存储。
func newRTEffectStore() *rtEffectStore {
	return &rtEffectStore{
		keys:      map[sideeffect.Key]*rtKeyState{},
		resources: map[string]*rtResourceState{},
		now:       time.Now,
	}
}

// clock 存储时钟（锁外取；契约测试可注入）。
func (s *rtEffectStore) clock() time.Time {
	s.mu.Lock()
	now := s.now
	s.mu.Unlock()
	if now == nil {
		return time.Now()
	}
	return now()
}

// keyLocked 取（或创建）Key 状态并先做身份判定（身份不可变优先于一切状态判定）。
func (s *rtEffectStore) keyLocked(act sideeffect.Action) (*rtKeyState, error) {
	rec, ok := s.keys[act.Key]
	if !ok {
		rec = &rtKeyState{}
		s.keys[act.Key] = rec
	}
	if !rec.identSet {
		rec.identSet = true
		rec.resource = act.Resource
		rec.safety = act.RetrySafety
		rec.payloadHash = sideeffect.HashPayload(act.Payload)
		return rec, nil
	}
	if rec.resource != act.Resource || rec.safety != act.RetrySafety ||
		rec.payloadHash != sideeffect.HashPayload(act.Payload) {
		return nil, sideeffect.ErrActionConflict
	}
	return rec, nil
}

// resourceLocked 取（或创建）资源状态。
func (s *rtEffectStore) resourceLocked(resource string) *rtResourceState {
	rr, ok := s.resources[resource]
	if !ok {
		rr = &rtResourceState{}
		s.resources[resource] = rr
	}
	return rr
}

// dropIntent 撤销执行意图（不动资源闸）。
func dropIntent(rec *rtKeyState) { rec.intent = nil }

// releaseResource 放资源闸（凭据一致才放——不能放掉新持有者的闸）。
func (s *rtEffectStore) releaseResource(resource string, lease sideeffect.Lease) {
	rr := s.resourceLocked(resource)
	if rr.holder == lease.Holder && rr.fence == lease.Fence {
		rr.holder = ""
	}
}

// checkLease 凭据三项联查（资源 + 持有者 + 栅栏）。
func checkLease(rec *rtKeyState, act sideeffect.Action, lease sideeffect.Lease) error {
	if lease.Resource != act.Resource {
		return sideeffect.ErrResourceMismatch
	}
	if rec.intent == nil {
		return sideeffect.ErrNotHolder
	}
	if rec.intent.holder != lease.Holder {
		return sideeffect.ErrNotHolder
	}
	if rec.intent.fence != lease.Fence {
		return sideeffect.ErrFenceStale
	}
	return nil
}

// Acquire 契约判定序：已完成 > 结果未知 > 对账占用 > 执行意图 > 资源被占 > 授予。
func (s *rtEffectStore) Acquire(_ context.Context, act sideeffect.Action, ttl time.Duration) (sideeffect.Outcome, sideeffect.Lease, sideeffect.Result, error) {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ttl <= 0 {
		return sideeffect.OutcomeContended, sideeffect.Lease{}, sideeffect.Result{}, sideeffect.ErrInvalidTTL
	}
	rec, err := s.keyLocked(act)
	if err != nil {
		return sideeffect.OutcomeContended, sideeffect.Lease{}, sideeffect.Result{}, err
	}
	if rec.done {
		return sideeffect.OutcomeReplayed, sideeffect.Lease{}, rec.result, nil
	}
	if rec.uncertain {
		return sideeffect.OutcomeUncertain, sideeffect.Lease{}, sideeffect.Result{}, nil
	}
	if rec.recon != nil {
		if now.Before(rec.recon.expires) {
			return sideeffect.OutcomeUncertain, sideeffect.Lease{}, sideeffect.Result{}, nil
		}
		rec.recon = nil // 对账者死亡不永久占住 Key（可重入）
	}
	if rec.intent != nil {
		if now.Before(rec.intent.expires) {
			return sideeffect.OutcomeContended, sideeffect.Lease{}, sideeffect.Result{}, nil
		}
		// 租约过期：结果未知（除非声明了下游按幂等键去重）。
		dropIntent(rec)
		if act.RetrySafety != sideeffect.RetrySafetySafe {
			rec.uncertain = true
			rec.uncertainWhy = "上一次尝试的租约已过期，结果未知"
			return sideeffect.OutcomeUncertain, sideeffect.Lease{}, sideeffect.Result{}, nil
		}
	}
	rr := s.resourceLocked(act.Resource)
	if rr.holder != "" && now.Before(rr.until) {
		return sideeffect.OutcomeContended, sideeffect.Lease{}, sideeffect.Result{}, nil
	}
	rr.fence++
	holder := sideeffect.MintHolder()
	rr.holder = holder
	rr.until = now.Add(ttl)
	rec.intent = &rtIntent{holder: holder, fence: rr.fence, resource: act.Resource, expires: now.Add(ttl)}
	return sideeffect.OutcomeApplied, sideeffect.Lease{
		Resource: act.Resource, Fence: rr.fence, Holder: holder, TTL: ttl,
	}, sideeffect.Result{}, nil
}

// Complete 记账（带凭据联查）：动作已施加，留存结果供重放取回。
func (s *rtEffectStore) Complete(_ context.Context, act sideeffect.Action, lease sideeffect.Lease, res sideeffect.Result) (sideeffect.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.keyLocked(act)
	if err != nil {
		return sideeffect.Result{}, err
	}
	if err := checkLease(rec, act, lease); err != nil {
		return sideeffect.Result{}, err
	}
	rec.done = true
	rec.result = res
	dropIntent(rec)
	s.releaseResource(act.Resource, lease)
	return res, nil
}

// Renew 校验凭据仍是最新代并续期（施加前的持有资格检查）。
func (s *rtEffectStore) Renew(_ context.Context, act sideeffect.Action, lease sideeffect.Lease, ttl time.Duration) (sideeffect.Lease, error) {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ttl <= 0 {
		return sideeffect.Lease{}, sideeffect.ErrInvalidTTL
	}
	rec, err := s.keyLocked(act)
	if err != nil {
		return sideeffect.Lease{}, err
	}
	if err := checkLease(rec, act, lease); err != nil {
		return sideeffect.Lease{}, err
	}
	rr := s.resourceLocked(act.Resource)
	if rr.holder != lease.Holder || rr.fence != lease.Fence {
		return sideeffect.Lease{}, sideeffect.ErrFenceStale
	}
	rr.until = now.Add(ttl)
	rec.intent.expires = now.Add(ttl)
	lease.TTL = ttl
	return lease, nil
}

// Release 放资源闸（不动意图；凭据不一致不放——不能放掉新持有者的闸）。
func (s *rtEffectStore) Release(_ context.Context, act sideeffect.Action, lease sideeffect.Lease) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.keyLocked(act); err != nil {
		return err
	}
	s.releaseResource(act.Resource, lease)
	return nil
}

// Abandon 撤销本次尝试的执行意图 + 放资源闸（失败收尾）。
func (s *rtEffectStore) Abandon(_ context.Context, act sideeffect.Action, lease sideeffect.Lease, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.keyLocked(act)
	if err != nil {
		return err
	}
	if rec.intent != nil && rec.intent.holder == lease.Holder && rec.intent.fence == lease.Fence {
		dropIntent(rec)
	}
	s.releaseResource(act.Resource, lease)
	return nil
}

// MarkUncertain 结果未知标记（意图撤销、资源闸放出，未知态继续挡着重试）。
func (s *rtEffectStore) MarkUncertain(_ context.Context, act sideeffect.Action, lease sideeffect.Lease, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.keyLocked(act)
	if err != nil {
		return err
	}
	if err := checkLease(rec, act, lease); err != nil {
		return err
	}
	rec.uncertain = true
	rec.uncertainWhy = reason
	dropIntent(rec)
	s.releaseResource(act.Resource, lease)
	return nil
}

// ResolveUncertain 对账裁决（本宿主不装配对账钩子——契约完整性面）。
func (s *rtEffectStore) ResolveUncertain(_ context.Context, act sideeffect.Action, res sideeffect.Resolution) (sideeffect.Outcome, sideeffect.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, err := s.keyLocked(act)
	if err != nil {
		return sideeffect.OutcomeContended, sideeffect.Result{}, err
	}
	if !rec.uncertain {
		return sideeffect.OutcomeContended, sideeffect.Result{}, sideeffect.ErrNotUncertain
	}
	if res.Applied {
		rec.uncertain = false
		rec.uncertainWhy = ""
		rec.done = true
		rec.result = res.Result
		return sideeffect.OutcomeReplayed, res.Result, nil
	}
	if rec.safety == sideeffect.RetrySafetyUnsafe && !res.ForceRetryable {
		return sideeffect.OutcomeContended, sideeffect.Result{}, sideeffect.ErrUnsafeNotRetryable
	}
	rec.uncertain = false
	rec.uncertainWhy = ""
	return sideeffect.OutcomeApplied, sideeffect.Result{}, nil
}

// BeginReconcile 对账认领（运行期不可达，契约完整性面）。
func (s *rtEffectStore) BeginReconcile(_ context.Context, act sideeffect.Action, ttl time.Duration) (sideeffect.Reconcile, error) {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ttl <= 0 {
		return sideeffect.Reconcile{}, sideeffect.ErrInvalidTTL
	}
	rec, err := s.keyLocked(act)
	if err != nil {
		return sideeffect.Reconcile{}, err
	}
	if !rec.uncertain {
		return sideeffect.Reconcile{}, sideeffect.ErrNotUncertain
	}
	if rec.recon != nil && now.Before(rec.recon.expires) {
		return sideeffect.Reconcile{}, sideeffect.ErrReconcileTaken
	}
	holder := sideeffect.MintHolder()
	rec.recon = &rtReconcile{holder: holder, expires: now.Add(ttl)}
	return sideeffect.Reconcile{Holder: holder, ExpiresAt: now.Add(ttl)}, nil
}