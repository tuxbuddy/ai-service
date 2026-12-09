// Package tools 工具编排：注册表 + OpenAI tools 协议转换。
// 对齐上游 ToolRegistry：name→ToolDefinition，执行时注入请求上下文。
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/oagentkit/guardx/invoke"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
)

// ToolContext 执行工具时可用的请求上下文。
type ToolContext struct {
	SessionID string
	UserID    string
	// MachineIP 可选（记忆归属 / 诊断目标默认值）。
	MachineIP string
	// RawJWT 用户原始令牌（转发上游时透传；ManagerClient 未配静态令牌时使用）。
	RawJWT string
	// ProjectID 控制台当前项目 ID（工具默认作用域，可能为空）。
	ProjectID string
}

// Tool 服务端工具接口。
type Tool interface {
	Name() string
	Description() string
	// Parameters JSON Schema（OpenAI function.parameters）。
	Parameters() json.RawMessage
	// Execute 执行；返回值会 JSON 序列化为 tool 消息 content。
	Execute(ctx context.Context, args json.RawMessage, tctx *ToolContext) (any, error)
}

// Registry 线程安全工具注册表。
//
// 执行面走 guardx/invoke 的不可绕过链：Handler 按值收进链的私有字段，
// 唯一执行入口是 chain.Do——绕过门禁的代码写不出来（结构保证而非约定），
// 且每次调用（放行/拒绝/报错/panic）恰好产出一条 Record 审计。
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
	chain *invoke.Chain
	rec   func(invoke.Record)
}

// toolCtxKey 请求级 ToolContext 的 ctx 键（invoke.Call 不携带框架类型，
// tctx 经 ctx 传递到 handler）。
type toolCtxKey struct{}

// NewRegistry 构造不可绕过调用链。
// 构造期非法值 fail-fast（oekit 红线）：handler 非 nil 故 NewChain 不会失败。
func NewRegistry() *Registry {
	r := &Registry{tools: map[string]Tool{}}
	chain, err := invoke.NewChain(
		r.executeTool,
		[]invoke.Stage{
			// tool-exists 环：不存在的工具 = 拒绝且不可重试
			//（toolfail 语义：不存在的东西不会因重试出现）。
			invoke.StageFunc{
				StageName: "tool-exists",
				Fn: func(ctx context.Context, c invoke.Call) (invoke.Verdict, error) {
					if _, ok := r.lookup(c.Name); !ok {
						return invoke.Verdict{Allow: false,
							Reason: "unknown tool: " + c.Name}, nil
					}
					return invoke.Verdict{Allow: true}, nil
				},
			},
		},
		invoke.WithRecorder(func(rec invoke.Record) {
			r.mu.RLock()
			f := r.rec
			r.mu.RUnlock()
			if f != nil {
				f(rec)
			}
		}),
	)
	if err != nil {
		// NewChain 仅在 handler nil 时失败；r.executeTool 非 nil——防御性 fail-fast。
		panic(fmt.Sprintf("tools: NewChain: %v", err))
	}
	r.chain = chain
	return r
}

// SetRecorder 挂统一调用留痕回调（bootstrap 注入审计落库）。
func (r *Registry) SetRecorder(f func(invoke.Record)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec = f
}

// lookup 只读查工具（锁内）。
func (r *Registry) lookup(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// executeTool 链的执行体：经 ctx 取 ToolContext，动态查工具执行。
// 存在性已由 tool-exists 环保证；此处查不到是注册表并发注销的竞态兜底。
func (r *Registry) executeTool(ctx context.Context, c invoke.Call) (invoke.Result, error) {
	t, ok := r.lookup(c.Name)
	if !ok {
		return invoke.Result{}, fmt.Errorf("tool %q unregistered concurrently", c.Name)
	}
	tctx, _ := ctx.Value(toolCtxKey{}).(*ToolContext)
	result, err := t.Execute(ctx, json.RawMessage(c.Args), tctx)
	if err != nil {
		return invoke.Result{}, err
	}
	if s, ok := result.(string); ok {
		return invoke.Result{Text: s}, nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return invoke.Result{}, fmt.Errorf("marshal tool result: %w", err)
	}
	return invoke.Result{Text: string(raw)}, nil
}

// Register 注册工具；重名覆盖（与上游语义一致）。
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Name()] = t
}

// Unregister 注销工具（MCP server 断开时）。
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
}

// Get 按名取工具。
func (r *Registry) Get(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

// Names 返回全部工具名（稳定排序）。
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ToOpenAIFormat 导出全部工具为 OpenAI tools 定义（按名字稳定排序）。
func (r *Registry) ToOpenAIFormat() []llm.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for n := range r.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]llm.ToolDef, 0, len(names))
	for _, n := range names {
		t := r.tools[n]
		params := t.Parameters()
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, llm.ToolDef{
			Type: "function",
			Function: llm.ToolDefFunc{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  params,
			},
		})
	}
	return out
}

// Execute 经不可绕过链调用工具并返回 JSON 化结果字符串。
// 拒绝时返回 *invoke.DenyError（Stage/Reason/Retryable 可读）；
// 每次调用经 WithRecorder 恰好产出一条 Record 审计。
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage, tctx *ToolContext) (string, error) {
	if tctx != nil {
		ctx = context.WithValue(ctx, toolCtxKey{}, tctx)
	}
	res, err := r.chain.Do(ctx, invoke.Call{
		Name:   name,
		Args:   string(args),
		Caller: callerOf(tctx),
	})
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// callerOf 审计定位标识：优先会话，退化到用户。
func callerOf(tctx *ToolContext) string {
	if tctx == nil {
		return ""
	}
	if tctx.SessionID != "" {
		return tctx.SessionID
	}
	return tctx.UserID
}
