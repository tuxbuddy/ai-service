package diagagent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/oekit/concurrency/retry"

	"github.com/tuxbuddy/ai-service/internal/app/incident"
	"github.com/tuxbuddy/ai-service/internal/diag/model"
)

// RunOutcome 一次诊断会话的完整产出：报告 + 结构化结论 + 归档所需的证据/工具/失败语义。
type RunOutcome struct {
	Report      string
	EvidenceIDs []string
	TaskIDs     []string
	ToolCalls   []incident.ToolCall
	// Conclusion 结构化诊断结论（#8 权威块；final_report 定稿时 Seal，
	// 不合格（无 evidence_id 引用等）→ Valid=false + InvalidReason 如实标注）。
	Conclusion *model.DiagnosisConclusion
	// LLMFallback LLM 不可用时的降级提示已返回（诊断未真正完成 → 按失败归档）。
	LLMFallback bool
	// Err 会话级错误（max_rounds 未收敛 / ctx 取消）。
	Err error
}

// RunSession 多轮：LLM 产出 JSON（tool_calls / final_report），执行工具后把结果写回对话，直到 final_report 非空或达 max_rounds。
//
// 会话结束自动归档（#7）：成功与失败都归档——失败案例如实标注未打通阶段；
// 案例库未配置 / 归档开关关闭时行为与归档引入前一致。
func RunSession(ctx context.Context, cfg *Root, ip, userQuestion string, onTrace func(string)) (finalReport string, err error) {
	// 无外部会话 id（CLI/测试）时自造一个，保证归档幂等键稳定。
	id, idErr := newSessionID()
	if idErr != nil || id == "" {
		id = ""
	}
	out := runSessionCore(ctx, cfg, id, ip, userQuestion, onTrace)
	cfg.archiveRun(id, ip, userQuestion, out)
	return out.Report, out.Err
}

// RunSessionByID 同 RunSession，但携带 HTTP 面的会话 id：归档 source_id 与
// 会话 id 对齐（导出/互引同源），outcome 回传给会话落库方写 evidence/task 元数据。
func RunSessionByID(ctx context.Context, cfg *Root, sessionID, ip, userQuestion string, onTrace func(string)) (*RunOutcome, error) {
	out := runSessionCore(ctx, cfg, sessionID, ip, userQuestion, onTrace)
	cfg.archiveRun(sessionID, ip, userQuestion, out)
	return out, out.Err
}

