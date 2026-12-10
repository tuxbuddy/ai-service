package rag

import (
	"strings"
	"testing"
)

func TestSetVectorsRejectsMismatch(t *testing.T) {
	idx := BuildFromDocs(map[string]string{"a.md": "# A\n内容甲"})
	if err := idx.SetVectors([][]float32{{1, 0}, {0, 1}}); err == nil {
		t.Fatal("expected mismatch error")
	}
	if idx.HasVectors() {
		t.Fatal("failed SetVectors must not mark vectors ready")
	}
}

func TestVectorSearchRanksByCosine(t *testing.T) {
	idx := BuildFromDocs(map[string]string{
		"a.md": "# 磁盘告警\n磁盘使用率超过 90% 时先看 /var/log。",
		"b.md": "# 备份恢复\n先停写，再导出快照。",
	})
	if err := idx.SetVectors([][]float32{{1, 0}, {0, 1}}); err != nil {
		t.Fatalf("set vectors: %v", err)
	}
	hits := idx.VectorSearch([]float32{0.1, 1}, 2)
	if len(hits) != 2 || hits[0].Doc != "b.md" {
		t.Fatalf("unexpected order: %+v", hits)
	}
	// 维度不符时降级为空
	if got := idx.VectorSearch([]float32{1, 0, 0}, 2); got != nil {
		t.Fatalf("dimension mismatch must return nil, got %+v", got)
	}
}

func TestSearchHybridMergesBothRoutes(t *testing.T) {
	idx := BuildFromDocs(map[string]string{
		"disk.md": "# 磁盘告警\n磁盘使用率超过 90% 时先看 /var/log。",
		"bak.md":  "# 备份恢复\n先停写，再导出快照。",
	})
	// 向量只亲近 bak.md；BM25 只命中 disk.md。
	if err := idx.SetVectors([][]float32{{0, 1}, {1, 0}}); err != nil {
		t.Fatalf("set vectors: %v", err)
	}
	bm := idx.Search("磁盘", 2)
	if len(bm) == 0 || bm[0].Doc != "disk.md" {
		t.Fatalf("bm25 baseline unexpected: %+v", bm)
	}
	hits := idx.SearchHybrid("磁盘", []float32{0, 1}, 2)
	if len(hits) != 2 {
		t.Fatalf("hybrid should keep both routes, got %+v", hits)
	}
	docs := []string{hits[0].Doc, hits[1].Doc}
	joined := strings.Join(docs, ",")
	if !strings.Contains(joined, "disk.md") || !strings.Contains(joined, "bak.md") {
		t.Fatalf("hybrid lost a route: %s", joined)
	}
}

func TestSearchHybridWithoutVectorsFallsBack(t *testing.T) {
	idx := BuildFromDocs(map[string]string{"a.md": "# 磁盘\n磁盘告警"})
	hits := idx.SearchHybrid("磁盘", nil, 2)
	if len(hits) == 0 || hits[0].Doc != "a.md" {
		t.Fatalf("bm25-only hybrid broken: %+v", hits)
	}
}
