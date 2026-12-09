package chat

import (
	"encoding/json"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/app/session"
)

func TestMarkExpiredConfirmParts(t *testing.T) {
	live := UserConfirmPart("cf_live", "dangerous", nil)
	done := UserConfirmPart("cf_done", "dangerous", nil)
	done["status"] = "resolved"
	done["approved"] = true
	msgs := []*session.Message{{Role: "assistant", Parts: mustJSON([]map[string]any{live, done})}}

	// cf_live 不在 pending 里 → 标过期；已处理的 cf_done 不动。
	MarkExpiredConfirmParts(msgs, func(id string) bool { return false })
	var parts []map[string]any
	if err := json.Unmarshal(msgs[0].Parts, &parts); err != nil {
		t.Fatalf("parts: %v", err)
	}
	if parts[0]["expired"] != true {
		t.Fatalf("pending part should be expired: %#v", parts[0])
	}
	if parts[1]["expired"] != nil {
		t.Fatalf("resolved part must stay untouched: %#v", parts[1])
	}

	// pending 仍有效 → 不标记。
	msgs2 := []*session.Message{{Role: "assistant", Parts: mustJSON([]map[string]any{UserConfirmPart("cf_live", "dangerous", nil)})}}
	MarkExpiredConfirmParts(msgs2, func(id string) bool { return true })
	var parts2 []map[string]any
	_ = json.Unmarshal(msgs2[0].Parts, &parts2)
	if parts2[0]["expired"] != nil {
		t.Fatalf("live pending must not be expired: %#v", parts2[0])
	}
}

func TestConfirmStorePeek(t *testing.T) {
	store := NewConfirmStore(nil, 0)
	store.SavePending(&PendingConfirm{ConfirmID: "cf_peek"})
	if !store.Peek("cf_peek") {
		t.Fatal("peek should see pending")
	}
	if store.Peek("cf_missing") {
		t.Fatal("peek must not invent pending")
	}
	if store.Take("cf_peek") == nil {
		t.Fatal("take should consume")
	}
	if store.Peek("cf_peek") {
		t.Fatal("peek after take must be false")
	}
}
