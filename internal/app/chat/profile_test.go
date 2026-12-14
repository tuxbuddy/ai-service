package chat

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/profile"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/skills"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
)

// mustCreateProfile 建 Profile（fixture 内）。
func mustCreateProfile(t *testing.T, svc *Service, p *profile.Profile) {
	t.Helper()
	if svc.profiles == nil || !svc.profiles.Available() {
		t.Fatal("fixture must provide profile store")
	}
	if err := svc.profiles.Create(context.Background(), p); err != nil {
		t.Fatalf("create profile %s: %v", p.Name, err)
	}
}

// TestProfileSessionBinding 会话绑定（issue #4）：首问携带即绑定、后续携带
// 即改绑、未携带沿用现绑定；不存在/坏词形的 Profile 拒收。
func TestProfileSessionBinding(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"答"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	mustCreateProfile(t, svc, &profile.Profile{Name: "linux", DisplayName: "Linux Agent"})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 首问携带 → 绑定。
	out, sid, err := svc.Stream(ctx, &ChatRequest{
		Profile:  "linux",
		Messages: []ClientMessage{{Role: "user", Content: "q1"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("bind stream: %v", err)
	}
	for range out {
	}
	sess, err := svc.sessions.GetSession(ctx, sid)
	if err != nil || sess.ProfileName != "linux" {
		t.Fatalf("session profile: %q err=%v", sess.ProfileName, err)
	}

	// 未携带 → 沿用现绑定。
	out2, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: sid,
		Messages:  []ClientMessage{{Role: "user", Content: "q2"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("keep stream: %v", err)
	}
	for range out2 {
	}
	if sess, _ := svc.sessions.GetSession(ctx, sid); sess.ProfileName != "linux" {
		t.Fatalf("binding must persist: %q", sess.ProfileName)
	}

	// 携带另一合法 Profile → 改绑。
	mustCreateProfile(t, svc, &profile.Profile{Name: "network"})
	out3, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: sid,
		Profile:   "network",
		Messages:  []ClientMessage{{Role: "user", Content: "q3"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("rebind stream: %v", err)
	}
	for range out3 {
	}
	if sess, _ := svc.sessions.GetSession(ctx, sid); sess.ProfileName != "network" {
		t.Fatalf("rebind: %q", sess.ProfileName)
	}

	// 不存在 / 坏词形 → 拒收（fail-fast，不静默绑空）。
	if _, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: sid, Profile: "ghost",
		Messages: []ClientMessage{{Role: "user", Content: "x"}},
	}, &UserContext{UserID: "u1"}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("ghost profile must be rejected: %v", err)
	}
	if _, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: sid, Profile: "Bad Name",
		Messages: []ClientMessage{{Role: "user", Content: "x"}},
	}, &UserContext{UserID: "u1"}); err == nil || !strings.Contains(err.Error(), "invalid profile") {
		t.Fatalf("bad name must be rejected: %v", err)
	}
}

// TestProfileToolsetDeny 两引擎：Profile 黑名单/白名单在执行面硬拒绝——
// 工具不执行、事件标 denied、拒绝理由带 profile 标记。
func TestProfileToolsetDeny(t *testing.T) {
	script := toolRoundScript()
	cases := []struct {
		name  string
		apply func(p *profile.Profile)
	}{
		{"deny", func(p *profile.Profile) { p.ToolsetDeny = []string{"echo"} }},
		{"allow-excludes", func(p *profile.Profile) { p.ToolsetAllow = []string{"memory_search"} }},
	}
	for _, tc := range cases {
		forEachEngine(t, func(t *testing.T, engine string) {
			svc, _ := newFixtureEngine(t, engine, script)
			p := &profile.Profile{Name: "locked"}
			tc.apply(p)
			mustCreateProfile(t, svc, p)

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			out, sid, err := svc.Stream(ctx, &ChatRequest{
				Profile:  "locked",
				Messages: []ClientMessage{{Role: "user", Content: "测试输入"}},
			}, &UserContext{UserID: "u1"})
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			_, byType := collectEvents(out)
			if got := doneReason(byType); got != "stop" {
				t.Fatalf("[%s/%s] finish=%q, want stop（拒绝后模型仍收敛）", tc.name, engine, got)
			}
			results := byType[EventToolResult]
			if len(results) != 1 {
				t.Fatalf("[%s/%s] tool_result count=%d", tc.name, engine, len(results))
			}
			if results[0]["denied"] != true {
				t.Fatalf("[%s/%s] tool must be denied: %+v", tc.name, engine, results[0])
			}
			reason, _ := results[0]["reason"].(string)
			if !strings.Contains(reason, "profile toolset") {
				t.Fatalf("[%s/%s] denial reason: %q", tc.name, engine, reason)
			}
			// 工具未执行：落库的工具结果不含回显内容。
			for _, m := range listMessages(t, svc, sid) {
				if m.Role == "tool" && strings.Contains(m.Content, "echoed") {
					t.Fatalf("[%s/%s] denied tool must not execute: %+v", tc.name, engine, m)
				}
			}
		})
	}
}

// TestProfileSkillsSubset 技能子集：Profile 声明的技能注入系统提示，
// 未声明的不注入；未绑定 = 缺省面逐字节不变。
func TestProfileSkillsSubset(t *testing.T) {
	svc, _ := newFixture(t, nil)
	svc.SetSkills([]*skills.Skill{
		{Name: "disk-cleanup", Type: "always", Description: "磁盘清理", Content: "DISK_CLEANUP_BODY"},
		{Name: "net-diag", Type: "always", Description: "网络诊断", Content: "NET_DIAG_BODY"},
		{Name: "manual-ops", Type: "manual", Description: "手动运维", Content: "MANUAL_OPS_BODY"},
	})

	joined := func(blocks []llm.Message) string {
		var b strings.Builder
		for _, m := range blocks {
			b.WriteString(m.Content)
			b.WriteString("\n")
		}
		return b.String()
	}

	// 缺省面：与 NewService 构建的 sysBlocks 逐字节一致（现有测试不回归）。
	if got := svc.sysBlocksFor(nil); len(got) != len(svc.sysBlocks) {
		t.Fatalf("default blocks changed: %d vs %d", len(got), len(svc.sysBlocks))
	}
	for i, b := range svc.sysBlocksFor(nil) {
		if b.Content != svc.sysBlocks[i].Content {
			t.Fatalf("default block %d drifted", i)
		}
	}
	// fixture 未传 alwaysSkills → 缺省面无技能段（技能面由 NewService 的
	// alwaysSkills 参数决定；SetSkills 只服务 Profile 子集的引用面）。
	if def := joined(svc.sysBlocks); strings.Contains(def, "DISK_CLEANUP_BODY") {
		t.Fatalf("default prompt must not pick up SetSkills: %q", def)
	}

	// 子集：只注入声明的技能（含 manual 型——Profile 声明即装载）。
	sub := &profile.Profile{Name: "linux", Skills: []string{"disk-cleanup", "manual-ops"}}
	got := joined(svc.sysBlocksFor(sub))
	if !strings.Contains(got, "DISK_CLEANUP_BODY") || !strings.Contains(got, "MANUAL_OPS_BODY") {
		t.Fatalf("subset must carry declared skills: %q", got)
	}
	if strings.Contains(got, "NET_DIAG_BODY") {
		t.Fatalf("subset must not carry undeclared skill: %q", got)
	}

	// 系统提示覆盖：身份段被 Profile 声明替换。
	withPrompt := &profile.Profile{Name: "kubernetes", SystemPrompt: "你是 K8s 调度诊断专家。"}
	got = joined(svc.sysBlocksFor(withPrompt))
	if !strings.Contains(got, "K8s 调度诊断专家") {
		t.Fatalf("system prompt override missing: %q", got)
	}

	// 未安装的技能名跳过（宿主有清单时子集不静默回退全量）。
	ghost := &profile.Profile{Name: "g", Skills: []string{"ghost-skill"}}
	if strings.Contains(joined(svc.sysBlocksFor(ghost)), "DISK_CLEANUP_BODY") {
		t.Fatal("unknown skill must not fall back to full prompt")
	}
}

// TestProfileOverrides 预算/时限/模型/策略覆盖（0/空 = 沿用配置——
// profile 只收窄不放行）。
func TestProfileOverrides(t *testing.T) {
	svc, _ := newFixture(t, nil)

	// 缺省面。
	if b := svc.budgetFor(nil); b.MaxRounds != svc.budget.MaxRounds || b.MaxToolCalls != svc.budget.MaxToolCalls {
		t.Fatalf("default budget drifted: %+v", b)
	}
	if d := svc.deadlineFor(nil); d != svc.deadline {
		t.Fatalf("default deadline drifted: %v", d)
	}

	// 覆盖面。
	p := &profile.Profile{Name: "tight", MaxToolHops: 2, MaxToolCalls: 5, SessionDeadlineSec: 90}
	if b := svc.budgetFor(p); b.MaxRounds != 2 || b.MaxToolCalls != 5 {
		t.Fatalf("budget override: %+v", b)
	}
	if d := svc.deadlineFor(p); d != 90*time.Second {
		t.Fatalf("deadline override: %v", d)
	}

	// 模型提示：注册名命中 / 未注册 fail-fast。
	if _, err := svc.llmClientFor(&ChatRequest{}, &profile.Profile{Model: "default"}); err != nil {
		t.Fatalf("profile model hint: %v", err)
	}
	if _, err := svc.llmClientFor(&ChatRequest{}, &profile.Profile{Model: "no-such"}); err == nil {
		t.Fatal("unknown profile model must fail fast")
	}
	// 请求显式 model 压过 Profile 提示。
	if _, err := svc.llmClientFor(&ChatRequest{Model: "default"}, &profile.Profile{Model: "no-such"}); err != nil {
		t.Fatalf("explicit model must win: %v", err)
	}

}

// TestProfilePolicyCheckConfirm 策略覆盖进判定链：Profile 黑名单命中的
// 工具直接 verdictDeny（执行面硬边界，与工具集黑名单同词面）。
func TestProfilePolicyCheckConfirm(t *testing.T) {
	svc, _ := newFixture(t, nil)
	svc.registry.Register(&confirmTool{})
	ctx := withProfile(context.Background(), &profile.Profile{
		Name:   "locked",
		Policy: profile.ProfilePolicy{Deny: []string{"dangerous"}},
	})
	verdict, _, dec := svc.checkConfirm(ctx, llm.ToolCall{
		Function: llm.FunctionCall{Name: "dangerous", Arguments: "{}"},
	}, &session.Session{SessionID: "s1"}, &tools.ToolContext{SessionID: "s1"})
	if verdict != verdictDeny {
		t.Fatalf("policy deny must deny, got %v (%+v)", verdict, dec)
	}
	// 未列入的工具走零值分支（issue #10 收敛）：echo 显式低危 → 放行；
	// 名单覆盖只裁 deny/allow，不改风险级分档。
	verdict, _, _ = svc.checkConfirm(ctx, llm.ToolCall{
		Function: llm.FunctionCall{Name: "echo", Arguments: "{}"},
	}, &session.Session{SessionID: "s1"}, &tools.ToolContext{SessionID: "s1"})
	if verdict != verdictAllow {
		t.Fatalf("unlisted low-risk tool must pass, got %v", verdict)
	}
	// 缺省（无 Profile）：确认工具照常 ask。
	verdict, _, _ = svc.checkConfirm(context.Background(), llm.ToolCall{
		Function: llm.FunctionCall{Name: "dangerous", Arguments: "{}"},
	}, &session.Session{SessionID: "s1"}, &tools.ToolContext{SessionID: "s1"})
	if verdict != verdictAsk {
		t.Fatalf("default behavior must ask for NeedsConfirm tool, got %v", verdict)
	}
}

// TestProfileThreeProfilesRunthrough 验收：至少 3 类 Profile（Linux /
// Kubernetes / Network）配置定义并跑通——建、列、绑定、完成一轮对话。
func TestProfileThreeProfilesRunthrough(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"诊断完成"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	defs := []*profile.Profile{
		{Name: "linux", DisplayName: "Linux Agent", Description: "CPU、内存、磁盘、进程诊断",
			SystemPrompt: "你是 Linux 诊断专家。", Skills: []string{"disk-cleanup"},
			ToolsetAllow: []string{"echo"}, Policy: profile.ProfilePolicy{Mode: "readonly"}},
		{Name: "kubernetes", DisplayName: "Kubernetes Agent", Description: "Pod、Node、Service、调度诊断",
			ToolsetDeny: []string{"dangerous"}, MaxToolHops: 6},
		{Name: "network", DisplayName: "Network Agent", Description: "DNS、TCP、MTU、路由及连通性诊断",
			Model: "default", SessionDeadlineSec: 600},
	}
	for _, p := range defs {
		mustCreateProfile(t, svc, p)
	}
	list, err := svc.profiles.List(context.Background())
	if err != nil || len(list) != 3 {
		t.Fatalf("list: %d %v", len(list), err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, sid, err := svc.Stream(ctx, &ChatRequest{
		Profile:  "kubernetes",
		Messages: []ClientMessage{{Role: "user", Content: "pod 为什么 Pending"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("runthrough stream: %v", err)
	}
	_, byType := collectEvents(out)
	if got := doneReason(byType); got != "stop" {
		t.Fatalf("finish=%q, want stop", got)
	}
	sess, err := svc.sessions.GetSession(ctx, sid)
	if err != nil || sess.ProfileName != "kubernetes" {
		t.Fatalf("bound session: %+v err=%v", sess, err)
	}
}

// TestProfileDeletedFallback 删除绑定的 Profile → 会话回落缺省行为
// （不阻断对话——Profile 是增强面不是准入面）。
func TestProfileDeletedFallback(t *testing.T) {
	svc, _ := newFixture(t, []string{
		`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n",
		"data: [DONE]\n\n",
	})
	mustCreateProfile(t, svc, &profile.Profile{Name: "temp", SystemPrompt: "临时身份"})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, sid, err := svc.Stream(ctx, &ChatRequest{
		Profile:  "temp",
		Messages: []ClientMessage{{Role: "user", Content: "q"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	for range out {
	}
	if err := svc.profiles.Delete(ctx, "temp"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	out2, _, err := svc.Stream(ctx, &ChatRequest{
		SessionID: sid,
		Messages:  []ClientMessage{{Role: "user", Content: "q2"}},
	}, &UserContext{UserID: "u1"})
	if err != nil {
		t.Fatalf("fallback stream must not fail: %v", err)
	}
	_, byType := collectEvents(out2)
	if got := doneReason(byType); got != "stop" {
		t.Fatalf("fallback finish=%q", got)
	}
	if p := svc.activeProfile(ctx, &session.Session{ProfileName: "temp"}); p != nil {
		t.Fatalf("deleted profile must fall back to nil, got %+v", p)
	}
}
