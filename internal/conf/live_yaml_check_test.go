package conf

import (
	"os"
	"testing"

	"github.com/oekit/core/config"
)

// 现网 YAML 升级前自检（显式开启，默认跳过）：
//
//	LIVE_YAML_PATH=/abs/live.yaml go test ./internal/conf -run TestLiveYAMLStrict
//
// 严格解码与 loadFileConfig() 同口径（#29）。配置文件里的历史死键（如
// auth.token_ttl_hours）会让新版直接拒绝启动——升级前先把实际挂载的文件过一遍，
// 报错会列出该层合法键。取现网文件：
//
//	kubectl -n manage get cm ai-service-config -o jsonpath='{.data.config\.yaml}' > live.yaml
func TestLiveYAMLStrict(t *testing.T) {
	path := os.Getenv("LIVE_YAML_PATH")
	if path == "" {
		t.Skip("LIVE_YAML_PATH 未设置（设置后对现网 YAML 做严格解码自检）")
	}
	var fc fileConfig
	if err := config.LoadFile(path, &fc, config.WithStrict()); err != nil {
		t.Fatalf("现网 YAML 过不了严格解码，新版会拒绝启动；先按提示删掉未知键再升级：\n%v", err)
	}
}