// runSessionCore 多轮会话本体（原 RunSession 逻辑），产出完整 RunOutcome。
func runSessionCore(ctx context.Context, cfg *Root, sessionID, ip, userQuestion string, onTrace func(string)) *RunOutcome {
	out := &RunOutcome{}
	dc := NewDiagliteClient(cfg.Diaglite.BaseURL)
	llm := NewOpenAIChat(cfg.LLM.BaseURL, cfg.LLM.APIKey, cfg.LLM.Model, cfg.LLM.Temperature, cfg.LLM.MaxTokens, cfg.LLM.TimeoutSec)

	retryDelay, parseErr := time.ParseDuration(cfg.LLM.RetryDelay)
	if parseErr != nil {
		retryDelay = 2 * time.Second
	}

	presetTable, err := dc.CatalogPresetSummary(ctx)
	if err != nil {
		presetTable = fmt.Sprintf("(无法拉取 catalog: %v)\n常用 preset 示例: system_quick, cpu_quick, mem_quick, io_quick, network_quick, journal_errors, dmesg_tail, full_stack_readonly", err)
	}

	sys := buildSystemPrompt(ip, presetTable)
	msgs := []ChatMessage{
		{Role: "system", Content: sys},
		{Role: "user", Content: fmt.Sprintf("目标机 IP: %s\n用户问题:\n%s", strings.TrimSpace(ip), strings.TrimSpace(userQuestion))},
	}

	// 证据阶段（#5）：汇总前把目标窗口的内核证据注入上下文——
	// 结构化 + quality 标注，stale/unsupported/error 保留原文与 reason，
	// 绝不静默丢弃；拉取失败也以「证据不可用」块呈现，不拖垮会话。
	// 快照留作归档的 evidence_id 集（#7）。
	if cfg.EvidencePhase != nil {
		snap, block := cfg.EvidencePhase.fetchBlock(ctx, ip)
		out.EvidenceIDs = evidenceIDList(snap)
		if block != "" {
			msgs = append(msgs, ChatMessage{Role: "user", Content: block})
			if onTrace != nil {
				onTrace("[evidence] 内核证据已注入上下文\n")
			}
		}
	}

	// 相似历史案例（#7 判据 2）：会话开始按「IP+问题」检索案例库 top-k，
	// 作为分析上下文与证据块并列注入——供模型对照历史处置，提示词明确
	// 要求结合本次证据独立判断。案例库未配置 / 无命中 / 检索失败 = 不注入。
	if block := cfg.similarCasesBlock(ctx, ip, userQuestion); block != "" {
		msgs = append(msgs, ChatMessage{Role: "user", Content: block})
		if onTrace != nil {
			onTrace("[cases] 相似历史案例已注入上下文\n")
		}
	}

	// llmCall 对 LLM Completions 做指数退避重试（concurrency/retry 单源：
	// 退避曲线/ctx 取消/次数上限都在包内）；每档失败保留用户可见 trace。
	llmCall := func(msgs []ChatMessage) (string, error) {
		content, err := retry.DoValue(ctx, retry.Config{
			Attempts:    cfg.LLM.RetryTimes + 1,
			Delay:       retryDelay,
			Exponential: true,
		}, func(attempt int) (string, error) {
			content, callErr := llm.Completions(ctx, msgs)
			if callErr != nil {
				log.Printf("WARN: llm call failed (attempt %d/%d): %v",
					attempt+1, cfg.LLM.RetryTimes+1, callErr)
				if onTrace != nil {
					onTrace(fmt.Sprintf("⚠ LLM 调用失败（第 %d/%d 次），将重试: %v\n",
						attempt+1, cfg.LLM.RetryTimes+1, callErr))
				}
			}
			return content, callErr
		})
		if err != nil {
			log.Printf("WARN: llm call failed after %d attempts: %v", cfg.LLM.RetryTimes+1, err)
		}
		return content, err
	}

	for round := 1; round <= cfg.Agent.MaxRounds; round++ {
		if onTrace != nil {
			onTrace(fmt.Sprintf("--- 第 %d 轮（调用大模型）---\n", round))
		}
		content, err := llmCall(msgs)
		if err != nil {
			// 降级：LLM 不可用时返回友好提示而非直接报错
			fallback := fmt.Sprintf(
				"## 诊断结果\n\n诊断服务暂时不可用，请稍后重试。\n\n**原因**: LLM 调用失败（已重试 %d 次）: %v\n\n建议：检查 LLM API 连通性或稍后重试。",
				cfg.LLM.RetryTimes+1, err,
			)
			if onTrace != nil {
				onTrace(fallback + "\n")
			}
			// 诊断未真正完成：报告给用户，但归档按失败如实标注。
			out.Report = fallback
			out.LLMFallback = true
			return out
		}
		if onTrace != nil {
			onTrace("模型原始输出:\n" + content + "\n")
		}
		turn, rawJSON, perr := parseAgentTurn(content)
		if perr != nil {
			msgs = append(msgs, ChatMessage{Role: "assistant", Content: content})
			msgs = append(msgs, ChatMessage{
				Role:    "user",
				Content: fmt.Sprintf("系统: 你上一轮输出无法解析为 JSON。请只输出一个 JSON 对象，键为 reasoning, tool_calls, final_report, conclusion（见 system 说明）。解析错误: %v", perr),
			})
			continue
		}
		msgs = append(msgs, ChatMessage{Role: "assistant", Content: rawJSON})

		if strings.TrimSpace(turn.FinalReport) != "" {
			out.Report = strings.TrimSpace(turn.FinalReport)
			// 结构化结论定稿（#8）：权威块与报告同轮产出，强制校验落
			// Valid/InvalidReason，并计入可追溯率。
			finalizeConclusion(turn.Conclusion, out, userQuestion, onTrace)
			return out
		}

		if len(turn.ToolCalls) == 0 {
			msgs = append(msgs, ChatMessage{
				Role:    "user",
				Content: "系统: 尚未给出 final_report，且 tool_calls 为空。请继续调用 run_preset 或 rag_search 收集证据，或在证据充分时填写 final_report（Markdown）并附带 conclusion（结构化结论，evidence_ids 必填）。",
			})
			continue
		}

		results := executeToolCalls(ctx, cfg, dc, ip, turn.ToolCalls, onTrace)
		recs := toolCallsFromResults(results)
		out.ToolCalls = append(out.ToolCalls, recs...)
		for _, tc := range recs {
			if tc.OK && tc.TaskID != "" {
				out.TaskIDs = append(out.TaskIDs, tc.TaskID)
			}
		}
		rb, _ := json.MarshalIndent(results, "", "  ")
		msgs = append(msgs, ChatMessage{
			Role:    "user",
			Content: "以下为工具执行结果（JSON）。请结合结果继续分析；若已足够请在本轮输出中给出非空的 final_report（Markdown 完整报告）与 conclusion（结构化结论，evidence_ids 必填）。\n" + string(rb),
		})
	}
	out.Err = fmt.Errorf("已达 max_rounds=%d，模型仍未输出 final_report", cfg.Agent.MaxRounds)
	return out
}

