// Package spillstore textx/spill 的宿主装配：超预算工具结果的溢出存档。
//
// 写侧（chat microcompact 清除时落档）与读侧（read_spill 工具分页取回）
// 共用同一套会话隔离/文件名判定（oekit/pkg/pathx，与 spill 包同源口径）——
// LLM 面与控制台面各写一份必漂移，判据只应存在一处。
package spillstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oagentkit/textx/spill"
	"github.com/oekit/pkg/pathx"
)

const (
	// KeepNewest / TTL 是每会话存档的双护栏（Prune 两把尺各管各，不互相豁免）。
	KeepNewest = 200
	TTL        = 24 * time.Hour
)

// Store 溢出存档面；root 为空 = 关闭（Enabled false，写读都短路）。
type Store struct {
	root string
}

// New 构造存档面（root 为空串时为关闭态）。
func New(root string) *Store {
	return &Store{root: strings.TrimSpace(root)}
}

// Enabled 报告存档是否装配。
func (s *Store) Enabled() bool { return s != nil && s.root != "" }

// Put 落档（tmp+rename 原子写）。name 是确定性文件名——同一消息在后续
// 请求里被重复清除时幂等覆盖，不会堆积副本。
func (s *Store) Put(sessionID, name, content string) error {
	dir, err := s.sessionDir(sessionID)
	if err != nil {
		return err
	}
	if !pathx.IsSafeFileName(name) {
		return spill.ErrBadName
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("spillstore: mkdir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".put-*")
	if err != nil {
		return fmt.Errorf("spillstore: temp: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("spillstore: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("spillstore: close: %w", err)
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("spillstore: rename: %w", err)
	}
	return nil
}

// Page 分页取回（会话隔离 + 定位符判定 + 字符边界全部委托 spill.ReadPage）。
func (s *Store) Page(sessionID, name string, off int64, limit int) (spill.Page, error) {
	if !s.Enabled() {
		return spill.Page{}, errors.New("spill 面未装配，无存档可取")
	}
	return spill.ReadPage(s.root, sessionID, name, off, limit)
}

// PruneAll 逐会话目录收敛（按龄 TTL + 按数 keepNewest），收敛后为空的
// 会话目录顺手删除（下次 Put 会重建）。
func (s *Store) PruneAll(keepNewest int, ttl time.Duration) {
	if !s.Enabled() {
		return
	}
	ents, err := os.ReadDir(s.root)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.root, e.Name())
		spill.Prune(dir, keepNewest, ttl)
		if inner, ierr := os.ReadDir(dir); ierr == nil && len(inner) == 0 {
			_ = os.Remove(dir)
		}
	}
}

// sessionDir 会话目录（判据与 spill 包同源：root/会话 ID 裸名，三重守卫
// ——root 装配、会话标识非空、标识是安全裸文件名）。
func (s *Store) sessionDir(sessionID string) (string, error) {
	if !s.Enabled() {
		return "", errors.New("spill 面未装配（AGENT_SPILL_DIR 空），无存档可取")
	}
	sess := strings.TrimSpace(sessionID)
	if sess == "" {
		return "", errors.New("无法归属会话（缺 session 标识），拒绝执行")
	}
	if !pathx.IsSafeFileName(sess) {
		return "", errors.New("会话标识非法")
	}
	return filepath.Join(s.root, sess), nil
}
