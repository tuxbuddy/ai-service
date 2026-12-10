package rag

import (
	"strings"
	"testing"
)

func TestIndexSearch(t *testing.T) {
	idx := BuildFromDocs(map[string]string{
		"repo.md":  "# 软件仓库配置\n\n在控制台「软件仓库」中按 mirror_path 创建仓库，支持 baseos/appstream 两类。\n\n同步任务失败时检查上游源连通性。",
		"diag.md":  "# 磁盘告警排查\n\n磁盘使用率超过 90% 时，先看 /var/log 与 docker 目录，再清理旧镜像。",
		"empty.md": "   ",
	})
	if !idx.Enabled() {
		t.Fatal("index should be enabled")
	}
	hits := idx.Search("软件仓库怎么配置", 3)
	if len(hits) == 0 || hits[0].Doc != "repo.md" {
		t.Fatalf("unexpected hits: %+v", hits)
	}
	if !strings.Contains(hits[0].Text, "mirror_path") {
		t.Fatalf("snippet lost keyword: %q", hits[0].Text)
	}
	if hits[0].Title == "" {
		t.Fatal("title should not be empty")
	}
}

func TestIndexDisabledWithoutCorpus(t *testing.T) {
	idx, err := NewIndex("/path/does/not/exist")
	if err != nil {
		t.Fatalf("missing dir must not error: %v", err)
	}
	if idx.Enabled() {
		t.Fatal("empty index must be disabled")
	}
	if got := idx.Search("任意", 3); got != nil {
		t.Fatalf("disabled index must return nil, got %+v", got)
	}
}

func TestTokenizeChineseBigrams(t *testing.T) {
	toks := tokenize("磁盘告警 disk_usage 90%")
	joined := strings.Join(toks, ",")
	for _, want := range []string{"磁盘", "盘告", "告警", "disk_usage"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("token %q missing in %s", want, joined)
		}
	}
}

func TestSplitChunksOverlap(t *testing.T) {
	body := strings.Repeat("运维文档段落。", 300)
	chunks := splitChunks(body)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if n := len([]rune(c)); n > maxChunkRunes {
			t.Fatalf("chunk too long: %d", n)
		}
	}
}
