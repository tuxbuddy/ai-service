package chat

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/oekit/gormx/sqlitedrv"

	"github.com/tuxbuddy/ai-service/internal/app/llm"
	"github.com/tuxbuddy/ai-service/internal/app/logstore"
	"github.com/tuxbuddy/ai-service/internal/app/session"
	"github.com/tuxbuddy/ai-service/internal/app/tools"
	"github.com/tuxbuddy/ai-service/internal/conf"
	"github.com/tuxbuddy/ai-service/internal/repo/db"
)

// writeTool 有副作用语义的测试工具（非只读）。
type writeTool struct{}

func (writeTool) Name() string        { return "write_thing" }
func (writeTool) Description() string { return "写入测试" }
func (writeTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (writeTool) Execute(_ context.Context, _ json.RawMessage, _ *tools.ToolContext) (any, error) {
	return "written", nil
}

// needConfirmTool 自报 NeedsConfirm（→ Capability.AlwaysAsk）的测试工具。
type needConfirmTool struct{}

func (needConfirmTool) Name() string        { return "confirm_thing" }
func (needConfirmTool) Description() string { return "需确认" }
func (needConfirmTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (needConfirmTool) NeedsConfirm(json.RawMessage) bool { return true }
func (needConfirmTool) Execute(_ context.Context, _ json.RawMessage, _ *tools.ToolContext) (any, error) {
	return "confirmed", nil
}

func newGateFixture(t *testing.T, pg conf.PermgateConfig) (*Service, *session.Store) {
	t.Helper()
	g, err := sqlitedrv.Open("file:" + filepath.Join(t.TempDir(), "t.db") + "?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.DB = g
	if err := db.AutoMigrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.DB = nil })

	reg := tools.NewRegistry()
	reg.Register(writeTool{})
	reg.Register(needConfirmTool{})

	cfg := &conf.Config{}
	cfg.LLM.BaseURL = "http://127.0.0.1:1/v1" // 仅构造注册表，不拨号
	cfg.LLM.Model = "m"
	cfg.Permgate = pg
	store := session.NewStore()
	svc, err := NewService(store, logstore.NewStore(), reg, cfg, "")
	if err != nil {
		t.Fatalf("new service: %v", err)
	}
	return svc, store
}

// llmToolCall 构造测试用工具调用。
func llmToolCall(name, args string) llm.ToolCall {
	return llm.ToolCall{ID: "c1", Type: "function",
		Function: llm.FunctionCall{Name: name, Arguments: args}}
}

// TestPermgateZeroConfigKeepsLegacySemantics：零值配置跳过判定链——
// 普通工具默认放行，仅 NeedsConfirm 自报的工具才问（原语义保留）。
func TestPermgateZeroConfigKeepsLegacySemantics(t *testing.T) {
	svc, _ := newGateFixture(t, conf.PermgateConfig{})
	sess := &session.Session{SessionID: "s1", UserID: "u1"}
	tc := llmToolCall("write_thing", "{}")
	verdict, _, _ := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict != verdictAllow {
		t.Fatalf("zero-config write tool should allow, got %v", verdict)
	}
	tc2 := llmToolCall("confirm_thing", "{}")
	verdict, confirmID, _ := svc.checkConfirm(context.Background(), tc2, sess, &tools.ToolContext{})
	if verdict != verdictAsk || confirmID == "" {
		t.Fatalf("NeedsConfirm tool should ask, got %v id=%q", verdict, confirmID)
	}
}

// TestPermgateDenyRule：配置 deny 规则 → 拒绝不执行。
func TestPermgateDenyRule(t *testing.T) {
	svc, _ := newGateFixture(t, conf.PermgateConfig{
		Mode: "default",
		Rules: conf.PermgateRulesConfig{
			Deny: []conf.PermgateRuleConfig{{Tool: "write_thing"}},
		},
	})
	sess := &session.Session{SessionID: "s1", UserID: "u1"}
	tc := llmToolCall("write_thing", "{}")
	verdict, _, dec := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict != verdictDeny {
		t.Fatalf("deny rule should deny, got %v", verdict)
	}
	if dec.Behavior != "deny" || dec.Reason == "" {
		t.Fatalf("decision should carry deny reason: %+v", dec)
	}
}

// TestPermgateProjectAskBeatsSessionKey：配置级 ask 规则每次都要问——
// 会话钥匙不绕过运维配置（permgate 判定顺序：project ask 段先于兜底的
// 会话授权段，配置不失效）。
func TestPermgateProjectAskBeatsSessionKey(t *testing.T) {
	svc, store := newGateFixture(t, conf.PermgateConfig{
		Mode: "default",
		Rules: conf.PermgateRulesConfig{
			Ask: []conf.PermgateRuleConfig{{Tool: "write_thing"}},
		},
	})
	sess := &session.Session{SessionID: "s1", UserID: "u1"}
	if err := store.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	tc := llmToolCall("write_thing", `{"k":"v"}`)

	verdict, confirmID, _ := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict != verdictAsk || confirmID == "" {
		t.Fatalf("project ask rule should ask, got %v id=%q", verdict, confirmID)
	}
	if _, err := svc.ResolveConfirm(context.Background(), confirmID, ConfirmDecision{Approved: true}, &UserContext{UserID: "u1"}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	verdict2, _, _ := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict2 != verdictAsk {
		t.Fatalf("project ask must keep asking after approval, got %v", verdict2)
	}
}

// TestPermgateAlwaysAskSessionKey：工具自报 AlwaysAsk（NeedsConfirm）→
// 挂起 → 批准 → 会话钥匙生效（本会话同类放行）。
func TestPermgateAlwaysAskSessionKey(t *testing.T) {
	// 需要非零配置启用判定链（subject_keys 任一项即可）。
	svc, store := newGateFixture(t, conf.PermgateConfig{
		Mode:        "default",
		SubjectKeys: []string{"command"},
	})
	sess := &session.Session{SessionID: "s1", UserID: "u1"}
	if err := store.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	tc := llmToolCall("confirm_thing", `{}`)

	verdict, confirmID, _ := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict != verdictAsk || confirmID == "" {
		t.Fatalf("AlwaysAsk tool should ask, got %v id=%q", verdict, confirmID)
	}
	if _, err := svc.ResolveConfirm(context.Background(), confirmID, ConfirmDecision{Approved: true}, &UserContext{UserID: "u1"}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	verdict2, _, _ := svc.checkConfirm(context.Background(), tc, sess, &tools.ToolContext{})
	if verdict2 != verdictAllow {
		t.Fatalf("session key should allow after approval on AlwaysAsk path, got %v", verdict2)
	}
}

// TestPermgateDispatchUnwrap：guardx v0.33.0 派发器解包单源——复合命令
// （sudo/bash -c 前缀派发链 + 选项间夹裸 operand）拆段后内层段可见，
// deny 内容规则不再对嵌套段落空（permgate #241 红利验证）。
func TestPermgateDispatchUnwrap(t *testing.T) {
	svc, _ := newGateFixture(t, conf.PermgateConfig{
		Mode: "default",
		Rules: conf.PermgateRulesConfig{
			Deny: []conf.PermgateRuleConfig{{Tool: "shell", Content: "rm -rf:*"}},
		},
	})
	sess := &session.Session{SessionID: "s1", UserID: "u1"}

	// 直接调用：整段前缀命中。
	tc1 := llmToolCall("shell", "rm -rf /var/data")
	if v, _, _ := svc.checkConfirm(context.Background(), tc1, sess, &tools.ToolContext{}); v != verdictDeny {
		t.Fatalf("direct rm -rf should deny, got %v", v)
	}
	// 复合派发：sudo bash -c 包裹——解包后内层 rm 段仍须命中 deny。
	tc2 := llmToolCall("shell", `sudo bash -c 'rm -rf /var/data'`)
	if v, _, dec := svc.checkConfirm(context.Background(), tc2, sess, &tools.ToolContext{}); v != verdictDeny {
		t.Fatalf("dispatched rm -rf should deny after UnwrapDispatch, got %v (dec=%+v)", v, dec)
	}
}
