package executor

import (
	"context"
	"time"
)

// PollUntil 轮询 fetch 直至 terminal 为真。首查同样先等一个间隔——给
// 任务扇出/派发留时间（manage 与 tms 两个执行器的 waitTerminal 同款语义）。
//
// 返回值纪律与两个执行器的旧实现一致：
//   - ctx 取消/超时：返回最近一次快照（可为零值）与 ctx.Err()；
//   - fetch 出错：返回最近一次快照与该错误（调用方决定是否兜底）；
//   - terminal：返回当次快照与 nil。
func PollUntil[T any](ctx context.Context, interval time.Duration,
	fetch func(context.Context) (T, error), terminal func(T) bool,
) (T, error) {
	var last T
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-timer.C:
		}
		cur, err := fetch(ctx)
		if err != nil {
			return last, err
		}
		last = cur
		if terminal(cur) {
			return cur, nil
		}
		timer.Reset(interval)
	}
}
