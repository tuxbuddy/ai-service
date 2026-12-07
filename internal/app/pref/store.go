// Package pref 用户偏好仓储：user_preferences。
package pref

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/tuxai-service/internal/repo/db"
	"github.com/tuxbuddy/tuxai-service/internal/repo/db/model"
)

// Store 用户偏好仓储。
type Store struct {
	db *gorm.DB
}

// NewStore 构造（需在 db.Init 之后）。
func NewStore() *Store { return &Store{db: db.GetDB()} }

// GetEnabledMCPTools 读取用户启用的 MCP 工具；无记录返回空列表。
func (s *Store) GetEnabledMCPTools(ctx context.Context, userID string) ([]string, error) {
	var row model.UserPreference
	err := s.db.WithContext(ctx).Where("user_id = ?", userID).First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return []string{}, nil
		}
		return nil, err
	}
	var tools []string
	_ = json.Unmarshal([]byte(row.EnabledMCPTools), &tools)
	return tools, nil
}

// SetEnabledMCPTools 写入用户启用的 MCP 工具（upsert）。
func (s *Store) SetEnabledMCPTools(ctx context.Context, userID string, tools []string) error {
	raw, _ := json.Marshal(tools)
	return s.db.WithContext(ctx).
		Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "user_id"}}, UpdateAll: true}).
		Create(&model.UserPreference{
			UserID:          userID,
			EnabledMCPTools: string(raw),
		}).Error
}

// EnsureSeed 兼容测试：确保表存在。
func (s *Store) EnsureSeed(ctx context.Context) error {
	return s.db.WithContext(ctx).AutoMigrate(&model.UserPreference{})
}

var _ = time.Now