// toolCallsFromResults 把 executeToolCalls 聚合结果转成归档留痕
// （只留判定与互引所需字段；大体积 output 由报告与 trace 承载，不进案例行）。
func toolCallsFromResults(results []map[string]interface{}) []incident.ToolCall {
	out := make([]incident.ToolCall, 0, len(results))
	for _, m := range results {
		var tc incident.ToolCall
		if v, ok := m["tool"].(string); ok {
			tc.Name = v
		}
		if v, ok := m["ok"].(bool); ok {
			tc.OK = v
		}
		if v, ok := m["preset"].(string); ok {
			tc.Preset = v
		}
		if v, ok := m["task_id"].(string); ok {
			tc.TaskID = v
		}
		if v, ok := m["error"].(string); ok {
			tc.Error = v
		}
		out = append(out, tc)
	}
	return out
}

type agentTurn struct {
	Reasoning   string          `json:"reasoning"`
	ToolCalls   []toolCallEntry `json:"tool_calls"`
	FinalReport string          `json:"final_report"`
	// Conclusion 结构化诊断结论（#8 权威块；与 final_report 同轮给出）。
	Conclusion *model.DiagnosisConclusion `json:"conclusion"`
}

type toolCallEntry struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// finalizeConclusion 结构化结论定稿（#8）：
//   - 模型给出 conclusion → Normalize + 强制校验（会话证据集内引用），
//     不合格落 Valid=false + InvalidReason（拒收为权威块，但仍如实回传，
//     供 API/归档侧看到「不合格」而不是静默当成合格结论）；
//   - 模型未给出 → 诚实占位（不编造根因，标 root_cause 未打通）。
//
// 两种情形都计入可追溯率（traceability.go）。
func finalizeConclusion(c *model.DiagnosisConclusion, out *RunOutcome, question string, onTrace func(string)) {
	if c == nil {
		// 占位结论自带「模型未输出」的不合格原因，不再走 Seal 覆盖。
		c = model.NewMissingConclusion(question, out.EvidenceIDs)
		recordTraceability(c, false)
		out.Conclusion = c
		if onTrace != nil {
			onTrace("[conclusion] 模型未输出结构化 conclusion，结论标为不合格（root_cause 未打通）\n")
		}
		return
	}
	err := c.Seal(out.EvidenceIDs)
	recordTraceability(c, true)
	out.Conclusion = c
	if err != nil {
		if onTrace != nil {
			onTrace(fmt.Sprintf("[conclusion] 结构化结论不合格（不作为权威块）: %v\n", err))
		}
		return
	}
	if onTrace != nil {
		onTrace(fmt.Sprintf("[conclusion] 结构化结论已校验（evidence_ids=%d）\n", len(c.EvidenceIDs)))
	}
}

