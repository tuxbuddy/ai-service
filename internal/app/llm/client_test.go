package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeOpenAI 构造一个 SSE 假上游，逐段回放预置 chunk 序列。
func fakeOpenAI(t *testing.T, chunks []string, capture *[][]byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if capture != nil {
			body := make([]byte, r.ContentLength)
			_, _ = r.Body.Read(body)
			*capture = append(*capture, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for _, c := range chunks {
			_, _ = w.Write([]byte(c))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})
	return httptest.NewServer(mux)
}

func TestStreamTextAndUsage(t *testing.T) {
	srv := fakeOpenAI(t, []string{
		`data: {"choices":[{"delta":{"reasoning_content":"think-"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"reasoning_content":"deep"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"Hel"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"content":"lo"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}` + "\n\n",
		"data: [DONE]\n\n",
	}, nil)
	defer srv.Close()

	client := NewClient(srv.URL, "sk-test", "gpt-x", WithHTTPClient(srv.Client()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ch, err := client.Stream(ctx, &ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var reasoning, text string
	var finish string
	var usage Usage
	for ev := range ch {
		switch ev.Kind {
		case "reasoning":
			reasoning += ev.Text
		case "text":
			text += ev.Text
		case "finish":
			finish = ev.Finish
		case "usage":
			usage = ev.Usage
		case "error":
			t.Fatalf("stream error: %v", ev.Err)
		}
	}
	if reasoning != "think-deep" || text != "Hello" {
		t.Fatalf("stream mismatch: reasoning=%q text=%q", reasoning, text)
	}
	if finish != "stop" {
		t.Fatalf("finish: %q", finish)
	}
	if usage.TotalTokens != 15 {
		t.Fatalf("usage: %+v", usage)
	}
}

func TestStreamToolCallIncrementalMerge(t *testing.T) {
	srv := fakeOpenAI(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"dia","arguments":""}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"ip\":"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"1.2.3.4\"}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"ping","arguments":"{}"}}]}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n",
		"data: [DONE]\n\n",
	}, nil)
	defer srv.Close()

	client := NewClient(srv.URL, "", "m", WithHTTPClient(srv.Client()))
	ch, err := client.Stream(context.Background(), &ChatRequest{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var calls []ToolCall
	var finish string
	for ev := range ch {
		switch ev.Kind {
		case "tool_call":
			calls = append(calls, *ev.ToolCall)
		case "finish":
			finish = ev.Finish
		case "error":
			t.Fatalf("stream error: %v", ev.Err)
		}
	}
	if finish != "tool_calls" {
		t.Fatalf("finish: %q", finish)
	}
	if len(calls) != 2 {
		t.Fatalf("calls: %+v", calls)
	}
	if calls[0].ID != "call_1" || calls[0].Function.Name != "dia" || calls[0].Function.Arguments != `{"ip":"1.2.3.4"}` {
		t.Fatalf("call0: %+v", calls[0])
	}
	if calls[1].ID != "call_2" || calls[1].Function.Arguments != "{}" {
		t.Fatalf("call1: %+v", calls[1])
	}
}

func TestCompleteNonStream(t *testing.T) {
	var bodies [][]byte
	srv := fakeOpenAI(t, nil, &bodies)
	// Complete 走非流式：换一个非 SSE 处理器。
	srv.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"answer","finish_reason":"stop"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	})
	srv2 := httptest.NewServer(mux)
	defer srv2.Close()

	client := NewClient(srv2.URL, "sk", "m", WithHTTPClient(srv2.Client()), WithTemperature(0.3))
	temp := 0.9
	resp, err := client.Complete(context.Background(), &ChatRequest{
		Messages:    []Message{{Role: "user", Content: "q"}},
		Temperature: &temp,
		MaxTokens:   128,
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if resp.Content != "answer" || resp.Usage.TotalTokens != 5 {
		t.Fatalf("resp: %+v", resp)
	}
	if len(bodies) != 1 {
		t.Fatalf("bodies: %d", len(bodies))
	}
	body := string(bodies[0])
	if !contains(body, `"temperature":0.9`) || !contains(body, `"max_tokens":128`) {
		t.Fatalf("wire body missing overrides: %s", body)
	}
}

func TestUpstreamErrorSurfaces(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, http.StatusBadGateway)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClient(srv.URL, "", "m", WithHTTPClient(srv.Client()))
	_, err := client.Complete(context.Background(), &ChatRequest{})
	if err == nil || !contains(err.Error(), "502") {
		t.Fatalf("expected upstream error, got %v", err)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle ||
		len(needle) == 0 || indexOf(haystack, needle) >= 0)
}

func indexOf(h, n string) int {
	for i := 0; i+len(n) <= len(h); i++ {
		if h[i:i+len(n)] == n {
			return i
		}
	}
	return -1
}

func TestCompleteRejectsOversizedResponse(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{\"choices\":[],\"pad\":\"" + strings.Repeat("x", maxNonStreamResponseBytes) + "\"}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClient(srv.URL, "", "m", WithHTTPClient(srv.Client()))
	_, err := client.Complete(context.Background(), &ChatRequest{})
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v, want response exceeds max size", err)
	}
}
