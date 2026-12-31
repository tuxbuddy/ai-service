package nacosconf

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// 缺省关闭（零行为变化）：ConfigEnabled=false 时首读与监听都是 no-op。
func TestRemoteConfigDisabledByDefault(t *testing.T) {
	live := &conf.Config{}
	applied, err := LoadRemote(context.Background(), live)
	if err != nil {
		t.Fatalf("未开启时首读不应报错: %v", err)
	}
	if applied != nil {
		t.Fatalf("未开启时不应有生效字段: %v", applied)
	}
	if err := WatchRemote(context.Background(), live); err != nil {
		t.Fatalf("未开启时挂监听不应报错: %v", err)
	}
}

// Nacos 缺席（本机闭端口）→ 首读失败返回 error 且 live 不被改写：调用方 warn
// 后回落本地配置（env + CONFIG_PATH），启动不被阻断。
func TestLoadRemoteFallsBackWhenNacosAbsent(t *testing.T) {
	live := &conf.Config{}
	live.Nacos.ConfigEnabled = true
	live.Nacos.Addr = "127.0.0.1:1" // 本机闭端口：连接立即被拒
	live.Nacos.Env = "dev"
	live.Nacos.DataId = "ai-service.yaml"
	live.Nacos.FirstReadAttempts = -1 // 单次读、不退避（测试不等 2s 基数）
	live.Server.Port = 18080
	live.LLM.Model = "local-model"

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	applied, err := LoadRemote(ctx, live)
	if err == nil {
		t.Fatal("Nacos 缺席时期望首读失败（回落本地由调用方负责）")
	}
	if applied != nil {
		t.Fatalf("失败时不应有生效字段: %v", applied)
	}
	if live.Server.Port != 18080 || live.LLM.Model != "local-model" {
		t.Fatalf("首读失败不得改写 live: port=%d model=%q", live.Server.Port, live.LLM.Model)
	}
}

// Bootstrap 透传连接参数与首读重试参数。
func TestBootstrapCarriesConfig(t *testing.T) {
	bs := Bootstrap(conf.NacosConfig{
		Addr: "nacos:8848", Namespace: "studio", Group: "G", DataId: "ai-service.yaml",
		Username: "u", Password: "p", FirstReadAttempts: -1,
	})
	if bs.Addr != "nacos:8848" || bs.NamespaceId != "studio" || bs.Group != "G" || bs.DataId != "ai-service.yaml" ||
		bs.Username != "u" || bs.Password != "p" || bs.FirstReadAttempts != -1 {
		t.Fatalf("Bootstrap 透传错误: %+v", bs)
	}
}
