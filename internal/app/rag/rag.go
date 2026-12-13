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
	Doc string `json:"doc"`
	// Index 块在该文档内的序号（从 0 起）：前端据此回到原文核对。
	Index int     `json:"index"`
	Title string  `json:"title"`
	Text  string  `json:"text"`
	Score float64 `json:"score"`
}

// Document 语料文档概要（知识库面板/引用溯源用）。
type Document struct {
	Doc    string `json:"doc"`
	Title  string `json:"title"`
	Chunks int    `json:"chunks"`
	Chars  int    `json:"chars"`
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
	index int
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
	// 向量检索（embedding 可用时由 bootstrap 异步写入；空 = 只走 BM25）。
	vectors [][]float32
	norms   []float32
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
		if err != nil {
			return nil // 单个坏文件/坏目录不中断整库构建
		}
		// ConfigMap 挂载用 ..data/..2026_xx 做原子切换：跳过以 . 开头的临时目录与
		// 符号链接，否则同一篇语料会被索引两次（线上实测 6 篇变 12 篇），
		// 引用里还会带上 "..2026_12_10_.../" 这种噪音路径。
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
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
	for i, text := range splitChunks(body) {
		tf := map[string]int{}
		for _, tok := range tokenize(text) {
			tf[tok]++
		}
		// 标题/文档名加权：运维文档里"备份""端口"常常只出现在标题，
		// 正文未必重复，不加权就会漏召回。权重只影响打分，不进 len 归一化。
		for _, tok := range tokenize(title + " " + doc) {
			tf[tok] += 2
		}
		idx.chunks = append(idx.chunks, indexedChunk{
			doc: doc, index: i, title: title, text: text, tf: tf, len: tokenCount(tf),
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
	weighted := expandQuery(tokens)
	idx.mu.RLock()
	defer idx.mu.RUnlock()

	const k1, b = 1.2, 0.75
	n := float64(len(idx.chunks))
	hits := make([]Chunk, 0, k)
	for _, c := range idx.chunks {
		score := 0.0
		for _, wt := range weighted {
			f := float64(c.tf[wt.tok])
			if f == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(idx.df[wt.tok])+0.5)/(float64(idx.df[wt.tok])+0.5))
			denom := f + k1*(1-b+b*float64(c.len)/math.Max(idx.avgLen, 1))
			score += wt.w * idf * f * (k1 + 1) / denom
		}
		if score <= 0 {
			continue
		}
		hits = append(hits, Chunk{
			Doc: c.doc, Index: c.index, Title: c.title,
			Text: snippet(c.text, tokens, 320), Score: score,
		})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}

// Documents 语料文档概要（按名称排序），供知识库面板与引用溯源使用。
func (idx *Index) Documents() []Document {
	if idx == nil {
		return nil
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	type acc struct {
		title  string
		chunks int
		chars  int
	}
	m := map[string]*acc{}
	var order []string
	for _, c := range idx.chunks {
		a, ok := m[c.doc]
		if !ok {
			a = &acc{title: c.title}
			m[c.doc] = a
			order = append(order, c.doc)
		}
		a.chunks++
		a.chars += len([]rune(c.text))
	}
	sort.Strings(order)
	out := make([]Document, 0, len(order))
	for _, d := range order {
		out = append(out, Document{Doc: d, Title: m[d].title, Chunks: m[d].chunks, Chars: m[d].chars})
	}
	return out
}

// ChunkAt 取某文档第 index 块全文；不存在返回 false（接口层回 404，不编造内容）。
func (idx *Index) ChunkAt(doc string, index int) (Chunk, bool) {
	if idx == nil || doc == "" || index < 0 {
		return Chunk{}, false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	for _, c := range idx.chunks {
		if c.doc == doc && c.index == index {
			return Chunk{Doc: c.doc, Index: c.index, Title: c.title, Text: c.text}, true
		}
	}
	return Chunk{}, false
}

// ---------- 查询扩展 ----------

// 运维口语与产品名经常一词两形；只做小表映射，不做语义推断。
// 扩展词以 0.5 权重参与打分：能补召回，但不会盖过用户原词。
var synonyms = map[string][]string{
	"k8s": {"kubernetes"}, "kubernetes": {"k8s"},
	"部署": {"安装", "deploy"}, "安装": {"部署", "install"},
	"备份": {"backup"}, "恢复": {"restore", "recovery"},
	"日志": {"log", "logs"}, "仓库": {"repository", "repo"},
	"主机": {"host", "server", "node"}, "节点": {"node"},
	"集群": {"cluster"}, "监控": {"monitor", "metrics"},
	"诊断": {"diagnose", "diag"}, "镜像": {"image"},
	"配置": {"config", "configuration"}, "端口": {"port"},
	"证书": {"cert", "certificate", "tls"}, "权限": {"permission", "rbac"},
	"调度": {"schedule", "cron"}, "存储": {"storage", "volume"},
	"网络": {"network", "cni"}, "升级": {"upgrade"},
}

type weightedToken struct {
	tok string
	w   float64
}

// expandQuery 原词权重 1，同义词权重 0.5；去重并按 3 倍上限截断，
// 避免长问句把打分表撑爆（单次查询仍是毫秒级）。
func expandQuery(tokens []string) []weightedToken {
	seen := make(map[string]bool, len(tokens)*3)
	out := make([]weightedToken, 0, len(tokens)*2)
	for _, t := range tokens {
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, weightedToken{tok: t, w: 1})
	}
	for _, t := range tokens {
		for _, alt := range synonyms[t] {
			alt = strings.ToLower(alt)
			if seen[alt] {
				continue
			}
			seen[alt] = true
			out = append(out, weightedToken{tok: alt, w: 0.5})
		}
	}
	if limit := len(tokens) * 3; len(out) > limit {
		out = out[:limit]
	}
	return out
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

// Tokenize 导出分词口径（中文二元词、英文/数字整词），供案例检索等
// 外部消费方与本包索引共用同一套词表——查询与建索引同口径才可比对。
func Tokenize(text string) []string { return tokenize(text) }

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
