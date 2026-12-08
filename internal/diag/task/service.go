package task

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/async"

	"github.com/tuxbuddy/ai-service/internal/diag/catalog"
	"github.com/tuxbuddy/ai-service/internal/diag/executor"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
	"github.com/tuxbuddy/ai-service/internal/diag/rag"
	"github.com/tuxbuddy/ai-service/internal/diag/store"
)

// ErrShuttingDown 表示服务正在关闭，不再接受新任务。
var ErrShuttingDown = errors.New("服务正在关闭，不再接受新任务")

type Service struct {
	st          *store.TaskStore
	executor    executor.Executor
	timeout     time.Duration
	rag         *rag.Indexer
	inv         map[string][]string
	batchMax    int
	perHostKeys []string
	logPrefix   string

	// baseCtx 是所有后台任务的父 context，Shutdown 时取消以通知它们退出；
	// wg 跟踪在途的 runAsync goroutine，使关闭流程能等待其落库完成。
	baseCtx    context.Context
	cancelBase context.CancelFunc
	wg         sync.WaitGroup
	shutdownMu sync.Mutex
}

// NewService 构造面向 Executor 接口编排的任务服务。
//
// exec 为指令下发后端（ansible 或 tms）；inventoryGroups 为命名主机列表（与 targets/ips 二选一）；
// perHostKeys 仅为 GET /v1/ansible/inventory-groups 信息接口返回已配置 per_host 的 IP（不含凭据），
// 在 tms 后端下无实际作用，保留以维持对外契约稳定。
func NewService(st *store.TaskStore, exec executor.Executor, timeout time.Duration, ragIdx *rag.Indexer, inventoryGroups map[string][]string, batchMaxHosts int, perHostIPKeys []string) *Service {
	if inventoryGroups == nil {
		inventoryGroups = map[string][]string{}
	}
	if batchMaxHosts <= 0 {
		batchMaxHosts = 500
	}
	keys := append([]string{}, perHostIPKeys...)
	baseCtx, cancelBase := context.WithCancel(context.Background())
	return &Service{
		st: st, executor: exec, timeout: timeout, rag: ragIdx, inv: inventoryGroups, batchMax: batchMaxHosts,
		perHostKeys: keys, logPrefix: "[diaglite]",
		baseCtx: baseCtx, cancelBase: cancelBase,
	}
}

// Shutdown 通知在途诊断任务取消，并等待它们完成清理与落库。
//
// 若 ctx 在所有任务结束前到期，返回 ctx.Err()，调用方可据此决定是否强制退出；
// 此时仍有 goroutine 在运行，但任务状态可能停留在 running。多次调用是幂等的。
func (s *Service) Shutdown(ctx context.Context) error {
	s.shutdownMu.Lock()
	s.cancelBase()
	s.shutdownMu.Unlock()

	done := make(chan struct{})
	async.GoSafe(func() {
		s.wg.Wait()
		close(done)
	})

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		log.Printf("%s 等待后台诊断任务退出超时: %v", s.logPrefix, ctx.Err())
		return ctx.Err()
	}
}

// PerHostIPList 返回配置中声明了 per_host 的 IP（不含凭证明文）。仅信息接口使用。
func (s *Service) PerHostIPList() []string { return s.perHostKeys }

