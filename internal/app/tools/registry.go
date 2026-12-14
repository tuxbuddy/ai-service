// Package tools 工具编排：注册表 + OpenAI tools 协议转换。
// 对齐上游 ToolRegistry：name→ToolDefinition，执行时注入请求上下文。
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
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

// Resolve 工具名归一（issue #11 判据2）：现名原样命中；旧词形按前缀规则
// 归一到现名——
//
//   - 裸名（list_projects / list_memories …）→ 补 NamePrefix；
//   - 历史前缀（ocm_* / ai_*）→ 剥旧前缀再补 NamePrefix；
//   - 带 NamePrefix 但查无此名 → 试剥前缀（反向词形，兼容未来裸名工具）。
//
// 归一失败返回 ("", false) = 真正的未注册名（调用方据此出纠正建议）。
// 模型目录里只见现名（Names/ToOpenAIFormat 不含别名），本方法只在执行面、
// 许可判定面与模型回执归一面上生效。
func (r *Registry) Resolve(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	if _, ok := r.lookup(name); ok {
		return name, true
	}
	if !strings.HasPrefix(name, NamePrefix) {
		// 裸名：补现前缀（模型最常见的错法——目录里前缀线索曾经不稳）。
		if _, ok := r.lookup(NamePrefix + name); ok {
			return NamePrefix + name, true
		}
		// 历史前缀（ocm_ / ai_）：剥旧前缀再补现前缀。
		for _, p := range legacyPrefixes {
			if !strings.HasPrefix(name, p) {
				continue
			}
			cand := NamePrefix + strings.TrimPrefix(name, p)
			if _, ok := r.lookup(cand); ok {
				return cand, true
			}
		}
		return "", false
	}
	// 带现前缀但查无此名：试剥前缀（反向词形，兼容未来裸名工具）。
	if cand := strings.TrimPrefix(name, NamePrefix); cand != name {
		if _, ok := r.lookup(cand); ok {
			return cand, true
		}
	}
	return "", false
}

// ResolveName 与 Resolve 同义但失败时返回原名（模型回执归一等「失败也要
// 有个名字」的调用面）。
func (r *Registry) ResolveName(name string) string {
	if canon, ok := r.Resolve(name); ok {
		return canon
	}
	return name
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

// Get 按名取工具（旧词形/裸名经 Resolve 归一后命中，issue #11）。
func (r *Registry) Get(name string) (Tool, bool) {
	canon, ok := r.Resolve(name)
	if !ok {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[canon]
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
//
// 名字先经 Resolve 归一（旧词形/裸名 → 现名，issue #11 判据2）；真正查无
// 此名时不返回裸中文错误，而是回结构化纠正建议 {"error":"unknown_tool",
// "candidates":[...]}（tool-exists 环的拒绝审计照常产出，只是回执换了词面）。
func (r *Registry) Execute(ctx context.Context, name string, args json.RawMessage, tctx *ToolContext) (string, error) {
	if tctx != nil {
		ctx = context.WithValue(ctx, toolCtxKey{}, tctx)
	}
	callName := name
	if canon, ok := r.Resolve(name); ok {
		callName = canon
	}
	res, err := r.chain.Do(ctx, invoke.Call{
		Name:   callName,
		Args:   string(args),
		Caller: callerOf(tctx),
	})
	if err != nil {
		var de *invoke.DenyError
		if errors.As(err, &de) && de.Stage == "tool-exists" {
			return UnknownToolResult(name, SuggestCandidates(name, r.Names(), 3)), nil
		}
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
