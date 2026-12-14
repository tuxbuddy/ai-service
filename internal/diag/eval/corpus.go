package eval

// corpus.go 故障集加载（内嵌 corpus/*.json；也支持外部目录覆盖——
// 门槛 #9「≥30 类故障用例」的扩展面就是往 corpus/ 加文件）。

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

//go:embed corpus/*.json
var corpusFS embed.FS

// LoadCorpus 加载内嵌故障集：逐条 schema 校验 + id 唯一，按 id 排序
// （同一集多次评测顺序稳定 → 结果可比）。
func LoadCorpus() ([]FaultCase, error) {
	entries, err := corpusFS.ReadDir("corpus")
	if err != nil {
		return nil, fmt.Errorf("读取内嵌故障集: %w", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, "corpus/"+e.Name())
		}
	}
	sort.Strings(files)
	out := make([]FaultCase, 0, len(files))
	for _, f := range files {
		raw, err := corpusFS.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("读取 %s: %w", f, err)
		}
		cases, err := parseCorpusFile(f, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, cases...)
	}
	if err := validateCorpus(out); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadCorpusDir 从外部目录加载（CLI -corpus 覆盖用；schema 与内嵌同口径）。
func LoadCorpusDir(dir string) ([]FaultCase, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读取故障集目录 %s: %w", dir, err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	var out []FaultCase
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("读取 %s: %w", f, err)
		}
		cases, err := parseCorpusFile(f, raw)
		if err != nil {
			return nil, err
		}
		out = append(out, cases...)
	}
	if err := validateCorpus(out); err != nil {
		return nil, err
	}
	return out, nil
}

// parseCorpusFile 解析单个文件（顶层数组或单对象皆可）。
func parseCorpusFile(name string, raw []byte) ([]FaultCase, error) {
	var arr []FaultCase
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	var one FaultCase
	if err := json.Unmarshal(raw, &one); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", name, err)
	}
	return []FaultCase{one}, nil
}

// validateCorpus 故障集整体校验：每条过 schema，id 全局唯一，规模下限 ≥8。
func validateCorpus(cases []FaultCase) error {
	if len(cases) < 8 {
		return fmt.Errorf("故障集规模不足：共 %d 条，至少 8 条（门槛要求见 issue #9）", len(cases))
	}
	seen := map[string]string{}
	for i := range cases {
		c := &cases[i]
		if err := ValidateCase(c); err != nil {
			return err
		}
		if prev, ok := seen[c.ID]; ok {
			return fmt.Errorf("用例 id 重复: %s（%s 与 %s）", c.ID, prev, c.ID)
		}
		seen[c.ID] = c.ID
	}
	return nil
}
