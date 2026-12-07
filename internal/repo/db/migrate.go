package db

import "github.com/tuxbuddy/tuxai-service/internal/repo/db/model"

// AutoMigrate 建表 / 增量迁移。新增领域时在此追加模型。
func AutoMigrate() error {
	return DB.AutoMigrate(
		&model.V2Session{},
		&model.V2SessionMessage{},
		&model.V2SessionInvolvedAgent{},
		&model.ChatSession{},
		&model.UserPreference{},
		&model.AgentLog{},
		&model.AgentMemory{},
	)
}
