package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/spillstore"
)

// TestReadSpillToolRoundtrip：hint 定位符（spill:<name>）→ 分页取回原文；
// 缺会话标识拒绝执行（不猜归属）。
func TestReadSpillToolRoundtrip(t *testing.T) {
	st := spillstore.New(t.TempDir())
	body := strings.Repeat("数据", 50)
	if err := st.Put("s1", "m9", body); err != nil {
		t.Fatal(err)
	}
	tool := &ReadSpillTool{Store: st}
	args := json.RawMessage(`{"name":"spill:m9"}`)
	got, err := tool.Execute(context.Background(), args, &ToolContext{SessionID: "s1"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type %T", got)
	}
	if m["content"] != body || m["eof"] != true {
		t.Fatalf("roundtrip mismatch: %+v", m)
	}
	// 裸文件名同样接受（模型可能剥前缀）。
	if _, err := tool.Execute(context.Background(),
		json.RawMessage(`{"name":"m9"}`), &ToolContext{SessionID: "s1"}); err != nil {
		t.Fatalf("bare name must work: %v", err)
	}
	// 缺会话标识拒绝执行。
	if _, err := tool.Execute(context.Background(), args, &ToolContext{}); err == nil {
		t.Fatal("missing session must be rejected")
	}
	// 跨会话读不到。
	if _, err := tool.Execute(context.Background(), args, &ToolContext{SessionID: "s2"}); err == nil {
		t.Fatal("cross-session read must fail")
	}
}

// TestRegisterReadSpillSkipsDisabled：存档面未装配时不注册（模型拿不到
// 恒失败的工具）。
func TestRegisterReadSpillSkipsDisabled(t *testing.T) {
	reg := NewRegistry()
	if RegisterReadSpill(reg, spillstore.New("")) {
		t.Fatal("disabled store must not register")
	}
	if RegisterReadSpill(reg, nil) {
		t.Fatal("nil store must not register")
	}
	if _, ok := reg.lookup("manage_read_spill"); ok {
		t.Fatal("manage_read_spill must not exist before enabled registration")
	}
	if !RegisterReadSpill(reg, spillstore.New(t.TempDir())) {
		t.Fatal("enabled store must register")
	}
	if _, ok := reg.lookup("manage_read_spill"); !ok {
		t.Fatal("manage_read_spill missing after registration")
	}
}
