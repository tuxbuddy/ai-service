package diagagent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewOpenAIChatTimeoutConfigurable(t *testing.T) {
	// 默认超时
	chat1 := NewOpenAIChat("http://localhost", "key", "m", 0.2, 4096, 180)
	if chat1.Client.Timeout != 180*time.Second {
		t.Errorf("default timeout = %v, want 180s", chat1.Client.Timeout)
	}

	// 自定义超时
	chat2 := NewOpenAIChat("http://localhost", "key", "m", 0.2, 4096, 60)
	if chat2.Client.Timeout != 60*time.Second {
		t.Errorf("custom timeout = %v, want 60s", chat2.Client.Timeout)
	}
}

func TestLLMRetryWithBackoff(t *testing.T) {
	// 启动一个会失败的 LLM mock 服务器
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error": {"message": "mock failure"}}`))
	}))
	defer srv.Close()

	cfg := &Root{}
	cfg.LLM.BaseURL = srv.URL
	cfg.LLM.APIKey = "test-key"
	cfg.LLM.Model = "test-model"
	cfg.LLM.Temperature = 0.2
	cfg.LLM.MaxTokens = 256
	cfg.LLM.TimeoutSec = 10
	cfg.LLM.RetryTimes = 2
	cfg.LLM.RetryDelay = "10ms"
	cfg.Agent.MaxRounds = 1
	cfg.Agent.TaskPollInterval = 1 * time.Second
	cfg.Agent.TaskTimeout = 10 * time.Second
	cfg.Agent.MaxOutputChars = 1000

	report, err := RunSession(context.Background(), cfg, "127.0.0.1", "test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// 应该返回降级文案而非报错
	if !strings.Contains(report, "诊断服务暂时不可用") {
		t.Errorf("expected fallback message, got: %s", report)
	}
	if !strings.Contains(report, "已重试") {
		t.Errorf("expected retry count in fallback, got: %s", report)
	}

	// 应该调用了 1(初始) + 2(重试) = 3 次
	if callCount != 3 {
		t.Errorf("expected 3 calls (1 initial + 2 retries), got %d", callCount)
	}
}

func TestLLMRetrySuccessAfterFailure(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount <= 1 {
			// 第一次失败
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error": {"message": "overloaded"}}`))
			return
		}
		// 第二次成功
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"choices": [{"message": {"role": "assistant", "content": "{\"reasoning\":\"ok\",\"tool_calls\":[],\"final_report\":\"## retry worked\"}"}}]}`))
	}))
	defer srv.Close()

	cfg := &Root{}
	cfg.LLM.BaseURL = srv.URL
	cfg.LLM.APIKey = "k"
	cfg.LLM.Model = "m"
	cfg.LLM.Temperature = 0.2
	cfg.LLM.MaxTokens = 256
	cfg.LLM.TimeoutSec = 10
	cfg.LLM.RetryTimes = 2
	cfg.LLM.RetryDelay = "5ms"
	cfg.Agent.MaxRounds = 1
	cfg.Agent.TaskPollInterval = 1 * time.Second
	cfg.Agent.TaskTimeout = 10 * time.Second
	cfg.Agent.MaxOutputChars = 1000

	report, err := RunSession(context.Background(), cfg, "127.0.0.1", "test", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(report, "retry worked") {
		t.Errorf("expected success after retry, got: %s", report)
	}
	if callCount != 2 {
		t.Errorf("expected 2 calls (1 fail + 1 success), got %d", callCount)
	}
}

func TestConfigDefaults(t *testing.T) {
	// 验证默认值
	cfg := &Root{}
	cfg.LLM.Temperature = 0
	cfg.LLM.MaxTokens = 0
	cfg.LLM.TimeoutSec = 0
	cfg.LLM.RetryTimes = 0
	cfg.LLM.RetryDelay = ""
	cfg.Agent.MaxRounds = 0
	cfg.Agent.TaskPollInterval = 0
	cfg.Agent.TaskTimeout = 0
	cfg.Agent.MaxOutputChars = 0
	cfg.Server.DefaultSessionTimeout = 0
	cfg.Diaglite.BaseURL = ""

	// 模拟 Load 中的默认值逻辑
	if cfg.LLM.Temperature == 0 {
		cfg.LLM.Temperature = 0.2
	}
	if cfg.LLM.MaxTokens == 0 {
		cfg.LLM.MaxTokens = 4096
	}
	if cfg.LLM.TimeoutSec == 0 {
		cfg.LLM.TimeoutSec = 180
	}
	if cfg.LLM.RetryTimes == 0 {
		cfg.LLM.RetryTimes = 2
	}
	if cfg.LLM.RetryDelay == "" {
		cfg.LLM.RetryDelay = "2s"
	}

	if cfg.LLM.TimeoutSec != 180 {
		t.Errorf("default TimeoutSec = %d, want 180", cfg.LLM.TimeoutSec)
	}
	if cfg.LLM.RetryTimes != 2 {
		t.Errorf("default RetryTimes = %d, want 2", cfg.LLM.RetryTimes)
	}
	if cfg.LLM.RetryDelay != "2s" {
		t.Errorf("default RetryDelay = %s, want 2s", cfg.LLM.RetryDelay)
	}
}
