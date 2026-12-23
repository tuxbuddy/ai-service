// Diagagent：独立 AI 诊断助手。HTTP 服务模式对外提供综合诊断 API；CLI 模式用于本地一次性诊断。
// 设计思路：对下游 agent 做多轮任务编排；
// LLM 调用对齐 rag/repo/llm/openai_chat.py（Bearer + /v1/chat/completions）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/tuxbuddy/ai-service/internal/diag/diagagent"

	"github.com/oekit/concurrency/async"
)

// sessionShutdownGrace 是退出时等待在途诊断会话写入终态的最长时间。
const sessionShutdownGrace = 30 * time.Second

func main() {
	cfgPath := flag.String("config", "etc/diagagent.yaml", "配置文件路径（默认 etc/diagagent.yaml，可复制 etc/diagagent.yaml.example）")
	listen := flag.String("listen", "", "HTTP 监听地址，覆盖配置文件 listen（如 :8788）")
	ip := flag.String("ip", "", "CLI：目标机 IP")
	q := flag.String("q", "", "CLI：用户问题 / 现象描述")
	timeout := flag.Duration("timeout", 0, "CLI：整次会话超时；0 表示用 server.default_session_timeout")
	flag.Parse()

	cfg, err := diagagent.Load(*cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Fatalf("加载配置: %v\n提示: 在仓库根目录执行:\n  cp etc/diagagent.yaml.example etc/diagagent.yaml\n然后编辑 etc/diagagent.yaml 中的 llm.api_key，或使用 -config etc/diagagent.yaml.example 并设置 DIAGAGENT_LLM_API_KEY。", err)
		}
		log.Fatalf("加载配置: %v", err)
	}
	defer func() { _ = cfg.Close() }()

	addr := strings.TrimSpace(*listen)
	if addr == "" {
		addr = strings.TrimSpace(cfg.Listen)
	}

	cliMode := strings.TrimSpace(*ip) != "" || strings.TrimSpace(*q) != ""
	if cliMode {
		if strings.TrimSpace(*ip) == "" || strings.TrimSpace(*q) == "" {
			fmt.Fprintf(os.Stderr, "CLI 用法: diagagent [-config etc/diagagent.yaml] -ip <IP> -q \"问题描述\"\n")
			fmt.Fprintf(os.Stderr, "HTTP 服务: 在配置中设置 listen（如 :8788）或 -listen :8788，然后 POST /v1/agent/sessions\n")
			fmt.Fprintf(os.Stderr, "环境变量 DIAGAGENT_LLM_API_KEY 可覆盖配置文件中的 llm.api_key。\n")
			os.Exit(2)
		}
		runCLI(cfg, *ip, *q, *timeout)
		return
	}
	if addr == "" {
		fmt.Fprintf(os.Stderr, "未指定 -ip/-q 且配置 listen 为空。请设置 listen（如 :8788）启动 HTTP 服务，或使用 CLI：-ip <IP> -q \"问题\"\n")
		os.Exit(2)
	}
	runHTTPServer(cfg, addr)
}

func runCLI(cfg *diagagent.Root, ip, question string, sessionTimeout time.Duration) {
	if sessionTimeout <= 0 {
		sessionTimeout = cfg.Server.DefaultSessionTimeout
	}
	report, err := diagagent.RunSessionWithTimeout(cfg, ip, question, sessionTimeout, func(line string) {
		_, _ = fmt.Fprint(os.Stderr, line)
	})
	if err != nil {
		log.Fatalf("运行失败: %v", err)
	}
	fmt.Println("========== 诊断总结 ==========")
	fmt.Println(report)
}

func runHTTPServer(cfg *diagagent.Root, addr string) {
	srv := diagagent.NewHTTPServer(cfg)
	mux := http.NewServeMux()
	srv.Register(mux)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	async.GoSafe(func() {
		log.Printf("diagagent 监听 %s（diaglite=%s cases_status=%s）", addr, cfg.Diaglite.BaseURL, cfg.CasesStatus())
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
	log.Printf("diagagent 开始优雅关闭")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.Printf("HTTP 服务关闭异常: %v", err)
	}

	// HTTP 停止接受新请求后，再通知在途诊断会话取消并等待其写入终态。
	sessCtx, sessCancel := context.WithTimeout(context.Background(), sessionShutdownGrace)
	defer sessCancel()
	if err := srv.Shutdown(sessCtx); err != nil {
		log.Printf("diagagent 仍有后台会话未退出: %v", err)
	}
	log.Printf("diagagent 已关闭")
}
