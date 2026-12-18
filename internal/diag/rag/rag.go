package rag

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// Indexer 轻量 RAG：SQLite FTS5 全文检索（对标原 rag 的「检索」能力，无向量库依赖）。
type Indexer struct {
	db *sql.DB
}

func NewIndexer(db *sql.DB) (*Indexer, error) {
	i := &Indexer{db: db}
	if err := i.migrate(); err != nil {
		return nil, err
	}
	return i, nil
}

func (i *Indexer) migrate() error {
	_, err := i.db.Exec(`CREATE VIRTUAL TABLE IF NOT EXISTS corpus_fts USING fts5(
		source_type UNINDEXED,
		source_id UNINDEXED,
		title,
		content,
		tokenize = 'porter unicode61'
	);`)
	return err
}

// IndexDiagnosticOutput 将已完成诊断的输出写入语料库，便于后续「按现象搜历史输出」。
func (i *Indexer) IndexDiagnosticOutput(t *model.Task) error {
	if t == nil {
		return nil
	}
	title := fmt.Sprintf("diag hosts=%d %s", len(t.Targets), t.PresetID)
	if len(t.Targets) == 0 {
		title = fmt.Sprintf("diag %s %s", t.IP, t.PresetID)
	}
	if strings.TrimSpace(t.Title) != "" {
		title = fmt.Sprintf("%s | %s", title, t.Title)
	}
	if len(t.Command) > 0 {
		if cmd, truncated := stringx.TruncBytes(t.Command, 200); len(t.Command) < 200 {
			title = title + " | " + cmd
		} else if truncated {
			title = title + " | " + cmd + "..."
		}
	}
	body := t.Output
	if b, truncated := stringx.TruncBytes(body, 512*1024); truncated {
		body = b + "\n... (truncated)"
	}
	_, err := i.db.Exec(`DELETE FROM corpus_fts WHERE source_type = 'diag' AND source_id = ?`, t.ID)
	if err != nil {
		return err
	}
	_, err = i.db.Exec(`INSERT INTO corpus_fts (source_type, source_id, title, content) VALUES ('diag', ?, ?, ?)`,
		t.ID, title, body)
	return err
}

// IndexPath 递归索引目录下 .md/.txt/.log（单文件上限 maxBytes）。
func (i *Indexer) IndexPath(root string, maxBytes int64) (int, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	root = filepath.Clean(root)
	var n int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".md" && ext != ".txt" && ext != ".log" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxBytes {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		text := string(raw)
		title := path
		_, err = i.db.Exec(`DELETE FROM corpus_fts WHERE source_type = 'file' AND source_id = ?`, path)
		if err != nil {
			return err
		}
		_, err = i.db.Exec(`INSERT INTO corpus_fts (source_type, source_id, title, content) VALUES ('file', ?, ?, ?)`,
			path, title, text)
		if err != nil {
			return err
		}
		n++
		return nil
	})
	return n, err
}

type Hit struct {
	SourceType string `json:"source_type"`
	SourceID   string `json:"source_id"`
	Title      string `json:"title"`
	Snippet    string `json:"snippet"`
}

// Search 使用 FTS5 MATCH；查询词经白名单化后 AND 组合。
func (i *Indexer) Search(query string, limit int) ([]Hit, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	match := buildFTSMatch(query)
	if match == "" {
		return nil, nil
	}
	// snippet(corpus_fts, 3, '<mark>', '</mark>', '…', 48) — 第 4 列是 content
	q := `SELECT source_type, source_id, title,
		snippet(corpus_fts, 3, '<mark>', '</mark>', '…', 48) AS snip
		FROM corpus_fts WHERE corpus_fts MATCH ? ORDER BY rowid DESC LIMIT ?`
	rows, err := i.db.Query(q, match, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var h Hit
		if err := rows.Scan(&h.SourceType, &h.SourceID, &h.Title, &h.Snippet); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func buildFTSMatch(user string) string {
	var parts []string
	for _, tok := range strings.Fields(user) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if !isSafeToken(tok) {
			continue
		}
		esc := strings.ReplaceAll(tok, `"`, `""`)
		parts = append(parts, fmt.Sprintf(`(title:"%s" OR content:"%s")`, esc, esc))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " AND ")
}

func isSafeToken(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}
