package chat

import (
	"context"
	"errors"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/rag"
)

type fakeEmbedder struct {
	vec []float32
	err error
}

func (f fakeEmbedder) Enabled() bool { return true }

func (f fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = f.vec
	}
	return out, nil
}

func TestRetrieveMergesVectorRoute(t *testing.T) {
	idx := rag.BuildFromDocs(map[string]string{
		"disk.md": "# 磁盘告警\n磁盘使用率超过 90% 时先看 /var/log。",
		"bak.md":  "# 备份恢复\n先停写，再导出快照。",
	})
	// chunks 顺序按文档名：bak.md 在前、disk.md 在后。
	if err := idx.SetVectors([][]float32{{1, 0}, {0, 1}}); err != nil {
		t.Fatalf("set vectors: %v", err)
	}
	svc := &Service{rag: idx, embedder: fakeEmbedder{vec: []float32{1, 0}}}
	hits, block := svc.retrieve(context.Background(), true, "磁盘")
	if len(hits) == 0 || block == "" {
		t.Fatalf("expected retrieval output")
	}
	// disk.md 同时被 BM25 与向量命中，RRF 分数更高是正常的；
	// 这里只验证"向量这一路确实参与了"——只靠 BM25 拿不到 bak.md。
	found := false
	for _, h := range hits {
		if h.Doc == "bak.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("vector route missing from merged hits: %+v", hits)
	}
}

func TestRetrieveFallsBackToBM25WhenEmbeddingFails(t *testing.T) {
	idx := rag.BuildFromDocs(map[string]string{
		"disk.md": "# 磁盘告警\n磁盘使用率超过 90% 时先看 /var/log。",
	})
	if err := idx.SetVectors([][]float32{{1, 0}}); err != nil {
		t.Fatalf("set vectors: %v", err)
	}
	svc := &Service{rag: idx, embedder: fakeEmbedder{err: errors.New("upstream 500")}}
	hits, block := svc.retrieve(context.Background(), true, "磁盘")
	if len(hits) == 0 || block == "" {
		t.Fatalf("bm25 fallback lost results")
	}
	if hits[0].Doc != "disk.md" {
		t.Fatalf("unexpected fallback hit: %+v", hits)
	}
}
