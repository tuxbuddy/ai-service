package conf

import (
	"fmt"
	"strings"

	"github.com/oekit/core/config"
)

// NacosConfig Nacos 配置面接入（NACOS_CONFIG_*，缺省关闭 = 零行为变化）。
//
// 口径与 manage-service internal/conf/nacos.go 一致：
//   - 连接参数只走环境变量——远程配置不能改「从哪读配置」；
//   - dataId 命名口径 <svc>[-prod].yaml：dev/debug → ai-service.yaml，
//     prod（SERVER_MODE=release 或 NACOS_ENV=prod）→ ai-service-prod.yaml，
//     且 prod 环境 dataId 不以 -prod 结尾启动 fail-fast（防误拉 dev 配置）；
//   - 开启后启动期从 dataId 首读，远程非零值 > 环境变量 > 本地 YAML；
//     首读/监听失败只 warn 并回落本地配置，不阻断启动。
type NacosConfig struct {
	// ConfigEnabled 配置面开关（NACOS_CONFIG_ENABLED，缺省 false）。
	ConfigEnabled bool
	// Addr Nacos 服务端地址 host:port（NACOS_CONFIG_ADDR）。开启时为空 fail-fast。
	Addr string
	// Namespace 配置面命名空间（NACOS_CONFIG_NAMESPACE）。
	Namespace string
	// Group 配置分组（NACOS_CONFIG_GROUP，空 = DEFAULT_GROUP）。
	Group string
	// DataId 远程 dataId（NACOS_CONFIG_DATA_ID；缺省按平台口径推导）。
	DataId string
	// Username / Password Nacos 认证（NACOS_CONFIG_USERNAME / NACOS_CONFIG_PASSWORD）。
	Username string
	Password string
	// Env 运行环境（NACOS_ENV，dev|prod）；缺省按 SERVER_MODE 推导（release → prod）。
	Env string
	// FirstReadAttempts 首读重试次数（NACOS_FIRST_READ_ATTEMPTS）：0 = 库缺省 3 次，
	// 负数 = 只读一次不重试。
	FirstReadAttempts int
}

// loadNacosConfig 从环境变量读取配置面接入参数并补齐缺省（Env → DataId 口径）。
// 连接参数不接受 YAML / 远程来源：改「从哪读配置」只能走环境变量。
func loadNacosConfig(appName, serverMode string) NacosConfig {
	c := NacosConfig{
		ConfigEnabled:     boolWithDefault("NACOS_CONFIG_ENABLED", false),
		Addr:              strings.TrimSpace(config.Get("NACOS_CONFIG_ADDR")),
		Namespace:         strings.TrimSpace(config.Get("NACOS_CONFIG_NAMESPACE")),
		Group:             strings.TrimSpace(config.Get("NACOS_CONFIG_GROUP")),
		DataId:            strings.TrimSpace(config.Get("NACOS_CONFIG_DATA_ID")),
		Username:          strings.TrimSpace(config.Get("NACOS_CONFIG_USERNAME")),
		Password:          config.Get("NACOS_CONFIG_PASSWORD"),
		Env:               strings.TrimSpace(config.Get("NACOS_ENV")),
		FirstReadAttempts: config.GetIntWithDefault("NACOS_FIRST_READ_ATTEMPTS", 0),
	}
	c.applyDefaults(appName, serverMode)
	return c
}

// applyDefaults 按环境推导缺省值（Env → DataId 平台口径）。显式值不覆盖。
func (c *NacosConfig) applyDefaults(appName, serverMode string) {
	prod := strings.EqualFold(strings.TrimSpace(serverMode), "release")
	if c.Env == "" {
		if prod {
			c.Env = "prod"
		} else {
			c.Env = "dev"
		}
	}
	if c.DataId == "" && appName != "" {
		if strings.EqualFold(c.Env, "prod") {
			c.DataId = appName + "-prod.yaml"
		} else {
			c.DataId = appName + ".yaml"
		}
	}
}

// validate 接入面校验：开启必须有 Addr；prod 环境 dataId 必须以 -prod 结尾。
func (c *NacosConfig) validate() error {
	if !c.ConfigEnabled {
		return nil
	}
	if strings.TrimSpace(c.Addr) == "" {
		return fmt.Errorf("config: NACOS_CONFIG_ENABLED=true 时必须设置 NACOS_CONFIG_ADDR")
	}
	if strings.EqualFold(c.Env, "prod") {
		base := strings.TrimSuffix(strings.TrimSpace(c.DataId), ".yaml")
		if !strings.HasSuffix(base, "-prod") {
			return fmt.Errorf(
				"config: prod 环境 Nacos dataId 必须以 -prod 结尾（平台口径 <svc>[-prod].yaml），got %q",
				c.DataId)
		}
	}
	return nil
}
