package chat

import (
	"strings"
	"testing"

	"github.com/oagentkit/guardx/toolfail"
)

// TestDeniedObservationUsesSingleSource：许可拒绝回灌文案以 guardx/toolfail
// 的冻结观察为基底（副作用未施加——防模型误读为已执行），规则/原因只作
// 审计后缀；无细节时返回纯观察。
func TestDeniedObservationUsesSingleSource(t *testing.T) {
	base := toolfail.Observation(toolfail.NotAppliedApprovalDenied)
	if base == "" || !strings.Contains(base, "副作用未施加") {
		t.Fatalf("upstream observation missing or wording drift: %q", base)
	}
	got := deniedObservation("rule-1", "只读模式")
	if !strings.HasPrefix(got, base) {
		t.Fatalf("deny message must embed single-source observation, got %q", got)
	}
	if !strings.Contains(got, "rule-1") || !strings.Contains(got, "只读模式") {
		t.Fatalf("audit suffix lost: %q", got)
	}
	if pure := deniedObservation("", ""); pure != base {
		t.Fatalf("empty detail should be pure observation, got %q", pure)
	}
}

// TestIsToolFailureKeepsNotAppliedObservations：拒绝观察是排障证据，
// microcompact 的失败保留判据必须认得 toolfail 冻结措辞。
func TestIsToolFailureKeepsNotAppliedObservations(t *testing.T) {
	obs := toolfail.Observation(toolfail.NotAppliedApprovalDenied)
	if !isToolFailure(obs) {
		t.Fatalf("not-applied observation must be preserved by microcompact: %q", obs)
	}
	if isToolFailure("工具执行成功，返回 3 行") {
		t.Fatalf("successful result must not be classified as failure")
	}
}
