// Package catalog 将常见主机诊断能力映射为可 Ansible 下发的 shell 预设。
package catalog

// Tool 描述一项「诊断工具 / 预设」（只读诊断能力的本地 shell 实现）。
type Tool struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Category    string            `json:"category"`
	Description string            `json:"description"`
	Source      string            `json:"source_ref"`
	Params      []Param           `json:"params,omitempty"`
	Tags        []string          `json:"tags,omitempty"`
}

// Param 预设参数。
type Param struct {
	Name        string `json:"name"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
	Example     string `json:"example,omitempty"`
}
