// Package skills 技能发现：SKILL.md / 单文件 Markdown（frontmatter）/ YAML。
// 对齐上游 skills 语义：always 注入系统提示，requested 经 use_skill 工具调用。
package skills

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// Skill 技能定义。
type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Type always | requested | manual（缺省 requested）。
	Type string `json:"type"`
	// SourcePath 便于 LLM 运行捆绑脚本。
	SourcePath string `json:"source_path,omitempty"`
	// Content 正文（frontmatter 之后）。
	Content string `json:"content"`
}

// Discover 扫描目录集合并发现技能；同名后者覆盖（目录优先级由调用方顺序决定）。
func Discover(dirs []string) []*Skill {
	byName := map[string]*Skill{}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		for _, s := range scanDir(dir) {
			byName[s.Name] = s
		}
	}
	out := make([]*Skill, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func scanDir(dir string) []*Skill {
	var out []*Skill
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case e.IsDir():
			skillFile := filepath.Join(path, "SKILL.md")
			if raw, err := os.ReadFile(skillFile); err == nil {
				if s := parse(raw, e.Name(), skillFile); s != nil {
					out = append(out, s)
				}
			}
		case strings.HasSuffix(e.Name(), ".md"):
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if s := parse(raw, strings.TrimSuffix(e.Name(), ".md"), path); s != nil {
				out = append(out, s)
			}
		}
	}
	return out
}

// parse 解析 frontmatter（--- 包围的 YAML 子集：name/description/type）。
func parse(raw []byte, fallbackName, sourcePath string) *Skill {
	text := string(raw)
	s := &Skill{Name: fallbackName, Type: "requested", SourcePath: sourcePath}
	if strings.HasPrefix(text, "---") {
		if end := strings.Index(text[3:], "\n---"); end >= 0 {
			front := text[3 : 3+end]
			body := strings.TrimSpace(text[3+end+4:])
			for _, line := range strings.Split(front, "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				v = strings.Trim(strings.TrimSpace(v), `"'`)
				switch strings.TrimSpace(k) {
				case "name":
					if v != "" {
						s.Name = v
					}
				case "description":
					s.Description = v
				case "type":
					switch v {
					case "always", "requested", "manual":
						s.Type = v
					}
				}
			}
			s.Content = body
			return s
		}
	}
	s.Content = text
	return s
}

// AlwaysPrompt 拼 always 类型技能的系统提示段。
func AlwaysPrompt(skills []*Skill) string {
	var b strings.Builder
	for _, s := range skills {
		if s.Type != "always" {
			continue
		}
		b.WriteString("### Skill: " + s.Name + "\n")
		if s.Description != "" {
			b.WriteString(s.Description + "\n")
		}
		b.WriteString(s.Content + "\n\n")
	}
	return b.String()
}

// UseSkillTool requested/manual 技能的调用入口。
type UseSkillTool struct {
	Skills []*Skill
}

func (t *UseSkillTool) Name() string { return "manage_use_skill" }

// RiskLevel 只回读技能内容（不落任何变更；技能内脚本经其他工具执行）→
// 低危（issue #10 矩阵，单源 tools.RiskLevel）。
func (t *UseSkillTool) RiskLevel() tools.RiskLevel { return tools.RiskLow }

func (t *UseSkillTool) Description() string {
	names := make([]string, 0, len(t.Skills))
	for _, s := range t.Skills {
		if s.Type != "always" {
			names = append(names, s.Name)
		}
	}
	return "加载并遵循一个已安装的技能。可用技能: " + strings.Join(names, ", ")
}

func (t *UseSkillTool) Parameters() json.RawMessage {
	return tools.SchemaObject([]string{"skill"}, map[string]any{
		"skill": map[string]any{"type": "string", "description": "技能名"},
	})
}

func (t *UseSkillTool) Execute(_ context.Context, args json.RawMessage, _ *tools.ToolContext) (any, error) {
	var in struct {
		Skill string `json:"skill"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Skill == "" {
		return nil, fmt.Errorf("skill is required")
	}
	for _, s := range t.Skills {
		if s.Name == in.Skill && s.Type != "always" {
			return map[string]any{
				"name":        s.Name,
				"content":     s.Content,
				"source_path": s.SourcePath,
				"instruction": "严格按技能内容执行；如技能包含脚本，用其 source_path 所在目录执行。",
			}, nil
		}
	}
	return nil, fmt.Errorf("skill %q not found", in.Skill)
}

// RegisterUseSkill 注册 use_skill 工具（有可用技能时）。
func RegisterUseSkill(r *tools.Registry, skills []*Skill) bool {
	var callable []*Skill
	for _, s := range skills {
		if s.Type != "always" {
			callable = append(callable, s)
		}
	}
	if len(callable) == 0 {
		return false
	}
	r.Register(&UseSkillTool{Skills: skills})
	return true
}
