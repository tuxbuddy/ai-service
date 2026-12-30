// engine.go — 回合编排引擎接线（issue #3：收敛到 goagent-runtime/agentloop）。
//
// # 职责边界（评审清单见 docs/round-ownership.md）
//
// runtime 引擎（缺省）下，**回合语义归 goagent-runtime**：
//
//	回合循环 / 回合与工具次数预算（roundguard 判据）/ 工具施加与副作用闸 /
//	审批挂起与续跑（ApprovalGate）/ 进度快照与历史完整性（verifyHistory）/
//	取消与队列信号的安全点消费（Control）
//
// ai-service 只保留**运维领域编排**：
//
//	SSE 事件映射（agentloop 事件 → 上游 agent_sse 词表）/ 会话持久化
//	（快照历史 ↔ v2_session_messages 投影）/ 确认卡片与 /confirm 批准流
//	（permgate 三态判定在 ApprovalGate 内执行）/ 知识库检索、附件、页面
//	上下文注入 / 会话墙钟与跨副本在途登记（kernel/deadline + turnStore）。
//
// legacy 引擎（CHAT_ENGINE=legacy，一个发布周期的回退面）保留自维护
// runLoopLegacy，语义与收敛前逐字一致。
package chat

import (
	"context"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/profile"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// 引擎词表（conf.ChatEngineValid 同源）。
const (
	// EngineRuntime goagent-runtime/agentloop 驱动的回合循环（缺省）。
	EngineRuntime = "runtime"
	// EngineLegacy 自维护 ReAct 循环（回退面）。
	EngineLegacy = "legacy"
)

// rtCallMeta 单次工具执行的宿主侧元数据（SSE 工具卡用）。
//
// agentloop 的 EventToolResult 只带 outcome/content，没有时长与失败分类
// ——这些是 ai-service 的领域事实（控制台工具卡契约），由 Handler 执行时
// 登记，事件到达时按 callID 取用。
type rtCallMeta struct {
	readings   *tools.OperatorReadings
	result     string          // executeTool 的干净结果（不含给模型的失败分类后缀）
	execErr    error           // 执行错误（SSE error_message）
	failPolicy *map[string]any // guardx/toolfail 失败分类（SSE failure 字段）
	duration   time.Duration
	// argBytes 入参字节数（issue #13：投影落库时随 tool 消息一起写）。
	argBytes int
}

// rtDenyMeta 许可拒绝的规则留痕（SSE DeniedToolResultData 用）。
type rtDenyMeta struct {
	ruleID string
	reason string
	name   string // 工具名（事件面缺席时的兜底）
}

// rtTurn 一次 runtime 回合的执行簿记。
//
// 同一会话同一时刻只有一轮在途（turnRegistry 登记），故字段只被该轮的
// drive goroutine 触碰（Emitter/DeltaSink/Control/ApprovalGate/checkpoint
// 存取全部同 goroutine 串行）；Service.rtTurns 映射本身需要锁（跨会话并发）。
type rtTurn struct {
	s         *Service
	out       chan<- Event
	req       *ChatRequest
	sessionID string
	// tctx 工具执行上下文（与 /confirm 批准执行同口径的鉴权/项目透传）。
	tctx *tools.ToolContext
	// turnRaw 本轮持久化的用户原文：预持久化后由 checkpoint Load 从重建
	// 历史里剥掉（Run 会以 llmInput 形态再追加一条增强副本——模型视图要
	// 增强版，会话存储留原话）。
	turnRaw string
	// llmInput 送模型的增强输入（附件/检索/页面上下文），参与上下文预算计量
	//（与 legacy buildMessages 的 userInput 计量同口径）。
	llmInput string

	// —— checkpoint 投影簿记（engine_checkpoint.go 消费）——
	baseLen   int // Load 重建出的历史长度（本轮投影基线）
	projected int // 已投影到会话存储的条目数

	// —— 事件簿记（Emitter/DeltaSink 消费）——
	usage         llm.Usage         // 用量（last-wins，与 legacy 口径一致）
	reasoningCur  string            // 当前回合思考增量
	roundText     string            // 当前回合正文增量（取消标记落库用）
	lastRoundText string            // 最近一次 round_start 归档的回合正文（工具阶段取消标记回退）
	reasoningQ    []string          // 各回合思考（投影 assistant 时按序取用）
	pendingCall   string            // 正在执行的 callID（EventToolCall → Handler 配对）
	callNames     map[string]string // callID → 工具名（投影落库用）
	meta          map[string]rtCallMeta
	denyMeta      map[string]rtDenyMeta
	// skipFinal 终答已成但取消标记已落：投影跳过终答落库（legacy 在落库前
	// 判取消——正文不进历史，只留取消标记）。
	skipFinal bool

	// p 本轮激活 Profile（issue #4）：拒绝面词形与工具集判定同源。
	p *profile.Profile
	// steerFn 协作中止信号（跨副本接管在安全点触发，收敛 steered 终态）。
	steerFn context.CancelFunc
	// guides 待投递的 guide（持有至 Ack 幂等重投，不丢输入）。
	guides []rtGuide
}

// newRTTurn 构造本轮簿记。
func newRTTurn(s *Service, out chan<- Event, req *ChatRequest, sessionID string, tctx *tools.ToolContext) *rtTurn {
	return &rtTurn{
		s: s, out: out, req: req, sessionID: sessionID, tctx: tctx,
		meta:      map[string]rtCallMeta{},
		denyMeta:  map[string]rtDenyMeta{},
		callNames: map[string]string{},
	}
}

// currentText 取消标记的正文：模型流式中 = 当前回合增量；工具阶段/终答后
// = 最近归档的回合正文（legacy finalContent 的轮边界语义近似，纯文本缺失
// 轮的回退差异见 docs/round-ownership.md）。
func (t *rtTurn) currentText() string {
	if t.roundText != "" {
		return t.roundText
	}
	return t.lastRoundText
}

// cancelled 会话取消标记轮询（与 legacy runLoop 同判据：读会话行）。
func (t *rtTurn) cancelled(ctx context.Context) bool {
	s2, err := t.s.sessions.GetSession(ctx, t.sessionID)
	return err == nil && s2.CancelRequested
}

// pushReasoning 回合思考/正文增量归档（round_start 时调用，与投影配对）。
func (t *rtTurn) pushReasoning() {
	t.reasoningQ = append(t.reasoningQ, t.reasoningCur)
	t.reasoningCur = ""
	t.lastRoundText = t.roundText
	t.roundText = ""
}

// popReasoning 取队首思考（投影 assistant 消息时）；队列错位时返回空串
// （宁缺勿错位——思考是展示面，不是协议面）。
func (t *rtTurn) popReasoning() string {
	if len(t.reasoningQ) == 0 {
		return ""
	}
	r := t.reasoningQ[0]
	t.reasoningQ = t.reasoningQ[1:]
	return r
}

// setRTTurn 登记本轮簿记（sessionID → rtTurn）。
func (s *Service) setRTTurn(sessionID string, t *rtTurn) {
	s.rtMu.Lock()
	defer s.rtMu.Unlock()
	s.rtTurns[sessionID] = t
}

// clearRTTurn 注销本轮簿记（轮结束必调，防跨轮串味）。
func (s *Service) clearRTTurn(sessionID string) {
	s.rtMu.Lock()
	defer s.rtMu.Unlock()
	delete(s.rtTurns, sessionID)
}

// rtTurnOf 取该会话当前的本轮簿记（checkpoint 存取面；nil = 非本轮调用）。
func (s *Service) rtTurnOf(sessionID string) *rtTurn {
	s.rtMu.Lock()
	defer s.rtMu.Unlock()
	return s.rtTurns[sessionID]
}
