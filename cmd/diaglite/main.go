// Diaglite：轻量独立诊断网关 + SQLite 持久化 + FTS5 轻量 RAG。
// 自包含、不依赖外部 CMDB/诊断服务；工作流基于 Ansible ad-hoc 命令。
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/ansible"
	"github.com/tuxbuddy/ai-service/internal/diag/api"
	"github.com/tuxbuddy/ai-service/internal/diag/config"
	"github.com/tuxbuddy/ai-service/internal/diag/executor"
	"github.com/tuxbuddy/ai-service/internal/diag/manage"
	"github.com/tuxbuddy/ai-service/internal/diag/rag"
	"github.com/tuxbuddy/ai-service/internal/diag/store"
	"github.com/tuxbuddy/ai-service/internal/diag/task"
	"github.com/tuxbuddy/ai-service/internal/diag/tms"

	"github.com/oekit/concurrency/async"
)

// shutdownGrace 是退出时等待在途诊断任务落库的最长时间。
const shutdownGrace = 30 * time.Second

func main() {
	cfgPath := flag.String("config", "etc/diaglite.yaml", "配置文件路径（默认 etc/diaglite.yaml）")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("加载配置: %v", err)
	}
	apiToken := strings.TrimSpace(os.Getenv("DIAGLITE_API_TOKEN"))
	if apiToken == "" {
		log.Fatal("DIAGLITE_API_TOKEN must be set")
	}

	if d := filepath.Dir(cfg.SQLitePath); d != "." && d != "" {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Fatalf("创建数据目录: %v", err)
		}
	}
	// ansible 后端需要 work_dir 存放 inventory/临时脚本；tms/manage 后端经 agent 通道下发，无需本地文件。
	if cfg.ExecutorBackend() != "tms" && cfg.ExecutorBackend() != "manage" {
		if err := os.MkdirAll(cfg.Ansible.WorkDir, 0o755); err != nil {
			log.Fatalf("ansible work_dir: %v", err)
		}
	}

	st, err := store.Open(cfg.SQLitePath)
	if err != nil {
		log.Fatalf("打开 SQLite: %v", err)
	}
	defer st.Close()

	ragIdx, err := rag.NewIndexer(st.DB())
	if err != nil {
		log.Fatalf("初始化 RAG: %v", err)
	}
	for _, p := range cfg.RAG.IndexPaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := ragIdx.IndexPath(p, cfg.RAG.MaxFileBytes)
		if err != nil {
			log.Printf("启动索引 %s: %v", p, err)
		} else {
			log.Printf("启动索引完成 %s: %d 个文件", p, n)
		}
	}

	// 根据配置选择执行后端：tms 走 旧系统控制面 agent 通道；manage 走 manage-service
	// 原生 REST（run_artifact ops 任务，末端由其 agent 通道投递）；ansible（默认）走 SSH+Ansible。
	var exec executor.Executor
	switch cfg.ExecutorBackend() {
	case "tms":
		te, err := tms.NewExecutor(cfg.Executor.TMS, cfg.Ansible.RunTimeout)
		if err != nil {
			log.Fatalf("初始化 TMSExecutor: %v", err)
		}
		exec = te
		log.Printf("[diaglite] 执行后端: tms base_url=%s", executor.Redact(cfg.Executor.TMS.BaseURL))
	case "manage":
		me, err := manage.NewExecutor(cfg.Executor.Manage, cfg.Ansible.RunTimeout)
		if err != nil {
			log.Fatalf("初始化 ManageExecutor: %v", err)
		}
		exec = me
		log.Printf("[diaglite] 执行后端: manage base_url=%s wrapper=%s",
			executor.Redact(cfg.Executor.Manage.BaseURL), cfg.Executor.Manage.WrapperFormat)
	default:
		ac := &ansible.DispatchConfig{
			Binary:          cfg.Ansible.Binary,
			User:            cfg.Ansible.User,
			Port:            cfg.Ansible.Port,
			PrivateKeyFile:  cfg.Ansible.PrivateKey,
			Become:          cfg.Ansible.Become,
			WorkDir:         cfg.Ansible.WorkDir,
			HostKeyChecking: cfg.Ansible.HostKeyChecking,
			SSHCommonArgs:   cfg.Ansible.SSHExtraArgs,
			Forks:           cfg.Ansible.Forks,
		}
		exec = ansible.NewExecutor(ac, cfg.HostSSHLookup())
		log.Printf("[diaglite] 执行后端: ansible")
	}

	// TMS/manage 任务可能在 agent 侧运行较久（上限 1800s），需保证 Service 超时足够覆盖下发+轮询。
	svcTimeout := cfg.Ansible.RunTimeout
	if cfg.ExecutorBackend() == "tms" {
		tmsTO := time.Duration(cfg.Executor.TMS.TimeoutSeconds) * time.Second
		if svcTimeout < tmsTO+90*time.Second {
			svcTimeout = tmsTO + 90*time.Second
		}
	}
	if cfg.ExecutorBackend() == "manage" {
		mTO := time.Duration(cfg.Executor.Manage.TimeoutSeconds) * time.Second
		if svcTimeout < mTO+90*time.Second {
			svcTimeout = mTO + 90*time.Second
		}
	}
	svc := task.NewService(st, exec, svcTimeout, ragIdx, cfg.Ansible.InventoryGroups, cfg.Ansible.BatchMaxHosts, cfg.PerHostIPKeys())
	srv, err := api.New(svc, ragIdx, cfg.RAG.MaxFileBytes, apiToken, cfg.RAG.IndexPaths)
	if err != nil {
		log.Fatalf("初始化 HTTP API: %v", err)
	}

	mux := http.NewServeMux()
	srv.Register(mux)

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       30 * time.Second,
		// RAG 索引为同步接口，遍历目录可能较慢，写超时留出充足余量。
		WriteTimeout: 120 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	errCh := make(chan error, 1)
	async.GoSafe(func() {
		log.Printf("diaglite 监听 %s SQLite=%s", cfg.Listen, cfg.SQLitePath)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	})

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(ch)
	select {
	case sig := <-ch:
		log.Printf("收到退出信号: %s", sig)
	case err := <-errCh:
		log.Printf("HTTP 服务异常: %v", err)
	}
	log.Printf("diaglite 开始优雅关闭")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.Printf("HTTP 服务关闭异常: %v", err)
	}

	// HTTP 停止接受新请求后，再通知在途诊断任务取消并等待其落库，
	// 避免进程退出打断任务导致状态停留在 running。
	taskCtx, taskCancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer taskCancel()
	if err := svc.Shutdown(taskCtx); err != nil {
		log.Printf("diaglite 仍有后台任务未退出: %v", err)
	}
	log.Printf("diaglite 已关闭")
}
