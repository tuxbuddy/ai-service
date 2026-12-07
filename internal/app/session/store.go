// Package session 会话/消息持久化仓储：v2_sessions / v2_session_messages /
// v2_session_involved_agents。对齐上游 MysqlV2SessionRepository 的语义，
// 但以 GORM 实现，SQLite / MySQL / PostgreSQL 通用。
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/tuxai-service/internal/repo/db"
	"github.com/tuxbuddy/tuxai-service/internal/repo/db/model"
)

// ErrSessionNotFound 会话不存在。
var ErrSessionNotFound = errors.New("session not found")

// Session 领域视图（表模型 + 解析后的 JSON 字段）。
type Session struct {
	SessionID       string    `json:"session_id"`
	UserID          string    `json:"user_id"`
	UserFullName    string    `json:"user_full_name"`
	Summary         string    `json:"summary"`
	Status          int       `json:"status"`
	EnabledMCPTools []string  `json:"enabled_mcp_tools,omitempty"`
	CancelRequested bool      `json:"cancel_requested"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Message 领域视图。
type Message struct {
	ID             int64           `json:"id"`
	SessionID      string          `json:"session_id"`
	MessageID      string          `json:"message_id"`
	Role           string          `json:"role"`
	Content        string          `json:"content"`
	Reasoning      string          `json:"reasoning,omitempty"`
	Parts          json.RawMessage `json:"parts,omitempty"`
	ConfirmRequest json.RawMessage `json:"confirm_request,omitempty"`
	Extra          json.RawMessage `json:"extra,omitempty"`
	Timestamp      int64           `json:"timestamp"`
	Seq            int             `json:"seq"`
}

// InvolvedAgent 领域视图。
type InvolvedAgent struct {
	Name            string `json:"name"`
	Endpoint        string `json:"endpoint,omitempty"`
	AgentExternalID string `json:"agent_external_id,omitempty"`
}

// Store 会话仓储。
type Store struct {
	db *gorm.DB
}

// NewStore 构造仓储（依赖全局 DB，需在 db.Init 之后调用）。
func NewStore() *Store {
	return &Store{db: db.GetDB()}
}

func toModel(s *Session) *model.V2Session {
	raw, _ := json.Marshal(s.EnabledMCPTools)
	return &model.V2Session{
		SessionID:       s.SessionID,
		UserID:          s.UserID,
		UserFullName:    s.UserFullName,
		Summary:         s.Summary,
		Status:          s.Status,
		EnabledMCPTools: string(raw),
	}
}

func fromModel(m *model.V2Session) *Session {
	var tools []string
	_ = json.Unmarshal([]byte(m.EnabledMCPTools), &tools)
	return &Session{
		SessionID:       m.SessionID,
		UserID:          m.UserID,
		UserFullName:    m.UserFullName,
		Summary:         m.Summary,
		Status:          m.Status,
		EnabledMCPTools: tools,
		CancelRequested: m.CancelRequestedAt != nil,
		CreatedAt:       m.CreatedAt,
		UpdatedAt:       m.UpdatedAt,
	}
}

func msgToModel(m *Message) *model.V2SessionMessage {
	return &model.V2SessionMessage{
		MessageID:      m.MessageID,
		Role:           m.Role,
		Content:        m.Content,
		Reasoning:      m.Reasoning,
		Parts:          string(m.Parts),
		ConfirmRequest: string(m.ConfirmRequest),
		Extra:          string(m.Extra),
		Timestamp:      m.Timestamp,
	}
}

func msgFromModel(m *model.V2SessionMessage) *Message {
	return &Message{
		ID:             m.ID,
		SessionID:      m.Session,
		MessageID:      m.MessageID,
		Role:           m.Role,
		Content:        m.Content,
		Reasoning:      m.Reasoning,
		Parts:          json.RawMessage(m.Parts),
		ConfirmRequest: json.RawMessage(m.ConfirmRequest),
		Extra:          json.RawMessage(m.Extra),
		Timestamp:      m.Timestamp,
		Seq:            m.Seq,
	}
}

// CreateSession 新建会话；session_id 已存在时报冲突错误。
func (s *Store) CreateSession(ctx context.Context, sess *Session) error {
	m := toModel(sess)
	if err := s.db.WithContext(ctx).Create(m).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return fmt.Errorf("session %s already exists: %w", sess.SessionID, err)
		}
		return err
	}
	sess.CreatedAt, sess.UpdatedAt = m.CreatedAt, m.UpdatedAt
	return nil
}

// GetSession 按主键取会话；不存在返回 ErrSessionNotFound。
func (s *Store) GetSession(ctx context.Context, sessionID string) (*Session, error) {
	var m model.V2Session
	if err := s.db.WithContext(ctx).Where("session_id = ?", sessionID).First(&m).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrSessionNotFound
		}
		return nil, err
	}
	return fromModel(&m), nil
}

// ListSessions 按 updated_at 倒序分页；userID 为空 = 不限用户。
func (s *Store) ListSessions(ctx context.Context, userID string, limit, offset int) ([]*Session, error) {
	q := s.db.WithContext(ctx).Model(&model.V2Session{})
	if userID != "" {
		q = q.Where("user_id = ?", userID)
	}
	var rows []model.V2Session
	if err := q.Order("updated_at DESC").Limit(limit).Offset(offset).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Session, 0, len(rows))
	for i := range rows {
		out = append(out, fromModel(&rows[i]))
	}
	return out, nil
}

// SearchSessions 关键词检索：summary 或消息 content 命中（LIKE，跨方言通用）。
func (s *Store) SearchSessions(ctx context.Context, keyword string, limit int) ([]*Session, error) {
	like := "%" + keyword + "%"
	var rows []model.V2Session
	err := s.db.WithContext(ctx).
		Where("summary LIKE ? OR session_id IN (?)", like,
			s.db.Model(&model.V2SessionMessage{}).
				Select("session_id").Where("content LIKE ?", like)).
		Order("updated_at DESC").Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]*Session, 0, len(rows))
	for i := range rows {
		out = append(out, fromModel(&rows[i]))
	}
	return out, nil
}

// DeleteSession 删除会话及其消息 / involved agents（事务）。
func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("session_id = ?", sessionID).Delete(&model.V2SessionMessage{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", sessionID).Delete(&model.V2SessionInvolvedAgent{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", sessionID).Delete(&model.ChatSession{}).Error; err != nil {
			return err
		}
		return tx.Where("session_id = ?", sessionID).Delete(&model.V2Session{}).Error
	})
}

// ListMessages 按会话取全部消息（seq 升序）。
func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]*Message, error) {
	var rows []model.V2SessionMessage
	if err := s.db.WithContext(ctx).
		Where("session_id = ?", sessionID).
		Order("seq ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Message, 0, len(rows))
	for i := range rows {
		out = append(out, msgFromModel(&rows[i]))
	}
	return out, nil
}

// AppendMessages 事务内按会话分配单调 seq 并落库；返回带 ID/Seq 的消息。
// MySQL 下 MAX(seq) 行级 FOR UPDATE 串行化并发写入；SQLite 依赖单写者。
func (s *Store) AppendMessages(ctx context.Context, sessionID string, msgs []*Message) ([]*Message, error) {
	if len(msgs) == 0 {
		return nil, nil
	}
	mysql := s.db.Dialector.Name() == "mysql"
	out := make([]*Message, 0, len(msgs))
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		q := tx.Model(&model.V2SessionMessage{}).Where("session_id = ?", sessionID)
		if mysql {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var maxSeq int
		if err := q.Select("COALESCE(MAX(seq), -1)").Scan(&maxSeq).Error; err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for i, m := range msgs {
			row := msgToModel(m)
			row.Session = sessionID
			if row.Timestamp == 0 {
				row.Timestamp = now
			}
			row.Seq = maxSeq + 1 + i
			if err := tx.Create(row).Error; err != nil {
				return err
			}
			out = append(out, msgFromModel(row))
		}
		// 触碰会话 updated_at，驱动会话列表排序。
		return tx.Model(&model.V2Session{}).Where("session_id = ?", sessionID).
			Update("updated_at", time.Now()).Error
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateSummary 更新会话摘要。
func (s *Store) UpdateSummary(ctx context.Context, sessionID, summary string) error {
	return s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ?", sessionID).
		Updates(map[string]any{"summary": summary, "updated_at": time.Now()}).Error
}

// UpdateEnabledMCPTools 更新会话启用的 MCP 工具列表。
func (s *Store) UpdateEnabledMCPTools(ctx context.Context, sessionID string, tools []string) error {
	raw, _ := json.Marshal(tools)
	return s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ?", sessionID).
		Updates(map[string]any{"enabled_mcp_tools": string(raw), "updated_at": time.Now()}).Error
}

// SetCancelRequested 标记取消请求；幂等。
func (s *Store) SetCancelRequested(ctx context.Context, sessionID string, at time.Time) error {
	return s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ? AND cancel_requested_at IS NULL", sessionID).
		Update("cancel_requested_at", at).Error
}

// ClearCancelRequested 清除取消标记。
func (s *Store) ClearCancelRequested(ctx context.Context, sessionID string) error {
	return s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ?", sessionID).
		Update("cancel_requested_at", nil).Error
}

// AddInvolvedAgent 记录会话涉及的 Agent（幂等，UNIQUE(session_id,name)）。
// glebarez/sqlite 不会把唯一约束翻译为 gorm.ErrDuplicatedKey，因此先查后插，
// 插入冲突也按幂等成功处理。
func (s *Store) AddInvolvedAgent(ctx context.Context, sessionID string, agent InvolvedAgent) error {
	var count int64
	if err := s.db.WithContext(ctx).Model(&model.V2SessionInvolvedAgent{}).
		Where("session_id = ? AND name = ?", sessionID, agent.Name).
		Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	if err := s.db.WithContext(ctx).Create(&model.V2SessionInvolvedAgent{
		Session:         sessionID,
		Name:            agent.Name,
		Endpoint:        agent.Endpoint,
		AgentExternalID: agent.AgentExternalID,
	}).Error; err != nil && !errors.Is(err, gorm.ErrDuplicatedKey) {
		return err
	}
	return nil
}

// ListInvolvedAgents 列出会话涉及的 Agent。
func (s *Store) ListInvolvedAgents(ctx context.Context, sessionID string) ([]InvolvedAgent, error) {
	var rows []model.V2SessionInvolvedAgent
	if err := s.db.WithContext(ctx).
		Where("session_id = ?", sessionID).Order("id ASC").
		Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]InvolvedAgent, 0, len(rows))
	for _, r := range rows {
		out = append(out, InvolvedAgent{Name: r.Name, Endpoint: r.Endpoint, AgentExternalID: r.AgentExternalID})
	}
	return out, nil
}

// FindSessionIDByConfirmID 按确认请求 ID 反查会话（confirm_request JSON 内 LIKE）。
func (s *Store) FindSessionIDByConfirmID(ctx context.Context, confirmID string) (string, error) {
	var row model.V2SessionMessage
	err := s.db.WithContext(ctx).
		Where("confirm_request LIKE ?", "%"+confirmID+"%").
		Order("id DESC").First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", ErrSessionNotFound
		}
		return "", err
	}
	return row.Session, nil
}
