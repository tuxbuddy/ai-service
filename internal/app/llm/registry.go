package llm

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// ModelInfo models 端点的条目（对齐上游 {id,name,description,deep_think,provider}）。
type ModelInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	DeepThink   bool   `json:"deep_think"`
	Provider    string `json:"provider,omitempty"`
}

// Registry 多 LLM 注册表：默认 provider + LLM_EXTRA_YAML 追加，
// 解析顺序 exact → prefix → default（对齐上游 LLMClientFactory）。
type Registry struct {
	entries   []*entry
	defaultID string
}

type entry struct {
	info   ModelInfo
	client *Client
}

// extraLLMConfig LLM_EXTRA_YAML 列表项（snake_case，与上游 AI_LLM_EXTRA_YAML 形态一致）。
type extraLLMConfig struct {
	Name        string  `yaml:"name"`
	Provider    string  `yaml:"provider"`
	DisplayName string  `yaml:"display_name"`
	Description string  `yaml:"description"`
	BaseURL     string  `yaml:"host"`
	APIKey      string  `yaml:"api_key"`
	Model       string  `yaml:"model"`
	DeepThink   bool    `yaml:"deep_think"`
	Temperature float64 `yaml:"temperature"`
	MaxTokens   int     `yaml:"max_tokens"`
}

// NewRegistry 构造注册表；ExtraYAML 非法项跳过并返回错误列表。
func NewRegistry(cfg *conf.LLMConfig) (*Registry, error) {
	r := &Registry{}
	if cfg.BaseURL != "" {
		name := cfg.Name
		if name == "" {
			name = "default"
		}
		opts := []Option{WithTemperature(cfg.Temperature)}
		if cfg.MaxTokens > 0 {
			opts = append(opts, WithMaxTokens(cfg.MaxTokens))
		}
		model := cfg.Model
		if model == "" {
			model = name
		}
		r.add(ModelInfo{
			ID:          name,
			Name:        orDefault(cfg.DisplayName, name),
			Description: cfg.Description,
			DeepThink:   cfg.DeepThink,
			Provider:    cfg.Provider,
		}, NewClient(cfg.BaseURL, cfg.APIKey, model, opts...))
		r.defaultID = name
	}

	if strings.TrimSpace(cfg.ExtraYAML) != "" {
		var extras []extraLLMConfig
		if err := yaml.Unmarshal([]byte(cfg.ExtraYAML), &extras); err != nil {
			return r, fmt.Errorf("parse LLM_EXTRA_YAML: %w", err)
		}
		for _, e := range extras {
			if e.Name == "" || e.BaseURL == "" {
				continue
			}
			opts := []Option{}
			if e.Temperature > 0 {
				opts = append(opts, WithTemperature(e.Temperature))
			}
			if e.MaxTokens > 0 {
				opts = append(opts, WithMaxTokens(e.MaxTokens))
			}
			model := e.Model
			if model == "" {
				model = e.Name
			}
			r.add(ModelInfo{
				ID:          e.Name,
				Name:        orDefault(e.DisplayName, e.Name),
				Description: e.Description,
				DeepThink:   e.DeepThink,
				Provider:    e.Provider,
			}, NewClient(strings.TrimRight(e.BaseURL, "/"), e.APIKey, model, opts...))
		}
	}
	if len(r.entries) == 0 {
		return r, fmt.Errorf("no LLM registered (set LLM_BASE_URL or LLM_EXTRA_YAML)")
	}
	if r.defaultID == "" {
		r.defaultID = r.entries[0].info.ID
	}
	return r, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (r *Registry) add(info ModelInfo, c *Client) {
	for i := range r.entries {
		if r.entries[i].info.ID == info.ID {
			r.entries[i] = &entry{info: info, client: c}
			return
		}
	}
	r.entries = append(r.entries, &entry{info: info, client: c})
}

// List 模型列表（按 ID 稳定排序）。
func (r *Registry) List() []ModelInfo {
	out := make([]ModelInfo, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Get 解析模型：exact → ID 前缀（请求 id 是注册 id 的前缀，如 "deep" 匹配
// "deepseek-r1"）→ 空串返回默认。未命中返回 nil。
func (r *Registry) Get(id string) *Client {
	if id == "" {
		return r.Default()
	}
	for _, e := range r.entries {
		if e.info.ID == id {
			return e.client
		}
	}
	for _, e := range r.entries {
		if strings.HasPrefix(e.info.ID, id) {
			return e.client
		}
	}
	return nil
}

// Default 默认模型客户端。
func (r *Registry) Default() *Client {
	for _, e := range r.entries {
		if e.info.ID == r.defaultID {
			return e.client
		}
	}
	if len(r.entries) > 0 {
		return r.entries[0].client
	}
	return nil
}

// Select 按 deep_think 偏好选择：优先 DeepThink 标记匹配的模型，否则默认。
func (r *Registry) Select(deepThink bool) *Client {
	for _, e := range r.entries {
		if e.info.DeepThink == deepThink {
			return e.client
		}
	}
	return r.Default()
}

// InfoOf 取模型信息。
func (r *Registry) InfoOf(id string) (ModelInfo, bool) {
	for _, e := range r.entries {
		if e.info.ID == id {
			return e.info, true
		}
	}
	return ModelInfo{}, false
}

var _ = json.Marshal
