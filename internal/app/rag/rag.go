// Package rag 轻量本地知识库检索：语料目录 → 分块 → BM25。
//
// 不引入向量库/外部服务：运维控制台的语料是"文档 + 排障手册"，规模在
// 几百篇以内，BM25（中文按二元词、英文按词）已经能给出可用的召回，
// 且零依赖、可离线、可单测。分数只用于排序，不对外承诺"相关度百分比"。
package rag

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Chunk 一条可检索片段。
type Chunk struct {
	Doc   string  `json:"doc"`
	Title string  `json:"title"`
	Text  string  `json:"text"`
	Score float64 `json:"score"`
}

// 分块参数：900 字上限、120 字重叠——运维文档常见"参数表 + 步骤"混排，
// 重叠保证跨块句子不被切断。
const (
	maxChunkRunes = 900
	overlapRunes  = 120
	maxFileBytes  = 1 << 20
)

type indexedChunk struct {
	doc   string
	title string
	text  string
	tf    map[string]int
	len   int
}

// Index 只读索引；构建一次，查询并发安全。
type Index struct {
	dir    string
	chunks []indexedChunk
	df     map[string]int
	avgLen float64
	mu     sync.RWMutex
	built  time.Time
}

// NewIndex 读取语料目录并建索引；目录不存在时返回空索引（Enabled=false），
// 由调用方决定是否降级——启动失败不应拖垮整个 AI 服务。
func NewIndex(dir string) (*Index, error) {
	idx := &Index{dir: dir, df: map[string]int{}}
	if strings.TrimSpace(dir) == "" {
		return idx, nil
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return idx, nil
	}
	var docs []string
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // 单个坏文件/坏目录不中断整库构建
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".md", ".txt", ".rst", ".yaml", ".yml":
			docs = append(docs, path)
		}
		return nil
	})
	if err != nil {
		return idx, err
	}
	sort.Strings(docs)
	for _, path := range docs {
		data, err := os.ReadFile(path)
		if err != nil || len(data) > maxFileBytes {
			continue
		}
		rel, _ := filepath.Rel(dir, path)
		idx.addDocument(rel, string(data))
	}
	idx.finish()
	idx.built = time.Now()
	return idx, nil
}

// BuildFromDocs 以内存文档建索引（测试与"动态语料"复用同一套逻辑）。
func BuildFromDocs(docs map[string]string) *Index {
	idx := &Index{df: map[string]int{}}
	names := make([]string, 0, len(docs))
	for name := range docs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		idx.addDocument(name, docs[name])
	}
	idx.finish()
	return idx
}

func (idx *Index) addDocument(doc, body string) {
	title := documentTitle(doc, body)
	for _, text := range splitChunks(body) {
		tf := map[string]int{}
		for _, tok := range tokenize(text) {
			tf[tok]++
		}
		idx.chunks = append(idx.chunks, indexedChunk{
			doc: doc, title: title, text: text, tf: tf, len: tokenCount(tf),
		})
	}
}

func (idx *Index) finish() {
	total := 0
	for _, c := range idx.chunks {
		total += c.len
		for tok := range c.tf {
			idx.df[tok]++
		}
	}
	if len(idx.chunks) > 0 {
		idx.avgLen = float64(total) / float64(len(idx.chunks))
	}
}

// Enabled 索引是否可用（无语料时上层直接跳过检索）。
func (idx *Index) Enabled() bool {
	if idx == nil {
		return false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.chunks) > 0
}

// Stats 语料规模（健康检查/诊断用）。
func (idx *Index) Stats() map[string]any {
	if idx == nil {
		return map[string]any{"enabled": false}
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	docs := map[string]struct{}{}
	for _, c := range idx.chunks {
		docs[c.doc] = struct{}{}
	}
	return map[string]any{"enabled": len(idx.chunks) > 0, "dir": idx.dir,
		"documents": len(docs), "chunks": len(idx.chunks), "built_at": idx.built.UnixMilli()}
}

// Search 返回得分最高的 k 条片段（score>0）。
func (idx *Index) Search(query string, k int) []Chunk {
	if !idx.Enabled() || k <= 0 {
		return nil
	}
	tokens := tokenize(query)
	if len(tokens) == 0 {
		return nil
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	const k1, b = 1.2, 0.75
	n := float64(len(idx.chunks))
	hits := make([]Chunk, 0, k)
	for _, c := range idx.chunks {
		score := 0.0
		for _, tok := range tokens {
			f := float64(c.tf[tok])
			if f == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(idx.df[tok])+0.5)/(float64(idx.df[tok])+0.5))
			denom := f + k1*(1-b+b*float64(c.len)/math.Max(idx.avgLen, 1))
			score += idf * f * (k1 + 1) / denom
		}
		if score <= 0 {
			continue
		}
		hits = append(hits, Chunk{Doc: c.doc, Title: c.title, Text: snippet(c.text, tokens, 320), Score: score})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// ---------- 内部工具 ----------

func documentTitle(doc, body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "#"))
		if line != "" {
			if r := []rune(line); len(r) > 60 {
				line = string(r[:60]) + "…"
			}
			return line
		}
	}
	return doc
}

func splitChunks(body string) []string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	var out []string
	runes := []rune(strings.TrimSpace(body))
	if len(runes) == 0 {
		return nil
	}
	for start := 0; start < len(runes); {
		end := start + maxChunkRunes
		if end > len(runes) {
			end = len(runes)
		}
		// 尽量在段落/句号处切断，避免把表格行劈开。
		if end < len(runes) {
			window := string(runes[start:end])
			if cut := strings.LastIndex(window, "\n\n"); cut > maxChunkRunes/2 {
				end = start + len([]rune(window[:cut]))
			}
		}
		out = append(out, strings.TrimSpace(string(runes[start:end])))
		if end >= len(runes) {
			break
		}
		start = end - overlapRunes
		if start < 0 {
			start = 0
		}
	}
	return out
}

// tokenize 中文取二元词、英文/数字取整词；查询与建索引共用同一口径。
func tokenize(text string) []string {
	text = strings.ToLower(text)
	var tokens []string
	var cjk []rune
	var latin []rune
	flushLatin := func() {
		if len(latin) > 0 {
			tokens = append(tokens, string(latin))
			latin = latin[:0]
		}
	}
	flushCJK := func() {
		if len(cjk) > 1 {
			for i := 0; i < len(cjk)-1; i++ {
				tokens = append(tokens, string(cjk[i:i+2]))
			}
		} else if len(cjk) == 1 {
			tokens = append(tokens, string(cjk))
		}
		cjk = cjk[:0]
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushLatin()
			cjk = append(cjk, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.':
			flushCJK()
			latin = append(latin, r)
		default:
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return tokens
}

func tokenCount(tf map[string]int) int {
	n := 0
	for _, v := range tf {
		n += v
	}
	return n
}

// snippet 截取命中词附近的一段，避免整篇塞进引用卡。
func snippet(text string, tokens []string, limit int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= limit {
		return string(runes)
	}
	idx := -1
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		if pos := strings.Index(string(runes), tok); pos >= 0 {
			idx = len([]rune(string(runes)[:pos]))
			break
		}
	}
	start := 0
	if idx > limit/3 {
		start = idx - limit/3
	}
	if start+limit > len(runes) {
		start = len(runes) - limit
	}
	if start < 0 {
		start = 0
	}
	out := string(runes[start : start+limit])
	if start > 0 {
		out = "…" + out
	}
	if start+limit < len(runes) {
		out += "…"
	}
	return out
}
