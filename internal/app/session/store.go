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

	"github.com/tuxbuddy/ai-service/internal/repo/db"
	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
)

// ErrSessionNotFound 会话不存在。
var ErrSessionNotFound = errors.New("session not found")

// Session 领域视图（表模型 + 解析后的 JSON 字段）。
type Session struct {
	SessionID       string     `json:"session_id"`
	UserID          string     `json:"user_id"`
	UserFullName    string     `json:"user_full_name"`
	Title           string     `json:"title"`
	Summary         string     `json:"summary"`
	Status          int        `json:"status"`
	EnabledMCPTools []string   `json:"enabled_mcp_tools,omitempty"`
	Pinned          bool       `json:"pinned"`
	PinnedAt        *time.Time `json:"pinned_at,omitempty"`
	CancelRequested bool       `json:"cancel_requested"`
	// ProfileName 绑定的 Agent Profile（issue #4；空 = 缺省行为——
	// 工具集/技能/策略/预算全部沿用服务配置）。
	ProfileName string    `json:"profile_name,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Message 领域视图。
//
// 工具元数据（issue #13）：role=tool 消息的 name / duration_ms / arg_bytes /
// result_bytes / error_class 与 tool_call_id 同住在 Extra JSON 里落库（不加
// 列、不动表结构），读取面在 msgFromModel 里拍平到顶层字段——detail 接口
// 原样返回，排查「哪个工具最慢、调了几次」不必再翻 JSON。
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
	// Name 工具名（role=tool；其它角色为空）。
	Name string `json:"name,omitempty"`
	// DurationMs 工具执行耗时（role=tool；拒绝/未执行记 0——字段恒非 null，
	// issue #13 判据）。指针形：非 tool 消息整体缺席。
	DurationMs *int64 `json:"duration_ms,omitempty"`
	// ArgBytes 入参字节数（工具结果归因用）。
	ArgBytes int `json:"arg_bytes,omitempty"`
	// ResultBytes 结果字节数（工具结果归因用）。
	ResultBytes int `json:"result_bytes,omitempty"`
	// ErrorClass 失败分类（guardx/toolfail 单源词表；成功为空）。
	ErrorClass string `json:"error_class,omitempty"`
	Timestamp  int64  `json:"timestamp"`
	Seq        int    `json:"seq"`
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
		Title:           s.Title,
		Summary:         s.Summary,
		Status:          s.Status,
		Pinned:          s.Pinned,
		PinnedAt:        s.PinnedAt,
		EnabledMCPTools: string(raw),
		ProfileName:     s.ProfileName,
	}
}

func fromModel(m *model.V2Session) *Session {
	var tools []string
	_ = json.Unmarshal([]byte(m.EnabledMCPTools), &tools)
	return &Session{
		SessionID:       m.SessionID,
		UserID:          m.UserID,
		UserFullName:    m.UserFullName,
		Title:           m.Title,
		Summary:         m.Summary,
		Status:          m.Status,
		Pinned:          m.Pinned,
		PinnedAt:        m.PinnedAt,
		EnabledMCPTools: tools,
		ProfileName:     m.ProfileName,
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
	msg := &Message{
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
	msg.loadToolMeta()
	return msg
}

// toolMetaExtra Extra 里工具元数据的读取形态（写入侧见 chat.toolExtra）。
type toolMetaExtra struct {
	Name        string `json:"name"`
	DurationMs  *int64 `json:"duration_ms"`
	ArgBytes    int    `json:"arg_bytes"`
	ResultBytes int    `json:"result_bytes"`
	ErrorClass  string `json:"error_class"`
}

// loadToolMeta 把 Extra 里的工具元数据拍平到顶层字段（issue #13）。
// 解析失败按无元数据处理——Extra 是自由 JSON，不能因为脏数据让整条消息读不出来。
func (m *Message) loadToolMeta() {
	if len(m.Extra) == 0 {
		return
	}
	var meta toolMetaExtra
	if err := json.Unmarshal(m.Extra, &meta); err != nil {
		return
	}
	m.Name = meta.Name
	m.DurationMs = meta.DurationMs
	m.ArgBytes = meta.ArgBytes
	m.ResultBytes = meta.ResultBytes
	m.ErrorClass = meta.ErrorClass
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
	if err := q.Order("pinned DESC, updated_at DESC").Limit(limit).Offset(offset).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Session, 0, len(rows))
	for i := range rows {
		out = append(out, fromModel(&rows[i]))
	}
	// 老会话没有 title：列表是它们唯一的曝光入口，这里按首问回填一次。
	s.backfillTitles(ctx, out)
	return out, nil
}

// SearchSessions 关键词检索：title / summary / 消息 content 命中（LIKE，跨方言通用）。
// userID 非空时只检索该用户的会话——与列表同口径的用户隔离（issue #14：
// 检索是列表族接口，不能成为绕过归属校验的旁读通道）；空 = 不限用户。
func (s *Store) SearchSessions(ctx context.Context, userID, keyword string, limit int) ([]*Session, error) {
	like := "%" + keyword + "%"
	q := s.db.WithContext(ctx).
		Where("title LIKE ? OR summary LIKE ? OR session_id IN (?)", like, like,
			s.db.Model(&model.V2SessionMessage{}).
				Select("session_id").Where("content LIKE ?", like))
	if userID != "" {
		q = q.Where("user_id = ?", userID)
	}
	var rows []model.V2Session
	err := q.Order("pinned DESC, updated_at DESC").Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]*Session, 0, len(rows))
	for i := range rows {
		out = append(out, fromModel(&rows[i]))
	}
	s.backfillTitles(ctx, out)
	return out, nil
}

// SetPinned 置顶/取消置顶。用 UpdateColumns 而非 Updates：置顶是元数据变更，
// 不应改写 updated_at（否则取消置顶会让会话跳到"最近活跃"第一位）。
func (s *Store) SetPinned(ctx context.Context, sessionID string, pinned bool) error {
	updates := map[string]any{"pinned": pinned, "pinned_at": nil}
	if pinned {
		now := time.Now()
		updates["pinned_at"] = &now
	}
	res := s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ?", sessionID).UpdateColumns(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrSessionNotFound
	}
	return nil
}

// DeleteSession 删除会话及其消息 / involved agents（事务）。
func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("session_id = ?", sessionID).Delete(&model.V2SessionMessage{}).Error; err != nil {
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

// GetMessage 按 message_id 取单条消息（确认结果回写时定位）。
func (s *Store) GetMessage(ctx context.Context, sessionID, messageID string) (*Message, error) {
	var row model.V2SessionMessage
	if err := s.db.WithContext(ctx).
		Where("session_id = ? AND message_id = ?", sessionID, messageID).
		First(&row).Error; err != nil {
		return nil, err
	}
	return msgFromModel(&row), nil
}

// UpdateMessageParts 覆盖消息的 parts（确认批准/拒绝后回写卡片状态）。
func (s *Store) UpdateMessageParts(ctx context.Context, sessionID, messageID string, parts json.RawMessage) error {
	return s.db.WithContext(ctx).Model(&model.V2SessionMessage{}).
		Where("session_id = ? AND message_id = ?", sessionID, messageID).
		Update("parts", string(parts)).Error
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

// UpdateTitle 写入会话短标题（只写非空值；重命名入口也走这里）。
func (s *Store) UpdateTitle(ctx context.Context, sessionID, title string) error {
	if title == "" {
		return nil
	}
	return s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ?", sessionID).
		Updates(map[string]any{"title": title, "updated_at": time.Now()}).Error
}

// UpdateProfileName 绑定/改绑会话的 Agent Profile（issue #4；空串 = 解绑回缺省）。
func (s *Store) UpdateProfileName(ctx context.Context, sessionID, name string) error {
	return s.db.WithContext(ctx).Model(&model.V2Session{}).
		Where("session_id = ?", sessionID).
		Updates(map[string]any{"profile_name": name, "updated_at": time.Now()}).Error
}

// backfillTitles 给缺标题的会话按"最早一条 user 消息"回填标题。
// 一次按 IN 查询取全部首问（session_id, seq 升序），只有真正缺标题时才发这条 SQL。
func (s *Store) backfillTitles(ctx context.Context, list []*Session) {
	ids := make([]string, 0, len(list))
	for _, it := range list {
		if it != nil && it.Title == "" {
			ids = append(ids, it.SessionID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var rows []model.V2SessionMessage
	if err := s.db.WithContext(ctx).
		Where("session_id IN ? AND role = ?", ids, "user").
		Order("session_id ASC, seq ASC").
		Find(&rows).Error; err != nil {
		return
	}
	titles := make(map[string]string, len(ids))
	for i := range rows {
		if _, ok := titles[rows[i].Session]; ok {
			continue
		}
		if t := TitleFromUserText(rows[i].Content); t != "" {
			titles[rows[i].Session] = t
		}
	}
	if len(titles) == 0 {
		return
	}
	for _, id := range ids {
		t, ok := titles[id]
		if !ok {
			continue
		}
		// 并发下可能已被别的请求写入：只在仍为空时落库，避免覆盖。
		if err := s.db.WithContext(ctx).Model(&model.V2Session{}).
			Where("session_id = ? AND (title IS NULL OR title = '')", id).
			Update("title", t).Error; err != nil {
			continue
		}
		for _, it := range list {
			if it != nil && it.SessionID == id && it.Title == "" {
				it.Title = t
			}
		}
	}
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