func parseAgentTurn(assistantContent string) (agentTurn, string, error) {
	var zero agentTurn
	raw, ok := extractJSONObject(assistantContent)
	if !ok {
		return zero, "", fmt.Errorf("未找到 JSON 对象")
	}
	var t agentTurn
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return zero, raw, err
	}
	return t, raw, nil
}

func stripMarkdownFences(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) < 2 {
		return s
	}
	end := len(lines) - 1
	last := strings.TrimSpace(lines[end])
	if strings.HasPrefix(last, "```") {
		lines = lines[1:end]
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	lines = lines[1:]
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func extractJSONObject(s string) (string, bool) {
	s = stripMarkdownFences(s)
	i := strings.Index(s, "{")
	if i < 0 {
		return "", false
	}
	depth := 0
	inStr := false
	esc := false
	for j := i; j < len(s); j++ {
		c := s[j]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			continue
		}
		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[i : j+1], true
			}
		}
	}
	return "", false
}

func buildSystemPrompt(ip, presetTable string) string {
	return fmt.Sprintf(`你是 Linux / OpenCloudOS 主机诊断助手（采用「多轮收集证据再总结」的思路，本会话只通过 HTTP 调 diaglite）。

【固定目标】当前会话目标机 IP 为 %s。所有 run_preset 均针对该 IP，不要在参数里改 IP。

【可用工具（由运行时在 JSON 的 tool_calls 里声明）】
1) list_presets — arguments 固定为 {}。返回当前 diaglite 支持的 preset 列表摘要。
2) rag_search — arguments: { "q": "检索词" }。检索 diaglite 内置 RAG 知识库（需 diaglite 已启用 RAG 并已索引语料）。
3) run_preset — arguments: { "preset": "<id>", "params": { ... } }。在目标机执行 diaglite catalog 中的只读诊断脚本。params 仅当 preset 需要时填写（如 find_process 需要 proc_name；mtr_probe 需要 target_ip 等）。

【preset 一览（启动时拉取，可能非最新）】
%s

【每轮输出格式】只输出**一个** JSON 对象（不要 Markdown 围栏、不要前后解释文字），字段：
- reasoning: string，简要思考。
- tool_calls: array，元素为 { "name": "<工具名>", "arguments": { ... } }。可为空数组。
- final_report: string。若证据已足够，写**完整**的 Markdown 诊断总结（现象、证据要点、可能根因、建议操作与风险）；若仍需收集数据则写空字符串 ""。
- conclusion: object。给出 final_report 的同一轮**必须**附带结构化诊断结论（权威块，系统会强制校验），字段：
  - phenomenon: string，现象（对应用户问题）。
  - evidence_ids: array of string，**必填**：至少 1 个本会话证据块中的 [ev_###] 编号（只允许引用出现过的编号，禁止编造）。
  - root_cause: string，根因（区分观测事实与推断假设）。
  - confidence: "high" | "medium" | "low"。
  - suggested_actions: array of string，建议动作（按优先级排序）。
  - status: "verified"（已验证）| "unverified"（待验证）| "blocked"（证据不足未打通）。
  - missing_stages: array of string，未打通阶段（如 evidence/root_cause/verification；全部打通则省略）。

【原则】
- 先窄后宽：可先 cpu_quick / mem_quick / system_quick 等，再视情况 journal_errors、dmesg_tail、network_quick。
- full_stack_readonly 耗时较长，仅在需要广谱采集时使用。
- 结合 rag_search 对照知识库中的类似案例或运维说明。
- 工具失败时根据错误调整策略，仍可在 final_report 中说明限制。

【内核证据硬规则（防误判）】
- 上下文/工具返回的内核证据带 quality 标记：valid=有读数；stale（采样过期）/unsupported（节点不具备该观测能力）/error（采集失败）表示「没有证据」，不得推断为「该项正常」，更不得编造读数。
- 遇到 quality=unsupported 时，明确告知用户「当前内核不支持该项观测」并给替代排查建议。
- 诊断结论必须引用具体 evidence_id / artifact_ref；区分「观测事实」与「推断假设」。
- conclusion.evidence_ids 为空或引用未出现过的编号会被系统拒收（结论判不合格）——证据不足时把 status 写 blocked 并在 missing_stages 里如实标注，不要编造编号。
- 按需内核探针（cpu_profile/sched_offcpu/blockio_slow/net_path）是限时写操作，须由用户经控制台确认后发起；在结果（含 artifact_ref）返回前不要臆测读数。`, ip, presetTable)
}

