package chat

import (
	"errors"
	"testing"
)

// 契约测试：控制台按 tool_call_id / result / success 合并工具卡，
// 老回放按 id / content / error(bool)。两组字段必须同时存在，
// 少一组就会退化成"工具卡红叉 false"或"回放看不到结果"。
func TestToolResultDataContract(t *testing.T) {
	ok := ToolResultData("call_1", "manage_list_projects", `{"list":[]}`, nil, 9)
	if ok["tool_call_id"] != "call_1" || ok["id"] != "call_1" {
		t.Fatalf("tool call id missing: %+v", ok)
	}
	if ok["success"] != true || ok["error"] != false {
		t.Fatalf("success semantics wrong: %+v", ok)
	}
	if ok["result"] != `{"list":[]}` || ok["content"] != `{"list":[]}` {
		t.Fatalf("result/content must mirror: %+v", ok)
	}
	if _, has := ok["error_message"]; has {
		t.Fatalf("ok path must not carry error_message: %+v", ok)
	}

	failed := ToolResultData("call_2", "manage_describe_instance", "boom", errors.New("upstream 502"), 120)
	if failed["success"] != false || failed["error"] != true {
		t.Fatalf("failed semantics wrong: %+v", failed)
	}
	if failed["error_message"] != "upstream 502" {
		t.Fatalf("error_message missing: %+v", failed)
	}

	denied := DeniedToolResultData("call_3", "restart", "被拒绝", "rule-1", "mode=readonly")
	if denied["denied"] != true || denied["success"] != false {
		t.Fatalf("denied semantics wrong: %+v", denied)
	}
	if denied["error_message"] != "工具调用被许可策略拒绝" || denied["rule_id"] != "rule-1" {
		t.Fatalf("denied audit fields missing: %+v", denied)
	}
}
