package diagagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ChatMessage OpenAI Chat Completions 消息（参考 rag/repo/llm/openai_chat.py）。
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionsRequest struct {
	Model       string        `json:"model"`
	Messages    []ChatMessage `json:"messages"`
	Temperature float64       `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
}

type chatCompletionsResponse struct {
	Choices []struct {
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// OpenAIChat 兼容 OpenAI / 多数国产网关的 /v1/chat/completions。
type OpenAIChat struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature float64
	MaxTokens   int
	Client      *http.Client
}

func NewOpenAIChat(baseURL, apiKey, model string, temperature float64, maxTokens int, timeoutSec int) *OpenAIChat {
	return &OpenAIChat{
		BaseURL:     normalizeOpenAIBase(strings.TrimSpace(baseURL)),
		APIKey:      strings.TrimSpace(apiKey),
		Model:       strings.TrimSpace(model),
		Temperature: temperature,
		MaxTokens:   maxTokens,
		Client: &http.Client{
			Timeout: time.Duration(timeoutSec) * time.Second,
		},
	}
}

func normalizeOpenAIBase(u string) string {
	u = strings.TrimRight(u, "/")
	suf := "/chat/completions"
	if strings.HasSuffix(u, suf) {
		u = strings.TrimSuffix(u, suf)
		u = strings.TrimRight(u, "/")
	}
	return u
}

func (c *OpenAIChat) Completions(ctx context.Context, messages []ChatMessage) (string, error) {
	if c.BaseURL == "" || c.APIKey == "" || c.Model == "" {
		return "", fmt.Errorf("llm 未配置 base_url、api_key 或 model")
	}
	url := c.BaseURL + "/chat/completions"
	body := chatCompletionsRequest{
		Model:       c.Model,
		Messages:    messages,
		Temperature: c.Temperature,
		MaxTokens:   c.MaxTokens,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("read llm response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("llm HTTP %s: %s", resp.Status, strings.TrimSpace(string(out)))
	}
	var parsed chatCompletionsResponse
	if err := json.Unmarshal(out, &parsed); err != nil {
		return "", fmt.Errorf("llm decode: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", fmt.Errorf("llm api error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("llm 无 choices: %s", strings.TrimSpace(string(out)))
	}
	return parsed.Choices[0].Message.Content, nil
}