func executeToolCalls(ctx context.Context, cfg *Root, dc *DiagliteClient, ip string, calls []toolCallEntry, onTrace func(string)) []map[string]interface{} {
	var agg []map[string]interface{}
	for _, tc := range calls {
		name := strings.TrimSpace(strings.ToLower(tc.Name))
		var args map[string]interface{}
		if len(tc.Arguments) > 0 && string(tc.Arguments) != "null" {
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				agg = append(agg, map[string]interface{}{
					"tool": name, "ok": false, "error": fmt.Sprintf("arguments 非法 JSON: %v", err),
				})
				continue
			}
		}
		if args == nil {
			args = map[string]interface{}{}
		}
		if onTrace != nil {
			onTrace(fmt.Sprintf("[tool] %s %s\n", name, string(tc.Arguments)))
		}
		switch name {
		case "list_presets":
			txt, err := dc.CatalogPresetSummary(ctx)
			if err != nil {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": false, "error": err.Error()})
			} else {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": true, "result": txt})
			}
		case "rag_search":
			q, _ := args["q"].(string)
			q = strings.TrimSpace(q)
			if q == "" {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": false, "error": "缺少 q"})
				continue
			}
			txt, err := dc.RAGSearch(ctx, q, 10)
			if err != nil {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": false, "error": err.Error()})
			} else {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": true, "result": txt})
			}
		case "run_preset":
			preset, _ := args["preset"].(string)
			preset = strings.TrimSpace(preset)
			if preset == "" {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": false, "error": "缺少 preset"})
				continue
			}
			params := map[string]string{}
			if raw, ok := args["params"].(map[string]interface{}); ok {
				for k, v := range raw {
					switch t := v.(type) {
					case string:
						params[k] = t
					case float64:
						params[k] = fmt.Sprintf("%.0f", t)
					case bool:
						params[k] = fmt.Sprintf("%v", t)
					default:
						params[k] = fmt.Sprintf("%v", v)
					}
				}
			}
			tid, err := dc.CreatePresetTask(ctx, ip, preset, params)
			if err != nil {
				agg = append(agg, map[string]interface{}{"tool": name, "ok": false, "preset": preset, "error": err.Error()})
				continue
			}
			tv, err := dc.WaitTask(ctx, tid, cfg.Agent.TaskPollInterval, cfg.Agent.TaskTimeout)
			if err != nil {
				agg = append(agg, map[string]interface{}{
					"tool": name, "ok": false, "task_id": tid, "preset": preset, "error": err.Error(),
				})
				continue
			}
			out := tv.Output
			if cfg.Agent.MaxOutputChars > 0 && len(out) > cfg.Agent.MaxOutputChars {
				out = out[:cfg.Agent.MaxOutputChars] + fmt.Sprintf("\n... (截断，共 %d 字符，配置 agent.max_output_chars 可调)", len(tv.Output))
			}
			agg = append(agg, map[string]interface{}{
				"tool": name, "ok": true, "task_id": tid, "preset": preset,
				"status": tv.Status, "exit_code": tv.ExitCode, "msg": tv.Msg,
				"output": out,
			})
		default:
			agg = append(agg, map[string]interface{}{
				"tool": name, "ok": false, "error": "未知工具名，仅支持 list_presets、rag_search、run_preset",
			})
		}
	}
	return agg
}

// RunSessionWithTimeout 包装 context 超时（整次会话）。
func RunSessionWithTimeout(cfg *Root, ip, userQuestion string, sessionTimeout time.Duration, onTrace func(string)) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sessionTimeout)
	defer cancel()
	return RunSession(ctx, cfg, ip, userQuestion, onTrace)
}
