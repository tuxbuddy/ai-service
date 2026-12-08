// Package logstore 请求审计日志仓储：agent_logs + LLM 用量指标聚合。
package logstore

import (
	"context"
	"encoding/json"
	"time"

	"gorm.io/gorm"

	"github.com/oagentkit/guardx/logredact"

	"github.com/tuxbuddy/ai-service/internal/repo/db"
	"github.com/tuxbuddy/ai-service/internal/repo/db/model"
)

// Store 日志仓储。
type Store struct {
	db *gorm.DB
}

// NewStore 构造（需在 db.Init 之后）。
func NewStore() *Store { return &Store{db: db.GetDB()} }

// SaveRequest 记录一次请求/响应审计。
func (s *Store) SaveRequest(ctx context.Context, entry RequestLog) error {
	// 审计载荷落库前统一脱敏（guardx/logredact：连接串/URL/头凭据打码）。
	payload, _ := json.Marshal(entry.Payload)
	payload = logredact.RedactJSON(payload)
	row := model.AgentLog{
		Session:     entry.SessionID,
		UserID:      entry.UserID,
		RequestType: entry.RequestType,
		Type:        entry.Type,
		RequestTime: entry.RequestTime,
		StartedAt:   entry.StartedAt,
		EndedAt:     entry.EndedAt,
		Payload:     string(payload),
	}
	return s.db.WithContext(ctx).Create(&row).Error
}

// RequestLog 一条审计记录。
type RequestLog struct {
	SessionID   string
	UserID      string
	RequestType string // chat | chat_stream | confirm | ...
	Type        string // request | response
	RequestTime int64  // 毫秒
	StartedAt   int64
	EndedAt     int64
	Payload     any
}

// UsageSummary LLM 用量聚合（metrics 端点数据源）。
type UsageSummary struct {
	TotalRequests     int64   `json:"total_requests"`
	TotalPromptTokens int64   `json:"total_prompt_tokens"`
	TotalTokens       int64   `json:"total_tokens"`
	AvgDurationMs     float64 `json:"avg_duration_ms"`
}

// MetricsSummary 聚合最近 n 条 response 记录。
func (s *Store) MetricsSummary(ctx context.Context, lastN int) (*UsageSummary, error) {
	var rows []model.AgentLog
	if err := s.db.WithContext(ctx).
		Where("type = ?", "response").
		Order("id DESC").Limit(lastN).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	sum := &UsageSummary{TotalRequests: int64(len(rows))}
	var totalDur int64
	for _, r := range rows {
		var p struct {
			Usage struct {
				PromptTokens int64 `json:"prompt_tokens"`
				TotalTokens  int64 `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(r.Payload), &p); err == nil {
			sum.TotalPromptTokens += p.Usage.PromptTokens
			sum.TotalTokens += p.Usage.TotalTokens
		}
		totalDur += r.EndedAt - r.StartedAt
	}
	if len(rows) > 0 {
		sum.AvgDurationMs = float64(totalDur) / float64(len(rows))
	}
	return sum, nil
}

// Recent 列出最近 n 条审计记录（原始 payload）。
func (s *Store) Recent(ctx context.Context, n int) ([]map[string]any, error) {
	var rows []model.AgentLog
	if err := s.db.WithContext(ctx).Order("id DESC").Limit(n).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		var payload any
		_ = json.Unmarshal([]byte(r.Payload), &payload)
		out = append(out, map[string]any{
			"id":           r.ID,
			"session_id":   r.Session,
			"user_id":      r.UserID,
			"request_type": r.RequestType,
			"type":         r.Type,
			"request_time": r.RequestTime,
			"started_at":   r.StartedAt,
			"ended_at":     r.EndedAt,
			"payload":      payload,
			"time":         time.UnixMilli(r.RequestTime).Format(time.RFC3339),
		})
	}
	return out, nil
}
