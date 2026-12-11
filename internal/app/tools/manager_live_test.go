package tools

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// liveResult 一条实测记录（落盘便于事后比对）。
type liveResult struct {
	Tool      string `json:"tool"`
	Args      string `json:"args"`
	Err       string `json:"err"`
	Bytes     int    `json:"bytes"`
	Ms        int64  `json:"ms"`
	Preview   string `json:"preview"`
	FactList  int    `json:"list_len"`
	FactTotal any    `json:"total"`
	FactPage  any    `json:"page_size"`
}

// TestManagerToolsLive 用真实工具代码打真实管控面（43 集群 manage-service）。
// 需要环境变量：
//
//	MANAGER_LIVE_URL    管控面基址，例如 http://10.60.226.43:30897
//	MANAGER_LIVE_TOKEN  用户 JWT（MANAGER_TOKEN 为空时工具转发用户 JWT）
//
// 未设置则跳过，保证常规 go test 不依赖外部环境。
func TestManagerToolsLive(t *testing.T) {
	base := os.Getenv("MANAGER_LIVE_URL")
	tok := os.Getenv("MANAGER_LIVE_TOKEN")
	if base == "" || tok == "" {
		t.Skip("MANAGER_LIVE_URL / MANAGER_LIVE_TOKEN not set")
	}
	reg := NewRegistry()
	if !RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: base}) {
		t.Fatal("manager tools should register")
	}
	ctx := context.Background()
	tctx := &ToolContext{RawJWT: tok, UserID: "1"}

	// 先取一个真实 IP，用于 ip→agent_id 解析路径。
	out, err := reg.Execute(ctx, "manage_list_instances", json.RawMessage(`{"project_id":"1"}`), tctx)
	if err != nil {
		t.Fatalf("manage_list_instances: %v", err)
	}
	ip := firstIP(out)
	if ip == "" {
		t.Fatal("no instance ip found in manage_list_instances output")
	}

	steps := []struct{ tool, args string }{
		{"manage_list_projects", `{}`},
		{"manage_list_projects", `{"keyword":"k3s43"}`},
		{"manage_list_projects", `{"keyword":"NOSUCH_XYZ"}`},
		{"manage_list_projects", `{"keyword":"43 集群"}`},
		{"manage_list_instances", `{}`},
		{"manage_list_instances", `{"project_id":"1"}`},
		{"manage_list_instances", `{"project_id":"1","status":"blocked"}`},
		{"manage_list_instances", `{"project_id":"1","status":"allowed","page_size":"500"}`},
		{"manage_list_instances", `{"project_id":"1","keyword":"kylin"}`},
		{"manage_list_instances", `{"project_id":"999999"}`},
		{"manage_list_instances", `{"page_size":"abc"}`},
		{"manage_describe_instance", `{"ip":"` + ip + `"}`},
		{"manage_describe_instance", `{"ip":"10.255.255.254"}`},
		{"manage_describe_instance", `{}`},
		{"manage_list_instance_ips", `{"ip":"` + ip + `"}`},
		{"manage_list_instance_packages", `{"ip":"` + ip + `"}`},
		{"manage_list_instance_system_args", `{"ip":"` + ip + `"}`},
		{"manage_list_instance_patches", `{"agent_id":"355"}`},
		{"manage_list_metrics_meta", `{}`},
		{"manage_list_metrics_meta", `{"keyword":"cpu"}`},
	}

	results := make([]liveResult, 0, len(steps))
	for _, s := range steps {
		t0 := time.Now()
		text, err := reg.Execute(ctx, s.tool, json.RawMessage(s.args), tctx)
		ms := time.Since(t0).Milliseconds()
		r := liveResult{Tool: s.tool, Args: s.args, Bytes: len(text), Ms: ms}
		if err != nil {
			r.Err = err.Error()
		} else {
			r.Preview = preview(text, 220)
			r.FactList, r.FactTotal, r.FactPage = facts(text)
		}
		results = append(results, r)
		t.Logf("%-32s %-52s err=%v bytes=%d ms=%d list=%d total=%v page_size=%v",
			r.Tool, r.Args, r.Err, r.Bytes, r.Ms, r.FactList, r.FactTotal, r.FactPage)
	}
	if path := os.Getenv("MANAGER_LIVE_OUT"); path != "" {
		b, _ := json.MarshalIndent(results, "", "  ")
		_ = os.WriteFile(path, b, 0o644)
		t.Logf("report written to %s", path)
	}
}

// firstIP 从工具 JSON 输出里取第一个实例 IP。
func firstIP(out string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return ""
	}
	lst, _ := m["list"].([]any)
	for _, it := range lst {
		row, _ := it.(map[string]any)
		if s, ok := row["ip"].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// facts 抽取列表长度/总数/页大小三个关键事实。
func facts(text string) (int, any, any) {
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return 0, nil, nil
	}
	n := 0
	if lst, ok := m["list"].([]any); ok {
		n = len(lst)
	}
	return n, m["total"], m["page_size"]
}

// preview 截断预览。
func preview(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}
