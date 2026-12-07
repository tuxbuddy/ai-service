// Package memory 机器记忆仓储：agent_memory（用户级长期记忆，LLM 工具可读写）。
package memory

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/tuxai-service/internal/repo/db"
	"github.com/tuxbuddy/tuxai-service/internal/repo/db/model"
)

// Entry 记忆条目领域视图。
type Entry struct {
	ID        int64
	UserID    string
	MachineIP string
	Title     string
	Content   string
	Tags      []string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Store 记忆仓储。
type Store struct {
	db *gorm.DB
}

// NewStore 构造（需在 db.Init 之后）。
func NewStore() *Store { return &Store{db: db.GetDB()} }

func entryToModel(e *Entry) *model.AgentMemory {
	raw, _ := json.Marshal(e.Tags)
	return &model.AgentMemory{
		ID:        e.ID,
		UserID:    e.UserID,
		MachineIP: e.MachineIP,
		Title:     e.Title,
		Content:   e.Content,
		Tags:      string(raw),
	}
}

func entryFromModel(m *model.AgentMemory) *Entry {
	var tags []string
	_ = json.Unmarshal([]byte(m.Tags), &tags)
	return &Entry{
		ID: m.ID, UserID: m.UserID, MachineIP: m.MachineIP,
		Title: m.Title, Content: m.Content, Tags: tags,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
}

// Upsert 按 title 覆盖写（同用户同名即更新内容/标签）。
func (s *Store) Upsert(ctx context.Context, e *Entry) error {
	m := entryToModel(e)
	var existing model.AgentMemory
	err := s.db.WithContext(ctx).
		Where("user_id = ? AND title = ?", e.UserID, e.Title).
		First(&existing).Error
	if err == nil {
		m.ID = existing.ID
		return s.db.WithContext(ctx).Model(&existing).Updates(map[string]any{
			"content":    m.Content,
			"tags":       m.Tags,
			"machine_ip": m.MachineIP,
		}).Error
	}
	if err != gorm.ErrRecordNotFound {
		return err
	}
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		return err
	}
	e.ID = m.ID
	return nil
}

// Delete 按标题删除记忆；返回是否删除了记录。
func (s *Store) Delete(ctx context.Context, userID, title string) (bool, error) {
	res := s.db.WithContext(ctx).
		Where("user_id = ? AND title = ?", userID, title).
		Delete(&model.AgentMemory{})
	return res.RowsAffected > 0, res.Error
}

// List 列出用户全部记忆（updated_at 倒序）。
func (s *Store) List(ctx context.Context, userID string, limit int) ([]*Entry, error) {
	var rows []model.AgentMemory
	q := s.db.WithContext(ctx).Where("user_id = ?", userID).Order("updated_at DESC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Entry, 0, len(rows))
	for i := range rows {
		out = append(out, entryFromModel(&rows[i]))
	}
	return out, nil
}

// Search 关键词检索（LIKE title/content）。
func (s *Store) Search(ctx context.Context, userID, keyword string, limit int) ([]*Entry, error) {
	like := "%" + keyword + "%"
	var rows []model.AgentMemory
	if err := s.db.WithContext(ctx).
		Where("user_id = ? AND (title LIKE ? OR content LIKE ?)", userID, like, like).
		Order("updated_at DESC").Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Entry, 0, len(rows))
	for i := range rows {
		out = append(out, entryFromModel(&rows[i]))
	}
	return out, nil
}
