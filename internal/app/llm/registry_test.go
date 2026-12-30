package llm

import (
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// ms#55 验收：ExtraYAML 统一 oekit config 解码（${VAR} 展开 + 严格键面），
// 合法多 provider 正常注册、默认 provider 行为不变。
func TestNewRegistryExtraYAML(t *testing.T) {
	t.Setenv("MS55_KEY", "sk-from-env")

	cfg := &conf.LLMConfig{
		Name: "default", Provider: "openai", BaseURL: "https://api.default.example.com",
		APIKey: "sk-default", Model: "default-model",
		ExtraYAML: `- name: glm
  provider: glm
  host: https://open.bigmodel.cn/api/paas/v4
  api_key: ${MS55_KEY}
  model: glm-4
  display_name: GLM
  deep_think: true
- name: deepseek
  host: https://api.deepseek.com
  api_key: sk-ds
  model: deepseek-chat
`,
	}
	r, err := NewRegistry(cfg)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	list := r.List()
	if len(list) != 3 {
		t.Fatalf("models = %d, want 3 (default + 2 extras): %+v", len(list), list)
	}
	if r.Default() == nil {
		t.Fatal("默认 provider 缺失")
	}
	byID := map[string]ModelInfo{}
	for _, m := range list {
		byID[m.ID] = m
	}
	glm, ok := byID["glm"]
	if !ok {
		t.Fatalf("glm 未注册: %+v", list)
	}
	if !glm.DeepThink {
		t.Error("glm deep_think 应为 true")
	}
	// ${VAR} 展开到 api_key：经 Default() 行为间接验证不可行（不出网），
	// 直接检查条目存在性即可；api_key 的展开由 NewClient 持有（不外露），
	// 用 Get(id) 非 nil 判定注册成功。
	if r.Get("glm") == nil || r.Get("deepseek") == nil {
		t.Error("glm/deepseek 未注册")
	}
}

// 严格键面：未知键报错（含键名与建议），合法条目不受影响时才注册成功。
func TestNewRegistryExtraYAMLStrictRejectsUnknownKey(t *testing.T) {
	cfg := &conf.LLMConfig{
		Name: "default", Provider: "openai", BaseURL: "https://api.default.example.com",
		APIKey: "sk-default", Model: "default-model",
		ExtraYAML: "- name: glm\n  host: https://x\n  api_key: k\n  model: m\n  bogus_key: 1\n",
	}
	_, err := NewRegistry(cfg)
	if err == nil {
		t.Fatal("未知键应报错（严格模式）")
	}
	if !strings.Contains(err.Error(), "bogus_key") {
		t.Errorf("错误应点名未知键: %v", err)
	}
}

// 语法损坏：错误带 LLM_EXTRA_YAML 前缀（fail-fast 口径不变）。
func TestNewRegistryExtraYAMLSyntaxError(t *testing.T) {
	cfg := &conf.LLMConfig{
		Name: "default", BaseURL: "https://x", APIKey: "k", Model: "m",
		ExtraYAML: "- name: [broken\n",
	}
	_, err := NewRegistry(cfg)
	if err == nil {
		t.Fatal("语法损坏应报错")
	}
	if !strings.Contains(err.Error(), "LLM_EXTRA_YAML") {
		t.Errorf("错误应带 LLM_EXTRA_YAML 前缀: %v", err)
	}
}
