package rag

import (
	"os"
	"path/filepath"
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

func TestChunkIndexIsStableAndRetrievable(t *testing.T) {
	idx := BuildFromDocs(map[string]string{
		"long.md": "# 集群备份\n\n" + strings.Repeat("备份步骤：先停写入，再导出快照。\n", 120),
	})
	hits := idx.Search("备份步骤", 2)
	if len(hits) == 0 {
		t.Fatal("expected hits")
	}
	first := hits[0]
	if first.Doc != "long.md" || first.Index < 0 {
		t.Fatalf("bad hit: %+v", first)
	}
	chunk, ok := idx.ChunkAt(first.Doc, first.Index)
	if !ok {
		t.Fatalf("ChunkAt(%s,%d) not found", first.Doc, first.Index)
	}
	if chunk.Text == "" || !strings.Contains(chunk.Text, "备份步骤") {
		t.Fatalf("chunk text=%q", chunk.Text)
	}
	if _, ok := idx.ChunkAt(first.Doc, 999); ok {
		t.Fatal("missing chunk must return false")
	}
	docs := idx.Documents()
	if len(docs) != 1 || docs[0].Doc != "long.md" || docs[0].Chunks < 2 {
		t.Fatalf("documents=%+v", docs)
	}
}

func TestTitleWeightAndSynonymRecall(t *testing.T) {
	// 正文只出现 kubernetes，标题/文件名只出现 k8s：两者都要能召回。
	idx := BuildFromDocs(map[string]string{
		"k8s-ops.md": "# k8s 运维手册\n\n" + strings.Repeat("节点排水前先驱逐工作负载。\n", 30),
		"other.md":   "# 无关文档\n\n" + strings.Repeat("这是与主题无关的占位内容。\n", 30),
	})
	hits := idx.Search("kubernetes", 2)
	if len(hits) == 0 || hits[0].Doc != "k8s-ops.md" {
		t.Fatalf("title weight failed: %+v", hits)
	}
	// 同义词表：部署 → 安装/deploy，使用"部署"应召回标题为"安装"的文档。
	idx2 := BuildFromDocs(map[string]string{
		"install.md": "# 安装 manage 套件\n\n" + strings.Repeat("按顺序执行安装脚本。\n", 20),
		"x.md":       "# 其他\n\n" + strings.Repeat("无关内容说明。\n", 20),
	})
	hits2 := idx2.Search("怎么部署", 2)
	if len(hits2) == 0 || hits2[0].Doc != "install.md" {
		t.Fatalf("synonym recall failed: %+v", hits2)
	}
}

func TestIndexSkipsConfigMapSymlinkDirs(t *testing.T) {
	root := t.TempDir()
	// 模拟 ConfigMap 原子挂载：..2026_xx 真实目录 + ..data 符号链 + 顶层符号链接。
	real := filepath.Join(root, "..2026_12_10")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	body := "# 备份\n\n先停写再导出快照。"
	if err := os.WriteFile(filepath.Join(real, "backup.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Symlink("..2026_12_10", filepath.Join(root, "..data")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := os.Symlink(filepath.Join("..data", "backup.md"), filepath.Join(root, "backup.md")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	idx, err := NewIndex(root)
	if err != nil {
		t.Fatalf("index: %v", err)
	}
	docs := idx.Documents()
	if len(docs) != 1 || docs[0].Doc != "backup.md" {
		t.Fatalf("expected single clean doc, got %+v", docs)
	}
	if strings.Contains(docs[0].Doc, "..") {
		t.Fatalf("doc path leaked configmap temp dir: %q", docs[0].Doc)
	}
}
