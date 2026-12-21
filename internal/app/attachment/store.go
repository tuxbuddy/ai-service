// Package attachment 聊天附件：原始文件落磁盘、元数据与解析文本落库。
//
// 解析策略：能在服务端可靠读出文字的格式就直接读——纯文本/日志/配置、
// Office Open XML（docx/xlsx/pptx，本质是 zip + xml）、ZIP 归档（列清单）、
// PDF（尽力解压内容流并尝试 ToUnicode 映射）。
// 图片不做 OCR：只保存并在前端标注"仅引用文件名"，避免把服务端拖进不可测的黑盒。
package attachment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oekit/authx/uidgen"
	"github.com/oekit/gormx"
	"github.com/oekit/pkg/stringx"
	"gorm.io/gorm"

	"github.com/tuxbuddy/ai-service/internal/repo/db"
	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
)

// 上限：单文件 10MB、单附件可注入模型的文本 256KB。
const (
	MaxFileBytes = 10 << 20
	MaxTextBytes = 256 << 10
)

// 文本类扩展名：日志与配置优先，其余按 text/* 判定。
var textExts = map[string]bool{
	".log": true, ".txt": true, ".md": true, ".yaml": true, ".yml": true,
	".json": true, ".toml": true, ".ini": true, ".conf": true, ".cfg": true,
	".sh": true, ".bash": true, ".py": true, ".go": true, ".java": true,
	".js": true, ".ts": true, ".sql": true, ".csv": true, ".properties": true,
	".xml": true, ".html": true, ".service": true, ".env": true, ".rst": true,
}

// File 附件领域视图。
type File struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Name      string    `json:"name"`
	MIME      string    `json:"mime"`
	Kind      string    `json:"kind"`
	Path      string    `json:"-"`
	Size      int64     `json:"size"`
	Text      string    `json:"-"`
	CreatedAt time.Time `json:"created_at"`
}

// Store 附件仓储。
type Store struct {
	db  *gorm.DB
	dir string
}

// NewStore 构造仓储并确保目录存在。
func NewStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(os.TempDir(), "tuxbuddy-ai-attachments")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, errors.New("create attachment dir: " + err.Error())
	}
	return &Store{db: db.GetDB(), dir: dir}, nil
}

// Dir 附件根目录（健康检查/审计用）。
func (s *Store) Dir() string { return s.dir }

// Save 校验、解析、落盘并落库。
func (s *Store) Save(ctx context.Context, userID, name, mime string, data []byte) (*File, error) {
	if len(data) == 0 {
		return nil, errors.New("empty file")
	}
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("file too large: %d bytes (max %d)", len(data), MaxFileBytes)
	}
	name = sanitizeName(name)
	if mime == "" {
		mime = "application/octet-stream"
	}
	kind, text := ExtractText(name, mime, data)
	f := &File{
		ID: "att_" + uidgen.UUIDWithHyphen(), UserID: userID, Name: name, MIME: mime,
		Kind: kind, Size: int64(len(data)), Text: text,
	}
	f.Path = filepath.Join(s.dir, f.ID+filepath.Ext(name))
	if err := os.WriteFile(f.Path, data, 0o640); err != nil {
		return nil, errors.New("write attachment: " + err.Error())
	}
	row := &model.V2AIAttachment{
		ID: f.ID, UserID: f.UserID, Name: f.Name, MIME: f.MIME, Kind: f.Kind,
		Path: f.Path, Size: f.Size, Text: f.Text,
	}
	if err := s.db.WithContext(ctx).Create(row).Error; err != nil {
		_ = os.Remove(f.Path)
		return nil, err
	}
	f.CreatedAt = row.CreatedAt
	return f, nil
}

// Get 按用户取附件（越权视为不存在）。
func (s *Store) Get(ctx context.Context, id, userID string) (*File, error) {
	var row model.V2AIAttachment
	q := s.db.WithContext(ctx).Where("id = ?", id)
	if userID != "" {
		q = q.Where("user_id = ?", userID)
	}
	if err := q.First(&row).Error; err != nil {
		return nil, err
	}
	return &File{ID: row.ID, UserID: row.UserID, Name: row.Name, MIME: row.MIME,
		Kind: row.Kind, Path: row.Path, Size: row.Size, Text: row.Text,
		CreatedAt: row.CreatedAt}, nil
}

// List 用户最近的附件。
func (s *Store) List(ctx context.Context, userID string, limit int) ([]*File, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := s.db.WithContext(ctx).Model(&model.V2AIAttachment{}).Order("created_at DESC").Limit(limit)
	if userID != "" {
		q = q.Where("user_id = ?", userID)
	}
	var rows []model.V2AIAttachment
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*File, 0, len(rows))
	for _, row := range rows {
		out = append(out, &File{ID: row.ID, UserID: row.UserID, Name: row.Name, MIME: row.MIME,
			Kind: row.Kind, Path: row.Path, Size: row.Size, CreatedAt: row.CreatedAt})
	}
	return out, nil
}

// Delete 删除元数据与磁盘文件（不存在不报错）。
func (s *Store) Delete(ctx context.Context, id, userID string) error {
	f, err := s.Get(ctx, id, userID)
	if err != nil {
		if gormx.IsNotFound(err) {
			return nil
		}
		return err
	}
	if err := s.db.WithContext(ctx).Where("id = ?", id).Delete(&model.V2AIAttachment{}).Error; err != nil {
		return err
	}
	_ = os.Remove(f.Path)
	return nil
}

// ExtractText 判定类别并提取文本。
//
// kind 取值：text / image / pdf / docx / xlsx / pptx / archive / binary。
// 解析失败的富文本格式仍返回自身 kind（text 为空），由前端提示"未能提取正文"，
// 而不是谎称已解析。
func ExtractText(name, mime string, data []byte) (kind, text string) {
	lower := strings.ToLower(name)
	if strings.HasPrefix(strings.ToLower(mime), "image/") {
		return "image", ""
	}
	switch strings.ToLower(filepath.Ext(lower)) {
	case ".docx":
		return "docx", clipText(docxText(data))
	case ".xlsx":
		return "xlsx", clipText(xlsxText(data))
	case ".pptx":
		return "pptx", clipText(pptxText(data))
	case ".pdf":
		return "pdf", clipText(pdfText(data))
	case ".zip":
		return "archive", clipText(zipListing(data))
	}
	if !looksText(lower, mime, data) {
		return "binary", ""
	}
	if len(data) > MaxTextBytes {
		cut, _ := stringx.TruncBytes(string(data), MaxTextBytes)
		data = []byte(cut)
	}
	if !utf8.Valid(data) {
		return "binary", ""
	}
	return "text", string(data)
}

func looksText(name, mime string, data []byte) bool {
	if strings.HasPrefix(strings.ToLower(mime), "text/") {
		return true
	}
	base := filepath.Base(name)
	if base == "Dockerfile" || base == "Makefile" || strings.HasPrefix(base, ".env") {
		return true
	}
	if textExts[filepath.Ext(name)] {
		return true
	}
	// 无扩展名/未知 MIME：前 4KB 无 NUL 且全文 UTF-8 可解码即按文本处理。
	// UTF-8 校验必须用全文：只在 4096 字节处切 probe 会把跨边界的多字节
	// 字符截成半截，合法中文文本会被误判为 binary。
	probe := data
	if len(probe) > 4096 {
		probe = probe[:4096]
	}
	if bytes.IndexByte(probe, 0) >= 0 {
		return false
	}
	return utf8.Valid(data)
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "attachment.txt"
	}
	if r := []rune(name); len(r) > 120 {
		name = string(r[:120])
	}
	return name
}