// CreateRequest 支持单 ip、targets/ips 列表、或配置中的 inventory_group 批量下发。
type CreateRequest struct {
	IP             string
	Host           string
	Targets        []string
	IPs            []string
	InventoryGroup string
	// SSHPort 非 0 时覆盖本任务所有目标的 SSH 端口（仅 ansible 后端生效；tms 后端忽略）。
	SSHPort int
	Command string
	Preset  string
	Title   string
	Params  map[string]string
}

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Service) resolveHosts(req CreateRequest) ([]string, error) {
	g := strings.TrimSpace(req.InventoryGroup)
	var merged []string
	merged = append(merged, req.Targets...)
	merged = append(merged, req.IPs...)
	merged = executor.NormalizeHosts(merged)

	if g != "" && len(merged) > 0 {
		return nil, errors.New("inventory_group 与 targets/ips 不能同时使用")
	}
	if g != "" {
		list, ok := s.inv[g]
		if !ok {
			return nil, fmt.Errorf("未知 inventory_group %q（请在 config.yaml ansible.inventory_groups 中配置）", g)
		}
		out := executor.NormalizeHosts(append([]string{}, list...))
		if len(out) == 0 {
			return nil, fmt.Errorf("inventory_group %q 主机列表为空", g)
		}
		if err := s.checkBatchSize(out); err != nil {
			return nil, err
		}
		return out, nil
	}

	single := strings.TrimSpace(req.IP)
	if single == "" {
		single = strings.TrimSpace(req.Host)
	}
	if len(merged) == 0 && single != "" {
		merged = []string{single}
	}
	if len(merged) == 0 {
		return nil, errors.New("未指定目标：请填 ip/host、targets/ips 或 inventory_group")
	}
	if err := s.checkBatchSize(merged); err != nil {
		return nil, err
	}
	return merged, nil
}

func (s *Service) checkBatchSize(hosts []string) error {
	if s.batchMax > 0 && len(hosts) > s.batchMax {
		return fmt.Errorf("目标机数量 %d 超过 batch_max_hosts=%d", len(hosts), s.batchMax)
	}
	return nil
}

func summaryIP(hosts []string) string {
	if len(hosts) == 0 {
		return ""
	}
	if len(hosts) == 1 {
		return hosts[0]
	}
	return hosts[0] + fmt.Sprintf(" +%d", len(hosts)-1)
}

// Create 发起任务：command 或 preset 二选一；目标为单台或多台。
func (s *Service) Create(req CreateRequest) (*model.Task, error) {
	hosts, err := s.resolveHosts(req)
	if err != nil {
		return nil, err
	}
	if p := req.SSHPort; p < 0 || p > 65535 {
		return nil, fmt.Errorf("ssh_port 无效: %d（省略或 0 表示使用配置文件端口）", p)
	}

	var (
		command    string
		presetID   string
		title      = strings.TrimSpace(req.Title)
		paramsJSON string
	)
	if len(req.Params) > 0 {
		b, err := json.Marshal(req.Params)
		if err != nil {
			return nil, err
		}
		paramsJSON = string(b)
	}

	preset := strings.TrimSpace(req.Preset)
	cmdIn := strings.TrimSpace(req.Command)
	switch {
	case preset != "" && cmdIn != "":
		return nil, errors.New("preset 与 command 请只填其一")
	case preset != "":
		body, err := catalog.Resolve(preset, req.Params)
		if err != nil {
			return nil, err
		}
		presetID = preset
		command = body
		if title == "" {
			if meta, ok := catalog.ToolByID(preset); ok {
				title = meta.Name
			} else {
				title = preset
			}
		}
	case cmdIn != "":
		command = cmdIn
		if title == "" {
			title = "custom_shell"
		}
	default:
		return nil, errors.New("command 或 preset 必填其一")
	}

	id, err := randomID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	t := &model.Task{
		ID: id, IP: summaryIP(hosts), Targets: hosts, SSHPort: req.SSHPort, Command: command,
		PresetID: presetID, Title: title, ParamsJSON: paramsJSON,
		Status: model.StatusPending, CreatedAt: now, UpdatedAt: now,
	}
	// 前置快速失败，避免服务关闭后仍写入无人执行的任务记录。
	if s.baseCtx.Err() != nil {
		return nil, ErrShuttingDown
	}
	if err := s.st.Put(t); err != nil {
		return nil, err
	}

	// wg.Add 与关闭判定必须在同一临界区内完成，否则 Shutdown 可能在
	// 判定通过之后、Add 之前开始 Wait，导致该任务不被等待。
	s.shutdownMu.Lock()
	if s.baseCtx.Err() != nil {
		s.shutdownMu.Unlock()
		// 已落库的记录置为终态，避免留下永远 pending 的僵尸任务。
		s.finishError(t.ID, model.StatusDispError, "", ErrShuttingDown.Error())
		return nil, ErrShuttingDown
	}
	s.wg.Add(1)
	s.shutdownMu.Unlock()

	async.GoSafe(func() {
		defer s.wg.Done()
		s.runAsync(*t)
	})
	return t, nil
}

