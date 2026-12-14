package db

import "github.com/tuxbuddy/ai-service/internal/repo/db/model"

// AutoMigrate 建表 / 增量迁移。新增领域时在此追加模型。
func AutoMigrate() error {
	return DB.AutoMigrate(
		&model.V2Session{},
		&model.V2SessionMessage{},
		&model.ChatSession{},
		&model.UserPreference{},
		&model.AgentLog{},
		&model.AgentMemory{},
		&model.V2AIAttachment{},
		&model.IncidentCase{},
		&model.AgentProfile{},
	)
}
