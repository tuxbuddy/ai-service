package rag

import (
	"fmt"
	"math"
	"sort"

	"github.com/oekit/pkg/stringx"
)

// 向量检索：语料块由 embedding 模型转成向量后常驻内存（几十块量级），
// 查询时与 BM25 做 RRF 融合。embedding 不可用时调用方退回纯 BM25。

// Texts 返回建向量用的文本（标题 + 正文），顺序与 chunks 一致。
func (idx *Index) Texts() []string {
	if idx == nil {
		return nil
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make([]string, len(idx.chunks))
	for i, c := range idx.chunks {
		out[i] = c.title + "\n" + c.text
	}
	return out
}

// SetVectors 写入与 chunks 一一对应的向量；长度不符直接拒绝（避免错位召回）。
func (idx *Index) SetVectors(vecs [][]float32) error {
	if idx == nil {
		return fmt.Errorf("nil index")
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if len(vecs) != len(idx.chunks) {
		return fmt.Errorf("vector count %d != chunk count %d", len(vecs), len(idx.chunks))
	}
	if len(vecs) > 0 && len(vecs[0]) == 0 {
		return fmt.Errorf("empty vector dimension")
	}
	norms := make([]float32, len(vecs))
	for i, v := range vecs {
		var sum float64
		for _, x := range v {
			sum += float64(x) * float64(x)
		}
		norms[i] = float32(math.Sqrt(sum))
	}
	idx.vectors = vecs
	idx.norms = norms
	return nil
}

// HasVectors 是否已建好向量（健康检查与降级判断）。
func (idx *Index) HasVectors() bool {
	if idx == nil {
		return false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.vectors) > 0 && len(idx.vectors) == len(idx.chunks)
}

// VectorCount 已建向量的块数。
func (idx *Index) VectorCount() int {
	if idx == nil {
		return 0
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.vectors)
}

// VectorSearch 余弦相似度取前 k。查询向量维度不符时返回 nil（调用方降级）。
func (idx *Index) VectorSearch(query []float32, k int) []Chunk {
	if idx == nil || k <= 0 || len(query) == 0 {
		return nil
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if len(idx.vectors) == 0 || len(idx.vectors) != len(idx.chunks) {
		return nil
	}
	if len(idx.vectors[0]) != len(query) {
		return nil
	}
	var qnorm float64
	for _, x := range query {
		qnorm += float64(x) * float64(x)
	}
	qnorm = math.Sqrt(qnorm)
	if qnorm == 0 {
		return nil
	}
	type scored struct {
		i     int
		score float64
	}
	all := make([]scored, 0, len(idx.vectors))
	for i, v := range idx.vectors {
		if idx.norms[i] == 0 {
			continue
		}
		var dot float64
		for j, x := range v {
			dot += float64(x) * float64(query[j])
		}
		all = append(all, scored{i: i, score: dot / (float64(idx.norms[i]) * qnorm)})
	}
	sort.SliceStable(all, func(a, b int) bool { return all[a].score > all[b].score })
	if len(all) > k {
		all = all[:k]
	}
	out := make([]Chunk, 0, len(all))
	for _, s := range all {
		c := idx.chunks[s.i]
		out = append(out, Chunk{
			Doc: c.doc, Index: c.index, Title: c.title,
			Text: clipRunes(c.text, 320), Score: s.score,
		})
	}
	return out
}

// SearchHybrid BM25 与向量两路排名做 RRF（k=60）融合。
// 只在一路命中时也能给出结果；两路都空返回 nil。
func (idx *Index) SearchHybrid(query string, qvec []float32, k int) []Chunk {
	if idx == nil || k <= 0 {
		return nil
	}
	bm := idx.Search(query, k*3)
	vs := idx.VectorSearch(qvec, k*3)
	if len(bm) == 0 && len(vs) == 0 {
		return nil
	}
	type entry struct {
		chunk Chunk
		score float64
	}
	merged := make(map[string]*entry, len(bm)+len(vs))
	key := func(c Chunk) string { return fmt.Sprintf("%s#%d", c.Doc, c.Index) }
	const kRRF = 60.0
	for rank, c := range bm {
		e := &entry{chunk: c}
		e.score += 1 / (kRRF + float64(rank+1))
		merged[key(c)] = e
	}
	for rank, c := range vs {
		kk := key(c)
		e, ok := merged[kk]
		if !ok {
			e = &entry{chunk: c}
			merged[kk] = e
		}
		e.score += 1 / (kRRF + float64(rank+1))
	}
	out := make([]Chunk, 0, len(merged))
	for _, e := range merged {
		c := e.chunk
		c.Score = e.score
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > k {
		out = out[:k]
	}
	return out
}

func clipRunes(s string, n int) string {
	if out, truncated := stringx.TruncRunes(s, n); truncated {
		return out + "…"
	}
	return s
}
