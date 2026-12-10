package chat

import (
	"context"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/rag"
)

func newRAGFixture() *rag.Index {
	return rag.BuildFromDocs(map[string]string{
		"disk.md": "# 磁盘告警\n\n使用率超过 90% 时清理 /var/log 与旧镜像。",
		"repo.md": "# 软件仓库\n\n按 mirror_path 创建仓库，同步失败先查上游源。",
	})
}

func TestRetrieveInjectsFencedBlock(t *testing.T) {
	svc := &Service{rag: newRAGFixture()}
	hits, block := svc.retrieve(context.Background(), true, "磁盘告警怎么处理")
	if len(hits) == 0 || hits[0].Doc != "disk.md" {
		t.Fatalf("unexpected hits: %+v", hits)
	}
	if !strings.Contains(block, "知识库检索结果") || !strings.Contains(block, "磁盘告警") {
		t.Fatalf("block missing content: %q", block)
	}
	if !strings.Contains(block, "标注来源") {
		t.Fatalf("block missing citation instruction: %q", block)
	}
}

func TestRetrieveDisabledOrEmpty(t *testing.T) {
	svc := &Service{rag: newRAGFixture()}
	if hits, block := svc.retrieve(context.Background(), false, "磁盘"); hits != nil || block != "" {
		t.Fatal("disabled retrieval must return nothing")
	}
	if hits, block := svc.retrieve(context.Background(), true, ""); hits != nil || block != "" {
		t.Fatal("empty query must return nothing")
	}
	empty := &Service{rag: rag.BuildFromDocs(nil)}
	if _, block := empty.retrieve(context.Background(), true, "磁盘"); block != "" {
		t.Fatal("empty corpus must return nothing")
	}
}

func TestToolCatalogIncludesBuiltin(t *testing.T) {
	svc, _ := newFixture(t, nil)
	catalog := svc.ToolCatalog()
	if len(catalog) == 0 {
		t.Fatal("catalog should list registered tools")
	}
	for _, item := range catalog {
		if item.Name == "" || item.Kind == "" {
			t.Fatalf("bad catalog item: %+v", item)
		}
	}
}
