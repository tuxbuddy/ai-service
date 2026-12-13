// Package spillstore textx/spill 的宿主装配：超预算工具结果的溢出存档。
//
// 写侧（chat microcompact 清除时落档）与读侧（read_spill 工具分页取回）
// 全部委托 spill 包单源——v0.15.0 起写侧原语 Save/SessionDir 已入包，
// 会话隔离/文件名判据不再在包外重写（判据两份必漂移）。
package spillstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oagentkit/textx/spill"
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

// Put 落档。name 是确定性文件名——同一消息在后续请求里被重复清除时
// 幂等覆盖（Save O_TRUNC），不会堆积副本。会话目录、文件名净化、越界
// 前缀守卫全部走 spill.Save 单源（v0.15.0 写侧原语）。
func (s *Store) Put(sessionID, name, content string) error {
	if !s.Enabled() {
		return errors.New("spill 面未装配（AGENT_SPILL_DIR 空），无存档可取")
	}
	_, err := spill.Save(s.root, sessionID, name, strings.NewReader(content))
	return err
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
