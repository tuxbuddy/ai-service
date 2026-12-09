package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/model"
	"github.com/tuxbuddy/ai-service/internal/pkg/sqlitedsn"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("task not found")

type TaskStore struct {
	db *sql.DB
}

func (s *TaskStore) DB() *sql.DB { return s.db }

func Open(path string) (*TaskStore, error) {
	// DSN 与池上限走单源（WAL + busy_timeout + immediate 事务锁 + 池 8）——
	// 此前缺 immediate 且池 1 全串行化，并发写下仍可能复现 BUSY/SNAPSHOT。
	db, err := sql.Open("sqlite", sqlitedsn.DSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(sqlitedsn.MaxOpenConns)
	s := &TaskStore{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *TaskStore) Close() error { return s.db.Close() }

func (s *TaskStore) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS tasks (
			id TEXT PRIMARY KEY,
			ip TEXT NOT NULL,
			targets_json TEXT NOT NULL DEFAULT '[]',
			command TEXT NOT NULL,
			preset_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			params_json TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			exit_code INTEGER NOT NULL DEFAULT 0,
			output TEXT NOT NULL DEFAULT '',
			msg TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			started_at TEXT,
			finished_at TEXT
		);`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	for _, col := range []struct{ name, ddl string }{
		{"preset_id", "ALTER TABLE tasks ADD COLUMN preset_id TEXT NOT NULL DEFAULT ''"},
		{"title", "ALTER TABLE tasks ADD COLUMN title TEXT NOT NULL DEFAULT ''"},
		{"params_json", "ALTER TABLE tasks ADD COLUMN params_json TEXT NOT NULL DEFAULT ''"},
		{"targets_json", "ALTER TABLE tasks ADD COLUMN targets_json TEXT NOT NULL DEFAULT '[]'"},
		{"ssh_port", "ALTER TABLE tasks ADD COLUMN ssh_port INTEGER NOT NULL DEFAULT 0"},
	} {
		ok, err := s.columnExists("tasks", col.name)
		if err != nil {
			return err
		}
		if !ok {
			if _, err := s.db.Exec(col.ddl); err != nil {
				return fmt.Errorf("migrate add %s: %w", col.name, err)
			}
		}
	}
	return nil
}

// identifierRe 限制可拼接进 PRAGMA 的标识符字符集。
// PRAGMA 语句不支持参数绑定，表名只能拼接，故在此收口校验。
var identifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (s *TaskStore) columnExists(table, col string) (bool, error) {
	if !identifierRe.MatchString(table) {
		return false, fmt.Errorf("非法表名: %q", table)
	}
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

func marshalTargets(t *model.Task) (string, error) {
	if len(t.Targets) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(t.Targets)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (s *TaskStore) Put(t *model.Task) error {
	tj, err := marshalTargets(t)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO tasks (id,ip,targets_json,command,preset_id,title,params_json,ssh_port,status,exit_code,output,msg,created_at,updated_at,started_at,finished_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.IP, tj, t.Command, t.PresetID, t.Title, t.ParamsJSON, t.SSHPort, string(t.Status), t.ExitCode, t.Output, t.Msg,
		t.CreatedAt.UTC().Format(time.RFC3339Nano), t.UpdatedAt.UTC().Format(time.RFC3339Nano),
		formatPtrTime(t.StartedAt), formatPtrTime(t.FinishedAt))
	return err
}

func (s *TaskStore) Get(id string) (*model.Task, error) {
	row := s.db.QueryRow(`SELECT id,ip,targets_json,command,preset_id,title,params_json,ssh_port,status,exit_code,output,msg,created_at,updated_at,started_at,finished_at FROM tasks WHERE id=?`, id)
	return scanTask(row)
}

func (s *TaskStore) Patch(id string, fn func(*model.Task) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(`SELECT id,ip,targets_json,command,preset_id,title,params_json,ssh_port,status,exit_code,output,msg,created_at,updated_at,started_at,finished_at FROM tasks WHERE id=?`, id)
	t, err := scanTask(row)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}
		return err
	}
	if err := fn(t); err != nil {
		return err
	}
	t.UpdatedAt = time.Now().UTC()
	tj, err := marshalTargets(t)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE tasks SET ip=?,targets_json=?,command=?,preset_id=?,title=?,params_json=?,ssh_port=?,status=?,exit_code=?,output=?,msg=?,updated_at=?,started_at=?,finished_at=? WHERE id=?`,
		t.IP, tj, t.Command, t.PresetID, t.Title, t.ParamsJSON, t.SSHPort, string(t.Status), t.ExitCode, t.Output, t.Msg,
		t.UpdatedAt.Format(time.RFC3339Nano), formatPtrTime(t.StartedAt), formatPtrTime(t.FinishedAt), id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *TaskStore) ListRecent(limit int) ([]model.Task, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id,ip,targets_json,command,preset_id,title,params_json,ssh_port,status,exit_code,output,msg,created_at,updated_at,started_at,finished_at FROM tasks ORDER BY datetime(created_at) DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Task
	for rows.Next() {
		t, err := scanTaskRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func scanTask(row *sql.Row) (*model.Task, error) {
	var (
		id, ip, tjson, cmd, preset, title, pjson, status string
		sshPort, exit                                    int
		out, msg                                         string
		created, updated                                 string
		started, finished                                sql.NullString
	)
	if err := row.Scan(&id, &ip, &tjson, &cmd, &preset, &title, &pjson, &sshPort, &status, &exit, &out, &msg, &created, &updated, &started, &finished); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return assembleTask(id, ip, tjson, cmd, preset, title, pjson, sshPort, status, exit, out, msg, created, updated, started, finished)
}

func scanTaskRows(rows *sql.Rows) (*model.Task, error) {
	var (
		id, ip, tjson, cmd, preset, title, pjson, status string
		sshPort, exit                                    int
		out, msg                                         string
		created, updated                                 string
		started, finished                                sql.NullString
	)
	if err := rows.Scan(&id, &ip, &tjson, &cmd, &preset, &title, &pjson, &sshPort, &status, &exit, &out, &msg, &created, &updated, &started, &finished); err != nil {
		return nil, err
	}
	return assembleTask(id, ip, tjson, cmd, preset, title, pjson, sshPort, status, exit, out, msg, created, updated, started, finished)
}

// parseTaskTime 依次按 RFC3339Nano、RFC3339 解析时间字符串，两者都失败时返回错误。
func parseTaskTime(field, value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err == nil {
		return t, nil
	}
	t, err = time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("解析 %s 时间失败: %w", field, err)
	}
	return t, nil
}

func assembleTask(id, ip, tjson, cmd, preset, title, pjson string, sshPort int, status string, exit int, out, msg, created, updated string, started, finished sql.NullString) (*model.Task, error) {
	ct, err := parseTaskTime("created_at", created)
	if err != nil {
		return nil, err
	}
	ut, err := parseTaskTime("updated_at", updated)
	if err != nil {
		return nil, err
	}
	var targets []string
	if tjson != "" && tjson != "[]" {
		_ = json.Unmarshal([]byte(tjson), &targets)
	}
	if len(targets) == 0 && ip != "" && !strings.HasPrefix(ip, "batch:") {
		targets = []string{ip}
	}
	t := &model.Task{
		ID: id, IP: ip, Targets: targets, SSHPort: sshPort, Command: cmd, PresetID: preset, Title: title, ParamsJSON: pjson,
		Status:   model.TaskStatus(status),
		ExitCode: exit, Output: out, Msg: msg,
		CreatedAt: ct, UpdatedAt: ut,
	}
	if started.Valid && started.String != "" {
		st, err := parseTaskTime("started_at", started.String)
		if err != nil {
			return nil, err
		}
		t.StartedAt = &st
	}
	if finished.Valid && finished.String != "" {
		ft, err := parseTaskTime("finished_at", finished.String)
		if err != nil {
			return nil, err
		}
		t.FinishedAt = &ft
	}
	return t, nil
}

func formatPtrTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