func (s *Service) CreateTask(ip, command string) (*model.Task, error) {
	return s.Create(CreateRequest{IP: ip, Command: command})
}

func (s *Service) Get(id string) (*model.Task, error) { return s.st.Get(id) }

func (s *Service) List(limit int) ([]model.Task, error) { return s.st.ListRecent(limit) }

// runAsync 面向 Executor 接口编排：写脚本 -> Execute -> 按 ExecuteResult 落库。
// 不再直接依赖 ansible 包；终态由各后端在 ExecuteResult.Status 中给出。
func (s *Service) runAsync(tcopy model.Task) {
	st := time.Now().UTC()
	_ = s.st.Patch(tcopy.ID, func(tt *model.Task) error {
		tt.Status = model.StatusRunning
		tt.StartedAt = &st
		return nil
	})

	hosts := executor.NormalizeHosts(tcopy.Targets)
	if len(hosts) == 0 {
		s.finishError(tcopy.ID, model.StatusDispError, "", "任务缺少 targets（请升级客户端或检查数据库 tasks.targets_json）")
		return
	}
	if s.executor == nil {
		s.finishError(tcopy.ID, model.StatusDispError, "", "executor 未配置")
		return
	}

	// 从 baseCtx 派生：服务关闭时取消信号可传播到 executor，使任务尽快退出。
	ctx, cancel := context.WithTimeout(s.baseCtx, s.timeout)
	defer cancel()

	// 任务级 ssh_port 仅对支持的后端（ansible）生效；tms 后端忽略。
	exec := s.executor
	if tcopy.SSHPort > 0 {
		if o, ok := exec.(executor.SSHPortOverrider); ok {
			exec = o.WithSSHPort(tcopy.SSHPort)
		}
	}

	script := "#!/bin/bash\nset +e\n" + tcopy.Command + "\n"
	result, runErr := exec.Execute(ctx, hosts, script)

	var status model.TaskStatus
	var output string
	var exit int
	var msg string
	switch {
	case result != nil:
		status = result.Status
		output = result.Output
		exit = result.ExitCode
		msg = result.Msg
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
	case runErr != nil:
		status = model.StatusDispError
		msg = runErr.Error()
	default:
		status = model.StatusDispError
		msg = "executor 返回空结果"
	}
	s.finishError(tcopy.ID, status, output, msg)
	if exit != 0 {
		_ = s.st.Patch(tcopy.ID, func(tt *model.Task) error { tt.ExitCode = exit; return nil })
	}

	if s.rag != nil {
		done, err := s.st.Get(tcopy.ID)
		if err == nil && done.FinishedAt != nil {
			if err := s.rag.IndexDiagnosticOutput(done); err != nil {
				log.Printf("%s index diag to rag: %v", s.logPrefix, err)
			}
		}
	}
}

// finishError 将任务置为终态并写入 output/msg（exit_code 单独 Patch 以保留 0 值语义）。
func (s *Service) finishError(id string, status model.TaskStatus, output, msg string) {
	ft := time.Now().UTC()
	_ = s.st.Patch(id, func(tt *model.Task) error {
		tt.Status = status
		tt.Output = output
		tt.Msg = msg
		tt.FinishedAt = &ft
		return nil
	})
}

func (s *Service) InventorySnapshot() map[string][]string {
	out := make(map[string][]string)
	for k, v := range s.inv {
		out[k] = append([]string{}, v...)
	}
	return out
}

// CreateBundleFull 支持 inventory_group / targets / ip 的 bundle。
func (s *Service) CreateBundleFull(req CreateRequest, presets []string) (*model.Task, error) {
	if len(presets) == 0 {
		return nil, errors.New("presets 不可为空")
	}
	hosts, err := s.resolveHosts(req)
	if err != nil {
		return nil, err
	}
	body, err := catalog.JoinPresets(presets, req.Params)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "bundle:" + strings.Join(presets, ",")
	}
	return s.Create(CreateRequest{
		IP: req.IP, Host: req.Host, Targets: hosts, InventoryGroup: "",
		SSHPort: req.SSHPort, Command: body, Title: title, Params: req.Params,
	})
}
