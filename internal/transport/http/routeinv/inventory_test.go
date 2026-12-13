package routeinv

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// update 重新生成清单（CI 不带此参数 = 比对模式，漂移即红）：
//
//	go test ./internal/transport/http/routeinv -run TestRoutesInventory -update
var update = flag.Bool("update", false, "重新生成 docs/routes.json")

const routesJSONRel = "docs/routes.json"

// repoRoot 由本文件位置推到仓库根（internal/transport/http/routeinv → 上 4 层）。
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller 失败")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(thisFile), "..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("解析仓库根失败: %v", err)
	}
	return root
}

// TestRoutesInventory 路由清单漂移检测：从真实路由树重新采集清单，与入库的
// docs/routes.json 逐字节比对；不一致 = 实际注册路由与清单脱节 = 判红。
func TestRoutesInventory(t *testing.T) {
	inv, err := Collect()
	if err != nil {
		t.Fatalf("采集路由清单失败: %v", err)
	}
	if inv.Summary.Total == 0 {
		t.Fatal("清单为空：注册流程未执行")
	}

	// #7 新增的案例路由必须在清单中（域 incident-cases / diagnosis-tasks 可见）。
	for _, domain := range []string{"incident-cases", "diagnosis-tasks", "sessions", "chat"} {
		if inv.Summary.ByDomain[domain] == 0 {
			t.Errorf("域 %q 不在清单中（新增路由未登记或 domainOf 缺规则）", domain)
		}
	}
	// 全量路由必须带 domain/auth/risk 标注，且取值在登记集合内。
	for _, r := range inv.Routes {
		if r.Domain == "" || r.Auth == "" || r.Risk == "" || r.Handler == "" {
			t.Errorf("route %s %s: 缺少标注: %+v", r.Method, r.Path, r)
		}
		switch r.Auth {
		case AuthPublic, AuthUser:
		default:
			t.Errorf("route %s %s: 非法鉴权取值 %q", r.Method, r.Path, r.Auth)
		}
		switch r.Risk {
		case RiskRead, RiskWrite:
		default:
			t.Errorf("route %s %s: 非法风险取值 %q", r.Method, r.Path, r.Risk)
		}
	}
	// 判据 1 的导出端点必须在清单里（防静默丢路由）。
	if !hasRoute(inv, "POST", "/api/v1/diagnosis-tasks/:id/export-case") {
		t.Error("export-case 路由不在清单中")
	}
	if !hasRoute(inv, "GET", "/api/v1/incident-cases/search") {
		t.Error("incident-cases/search 路由不在清单中")
	}

	payload, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		t.Fatalf("序列化清单失败: %v", err)
	}
	payload = append(payload, '\n')
	root := repoRoot(t)

	if *update {
		writeOrFatal(t, filepath.Join(root, routesJSONRel), payload)
		t.Logf("已重新生成 %s（共 %d 条路由）", routesJSONRel, inv.Summary.Total)
		return
	}

	routesPath := filepath.Join(root, routesJSONRel)
	want, err := os.ReadFile(routesPath)
	if err != nil {
		t.Fatalf("读取 %s 失败（首次生成请运行 -update）: %v", routesJSONRel, err)
	}
	if !bytes.Equal(payload, want) {
		t.Fatalf("%s 与实际注册路由漂移（新增/删除/属性变更未重新生成）。\n"+
			"修复：go test ./internal/transport/http/routeinv -run TestRoutesInventory -update\n"+
			"--- diff (want=入库清单, got=实际注册) ---\n%s",
			routesJSONRel, diffSummary(want, payload))
	}
}

func hasRoute(inv *Inventory, method, path string) bool {
	for _, r := range inv.Routes {
		if r.Method == method && r.Path == path {
			return true
		}
	}
	return false
}

func writeOrFatal(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写入 %s 失败: %v", path, err)
	}
}

// diffSummary 在无第三方依赖下给出可读的行级差异摘要（首处不同 + 计数）。
func diffSummary(want, got []byte) string {
	wl := strings.Split(string(want), "\n")
	gl := strings.Split(string(got), "\n")
	max := len(wl)
	if len(gl) > max {
		max = len(gl)
	}
	shown := 0
	var b strings.Builder
	for i := 0; i < max && shown < 20; i++ {
		w, g := "", ""
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			fmt.Fprintf(&b, "行 %d:\n  入库: %s\n  实际: %s\n", i+1, w, g)
			shown++
		}
	}
	if shown == 0 {
		b.WriteString("（内容长度不同但前 20 行一致，可能存在尾部差异）\n")
	}
	return b.String()
}
