package profile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/tuxbuddy/ai-service/internal/repo/db"
	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
	"gorm.io/gorm"
)

// Store Profile 仓储（GORM 表 agent_profiles；AutoMigrate 增量建表）。
type Store struct {
	db *gorm.DB
}

// NewStore 构造（依赖全局 DB，需在 db.Init 之后调用——session.NewStore 同款）。
func NewStore() *Store {
	return &Store{db: db.GetDB()}
}

// Available 判存储是否已装配（bootstrap 降级/测试直造 Service 的兜底）。
func (s *Store) Available() bool { return s != nil && s.db != nil }

func toJSON(list []string) string {
	if len(list) == 0 {
		return ""
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return ""
	}
	return string(raw)
}

func fromJSON(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func toDomain(m *model.AgentProfile) *Profile {
	return &Profile{
		Name:               m.Name,
		DisplayName:        m.DisplayName,
		Description:        m.Description,
		SystemPrompt:       m.SystemPrompt,
		Skills:             fromJSON(m.Skills),
		ToolsetAllow:       fromJSON(m.ToolsetAllow),
		ToolsetDeny:        fromJSON(m.ToolsetDeny),
		Policy:             ProfilePolicy{Mode: m.PolicyMode, Allow: fromJSON(m.PolicyAllow), Deny: fromJSON(m.PolicyDeny)},
		Model:              m.Model,
		MaxToolHops:        m.MaxToolHops,
		MaxToolCalls:       m.MaxToolCalls,
		SessionDeadlineSec: m.SessionDeadlineSec,
		CreatedAt:          m.CreatedAt,
		UpdatedAt:          m.UpdatedAt,
	}
}

func fromDomain(p *Profile) *model.AgentProfile {
	return &model.AgentProfile{
		Name:               p.Name,
		DisplayName:        p.DisplayName,
		Description:        p.Description,
		SystemPrompt:       p.SystemPrompt,
		Skills:             toJSON(p.Skills),
		ToolsetAllow:       toJSON(p.ToolsetAllow),
		ToolsetDeny:        toJSON(p.ToolsetDeny),
		PolicyMode:         p.Policy.Mode,
		PolicyAllow:        toJSON(p.Policy.Allow),
		PolicyDeny:         toJSON(p.Policy.Deny),
		Model:              p.Model,
		MaxToolHops:        p.MaxToolHops,
		MaxToolCalls:       p.MaxToolCalls,
		SessionDeadlineSec: p.SessionDeadlineSec,
	}
}

// List 全量 Profile（按 name 稳定排序——选择器与审计面顺序确定）。
func (s *Store) List(ctx context.Context) ([]Profile, error) {
	if !s.Available() {
		return nil, ErrUnavailable
	}
	var rows []model.AgentProfile
	if err := s.db.WithContext(ctx).Order("name ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(rows))
	for i := range rows {
		out = append(out, *toDomain(&rows[i]))
	}
	return out, nil
}

// Get 按名取 Profile；不存在返回 ErrNotFound。
func (s *Store) Get(ctx context.Context, name string) (*Profile, error) {
	if !s.Available() {
		return nil, ErrUnavailable
	}
	var row model.AgentProfile
	err := s.db.WithContext(ctx).Where("name = ?", name).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return toDomain(&row), nil
}

// Create 新建（名校验 + 查重）。
func (s *Store) Create(ctx context.Context, p *Profile) error {
	if !s.Available() {
		return ErrUnavailable
	}
	if err := p.Validate(); err != nil {
		return err
	}
	m := fromDomain(p)
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		if isDuplicate(err) {
			return ErrDuplicate
		}
		return err
	}
	created, err := s.Get(ctx, m.Name)
	if err == nil {
		*p = *created
	}
	return nil
}

// Update 更新（按名定位；不存在返回 ErrNotFound）。
func (s *Store) Update(ctx context.Context, p *Profile) error {
	if !s.Available() {
		return ErrUnavailable
	}
	if err := p.Validate(); err != nil {
		return err
	}
	res := s.db.WithContext(ctx).Model(&model.AgentProfile{}).
		Where("name = ?", p.Name).Updates(fromDomain(p))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete 删除（不存在返回 ErrNotFound）。
func (s *Store) Delete(ctx context.Context, name string) error {
	if !s.Available() {
		return ErrUnavailable
	}
	res := s.db.WithContext(ctx).Where("name = ?", name).Delete(&model.AgentProfile{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// isDuplicate 唯一键冲突判（方言差异：sqlite/mysql/pg 的重复键文案不同，
// 统一按 gorm.ErrDuplicatedKey 兜底 + 文本包含兜底）。
func isDuplicate(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "Duplicate entry")
}
