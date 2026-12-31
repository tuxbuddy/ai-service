// Package nacosconf 是 Nacos 配置面（NACOS_CONFIG_*，缺省关闭）的客户端接线：
// 启动期首读 + 运行期热更监听。
//
// 职责切分：
//
//   - internal/conf：schema（RemoteConfig，与 etc/config.yaml 同形的 fileConfig）、
//     远程解析（ParseRemoteConfig，严格解码 + 敏感键拒载）、启动期整份应用
//     （conf.ApplyStartup）、运行期热更白名单（conf.ApplyHotReload）、
//     NacosConfig 接入参数与校验——纯函数，可单测；
//   - 本包：SDK 客户端装配（依赖隔离纪律：nacos-sdk-go 只经 registry/nacos
//     嵌套模块进入，本包不直接 import SDK）+ 首读重试 + ConfigWatcher 编排。
//
// 失败口径（对齐 manage-service）：首读失败、监听注册失败都只返回 error 由
// 调用方 warn——回落本地配置（env + CONFIG_PATH）继续跑，绝不阻断启动。
//
// 降级口径：NacosConfig.ConfigEnabled=false（缺省）时两函数都是 no-op，
// 进程行为与接入前完全一致（零行为变化）。
package nacosconf

import (
	"context"
	"fmt"
	"strings"

	"github.com/oekit/concurrency/retry"
	"github.com/oekit/core/config"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/reflectx"
	nacospkg "github.com/oekit/registry/nacos"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

var logger = logx.Delegating("nacosconf")

// Bootstrap 把配置面接入参数转成 registry/nacos 的连接配置（config client 工厂入参）。
func Bootstrap(c conf.NacosConfig) nacospkg.Bootstrap {
	return nacospkg.Bootstrap{
		Addr:              c.Addr,
		NamespaceId:       c.Namespace,
		Group:             c.Group,
		DataId:            c.DataId,
		Username:          c.Username,
		Password:          c.Password,
		FirstReadAttempts: c.FirstReadAttempts,
	}
}

// LoadRemote 启动期首读远程 dataId 并整份应用到 live。
//
// 流程：新建 config client → registry/nacos ConfigSource 带退避重试首读 →
// 严格解析（与本地 YAML 同一解码线）→ 在深拷贝上应用（全部非敏感字段）→
// conf.Validate 校验 → 提交回 live。
//
// 返回：
//   - applied：实际生效的字段路径（yaml 键名）；
//   - err：首读/解析/校验失败——此时 live 未被改写，调用方 warn 后继续用本地
//     配置（env + CONFIG_PATH YAML），进程不阻断。
func LoadRemote(ctx context.Context, live *conf.Config) ([]string, error) {
	if live == nil || !live.Nacos.ConfigEnabled {
		return nil, nil // 缺省关闭：零行为变化
	}
	bs := Bootstrap(live.Nacos)
	client, err := nacospkg.NewConfigClient(bs)
	if err != nil {
		return nil, fmt.Errorf("nacos config client: %w", err)
	}
	defer client.CloseClient()

	src := nacospkg.NewConfigSource(client, bs)
	data, err := readFirstWithRetry(ctx, src, bs)
	if err != nil {
		return nil, fmt.Errorf("get nacos config [%s/%s]: %w", bs.GroupOrDefault(), bs.DataId, err)
	}
	if strings.TrimSpace(string(data)) == "" {
		logger.Warn("nacos config content is empty; using local config", "dataId", bs.DataId)
		return nil, nil
	}
	rc, err := conf.ParseRemoteConfig(data)
	if err != nil {
		return nil, err
	}

	// 在深拷贝上合并再校验：校验失败时 live 保持本地配置（回落）。
	next := reflectx.DeepCopy(*live)
	applied := conf.ApplyStartup(&next, rc)
	if err := conf.Validate(&next); err != nil {
		return nil, fmt.Errorf("validate nacos remote config: %w", err)
	}
	*live = next
	if len(applied) > 0 {
		logger.Info("nacos config loaded", "dataId", bs.DataId, "applied", applied)
	}
	return applied, nil
}

// readFirstWithRetry 首读带退避重试：Nacos 鉴权开启 + ClusterIP 启动窗口短暂
// 无 ready 后端是常态（login 失败 → 后续读取 403），首读不重试会让远程配置面
// 永久回落本地（registry/nacos 的 DefaultFirstReadAttempts 同口径）。
func readFirstWithRetry(ctx context.Context, src *nacospkg.ConfigSource, bs nacospkg.Bootstrap) ([]byte, error) {
	attempts := bs.FirstReadAttemptsOrDefault()
	return retry.DoValue(ctx, retry.Config{
		Attempts: attempts,
		Delay:    bs.FirstReadBackoffOrDefault(),
		Linear:   true,
	}, func(attempt int) ([]byte, error) {
		data, err := src.Read()
		if err != nil {
			logger.Warn("get nacos config failed",
				"dataId", bs.DataId, "group", bs.GroupOrDefault(),
				"attempt", attempt, "attempts", attempts, logx.ErrKey, err)
		}
		return data, err
	})
}

// WatchRemote 挂运行期配置热更监听：dataId 变更推送到达时，按热更白名单应用到
// live（conf.ApplyHotReload），非白名单变化打 warn（需重启生效）。
//
// 复用 oekit 的 core/config.ConfigWatcher + registry/nacos.ConfigSource：变更
// 串行投递、回调 panic 隔离、背压合并、Close 收口（core#312）由库承担。
// 监听生命周期绑定 ctx：ctx 取消即关闭 watcher（摘订阅、停 dispatch）并关 client。
// 注册失败返回 error（调用方 warn——热更失效但首读值继续生效，不阻断启动）。
func WatchRemote(ctx context.Context, live *conf.Config) error {
	if live == nil || !live.Nacos.ConfigEnabled {
		return nil // 缺省关闭：零行为变化
	}
	bs := Bootstrap(live.Nacos)
	client, err := nacospkg.NewConfigClient(bs)
	if err != nil {
		return fmt.Errorf("nacos config client: %w", err)
	}
	src := nacospkg.NewConfigSource(client, bs)
	w := config.NewConfigWatcher[conf.RemoteConfig](src, func(data []byte) (*conf.RemoteConfig, error) {
		return conf.ParseRemoteConfig(data)
	})
	w.OnChange(func(_, next *conf.RemoteConfig) {
		applied, ignored := conf.ApplyHotReload(live, next)
		logApply("nacos config reloaded", bs, applied, ignored)
	})
	if err := w.Start(ctx); err != nil {
		client.CloseClient()
		return fmt.Errorf("start nacos config watcher: %w", err)
	}
	// ConfigSource.Watch 是 void 签名（失败只能经 Err() 查）：ListenConfig 注册
	// 失败必须让调用方看见，否则热更从未挂上却像成功一样静默。
	if err := src.Err(); err != nil {
		_ = w.Close(context.Background())
		client.CloseClient()
		return fmt.Errorf("watch nacos config: %w", err)
	}
	if done := ctx.Done(); done != nil {
		go func() {
			<-done
			_ = w.Close(context.Background())
			client.CloseClient()
		}()
	}
	return nil
}

// logApply 记录热更结果：生效字段逐条 Info；被白名单拒绝的远程变更显式 Warn
// （运维在 Nacos 上改了但进程不会变——静默忽略会造成「改了没生效」的排障黑洞）。
func logApply(msg string, bs nacospkg.Bootstrap, applied, ignored []string) {
	if len(applied) == 0 && len(ignored) == 0 {
		return
	}
	if len(applied) > 0 {
		logger.Info(msg, "dataId", bs.DataId, "applied", applied)
	}
	if len(ignored) > 0 {
		logger.Warn("nacos config: 非热更字段变更被忽略（需重启生效）",
			"dataId", bs.DataId, "ignored", ignored)
	}
}
