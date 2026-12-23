package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// 主机列表工具：默认查全部可见主机，带 project_id 时走项目实例接口，并解包信封 data。
func TestListInstancesToolPathAndUnwrap(t *testing.T) {
	var gotPath, gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agents", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":1,"hostname":"node-a","status":"allowed"}],"total":1}}`))
	})
	mux.HandleFunc("/api/v1/projects/7/instances", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":2,"hostname":"node-b"}],"total":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg := NewRegistry()
	if ok := RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL}); !ok {
		t.Fatal("manager tools should register")
	}

	out, err := reg.Execute(context.Background(), "manage_list_instances",
		json.RawMessage(`{"status":"allowed","keyword":"node a","page_size":"5000"}`),
		&ToolContext{RawJWT: "user-jwt"})
	if err != nil {
		t.Fatalf("execute all: %v", err)
	}
	if containsStr(out, "node-a") == false {
		t.Fatalf("unexpected output: %s", out)
	}
	if gotAuth != "Bearer user-jwt" {
		t.Fatalf("user JWT should be forwarded, got %q", gotAuth)
	}
	// page_size 超上限按服务端钳制值发出（issue #15：maxPageSize=100）。
	if gotPath != "/api/v1/agents?page=1&page_size=100&status=allowed&keyword=node+a" {
		t.Fatalf("unexpected all-instances path: %s", gotPath)
	}

	out, err = reg.Execute(context.Background(), "manage_list_instances",
		json.RawMessage(`{"project_id":"7"}`), &ToolContext{RawJWT: "user-jwt"})
	if err != nil {
		t.Fatalf("execute project: %v", err)
	}
	if containsStr(out, "node-b") == false {
		t.Fatalf("unexpected project output: %s", out)
	}
	if gotPath != "/api/v1/projects/7/instances?page=1&page_size=50" {
		t.Fatalf("unexpected project path: %s", gotPath)
	}

	// 未显式给 project_id 时沿用控制台当前项目（ToolContext.ProjectID）。
	if _, err = reg.Execute(context.Background(), "manage_list_instances",
		json.RawMessage(`{}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "7"}); err != nil {
		t.Fatalf("execute ctx project: %v", err)
	}
	if gotPath != "/api/v1/projects/7/instances?page=1&page_size=50" {
		t.Fatalf("unexpected ctx project path: %s", gotPath)
	}
}

// 实例列表工具输出收敛：只留精简字段 + summary 在线/封禁计数，避免 23 台主机
// 的 29 字段原对象超过 16KB 被截成 9 条预览（2026-12-15 实测 issue #12 回归）。
func TestListInstancesToolCompactsAndSummarizes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/1/instances", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[
			{"id":1,"hostname":"h1","ip":"10.0.0.1","status":"allowed","online":"online","agent_version":"0.2.6","os_name":"Kylin","arch":"aarch64","project_id":1,"last_seen_at":"2026-12-15T07:30:00Z","mac":"34:73:79:95:df:24","sn":"BIGSN1234567890","memory_kb":1055765816,"disk_kb":3857968620,"business_level1":"sysom 虚拟化宿主机","token_revoked":false,"agent_uuid":"a2d4ad11e6f845d39f08c01805e25ac5"},
			{"id":2,"hostname":"h2","ip":"10.0.0.2","status":"allowed","online":"offline","agent_version":"0.2.6","os_name":"Kylin","arch":"aarch64","project_id":1,"last_seen_at":"2026-12-15T06:30:00Z"},
			{"id":3,"hostname":"h3","ip":"10.0.0.3","status":"blocked","online":"offline","agent_version":"0.1.1","os_name":"Kylin","arch":"aarch64","project_id":1,"last_seen_at":"2026-12-14T06:30:00Z"}
		],"total":3,"page":1,"page_size":50}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	tool := &ManagerListInstancesTool{Client: NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv.URL})}
	got, err := tool.Execute(context.Background(), json.RawMessage(`{"project_id":"1"}`), &ToolContext{RawJWT: "jwt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("output type %T, want map", got)
	}
	sum, _ := m["summary"].(map[string]any)
	if sum["scope"] != "all_matched" || sum["online"] != 1 || sum["offline"] != 2 || sum["blocked"] != 1 || sum["total"] != float64(3) {
		t.Fatalf("unexpected summary: %#v", sum)
	}
	rows, _ := m["list"].([]map[string]any)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if _, has := rows[0]["mac"]; has {
		t.Fatalf("compact row should drop bulky fields, got %#v", rows[0])
	}
	raw, _ := json.Marshal(got)
	if len(raw) > 2000 {
		t.Fatalf("compact output too large: %d bytes", len(raw))
	}
	// 分页未取全时 scope 必须是 current_page，不能把当前页计数冒充全量。
	mux2 := http.NewServeMux()
	mux2.HandleFunc("/api/v1/projects/1/instances", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"list":[{"id":1,"hostname":"h1","online":"online","status":"allowed"}],"total":23}}`))
	})
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	tool2 := &ManagerListInstancesTool{Client: NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv2.URL})}
	got2, err := tool2.Execute(context.Background(), json.RawMessage(`{"project_id":"1"}`), &ToolContext{RawJWT: "jwt"})
	if err != nil {
		t.Fatalf("execute partial: %v", err)
	}
	sum2 := got2.(map[string]any)["summary"].(map[string]any)
	if sum2["scope"] != "current_page" {
		t.Fatalf("partial page scope = %v, want current_page", sum2["scope"])
	}
}

// 项目列表工具：关键字需要编码，并返回可见项目。
func TestListProjectsTool(t *testing.T) {
	var gotPath string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"list":[{"id":1,"name":"43集群"}],"total":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	reg := NewRegistry()
	RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL})
	out, err := reg.Execute(context.Background(), "manage_list_projects",
		json.RawMessage(`{"keyword":"43 集群"}`), &ToolContext{RawJWT: "jwt"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "43集群") {
		t.Fatalf("unexpected output: %s", out)
	}
	if gotPath != "/api/v1/projects?page=1&page_size=100&keyword=43+%E9%9B%86%E7%BE%A4" {
		t.Fatalf("unexpected path: %s", gotPath)
	}
}

func TestClampInt(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", 50}, {"abc", 50}, {"0", 1}, {"9999", 500}, {"120", 120},
	}
	for _, tc := range cases {
		if got := clampInt(tc.raw, 50, 1, 500); got != tc.want {
			t.Fatalf("clampInt(%q)=%d want %d", tc.raw, got, tc.want)
		}
	}
}

// 主机业务归属摘要工具：项目取当前上下文、透传用户 JWT、缺项目上下文时拒绝。
func TestGetAssetContextTool(t *testing.T) {
	var gotPath, gotAuth string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/projects/7/instances/42/asset-context", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.RequestURI(), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"agent_id":"42","resource_id":"host-a","cluster_id":"5","project_name":"平台部","environment":"生产","state":"linked","applications":[{"name":"订单服务","owners":[]}],"recent_changes":[]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	reg := NewRegistry()
	if ok := RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL}); !ok {
		t.Fatal("manager tools should register")
	}
	out, err := reg.Execute(context.Background(), "manage_get_instance_asset_context",
		json.RawMessage(`{"agent_id":"42"}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "7"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !containsStr(out, "订单服务") || !containsStr(out, "linked") {
		t.Fatalf("unexpected output: %s", out)
	}
	if gotPath != "/api/v1/projects/7/instances/42/asset-context" || gotAuth != "Bearer user-jwt" {
		t.Fatalf("path/auth = %q %q", gotPath, gotAuth)
	}
	// 缺少项目上下文时拒绝，不跨项目猜测。
	if _, err = reg.Execute(context.Background(), "manage_get_instance_asset_context",
		json.RawMessage(`{"agent_id":"42"}`), &ToolContext{RawJWT: "user-jwt"}); err == nil {
		t.Fatal("missing project accepted")
	}
	// 显式 project_id 优先于上下文。
	if _, err = reg.Execute(context.Background(), "manage_get_instance_asset_context",
		json.RawMessage(`{"project_id":"7","agent_id":"42"}`), &ToolContext{RawJWT: "user-jwt", ProjectID: "99"}); err != nil {
		t.Fatalf("explicit project: %v", err)
	}
}

// issue #15 契约：page_size 描述必须与服务端真实钳制一致——manage-service
// maxPageSize=100（internal/app/agent/service.go normalizePaging；/api/v1/agents
// 与 /api/v1/projects/:id/instances 两路同源）。manage-service 是独立 Go 模块、
// 不可从本模块导入常量，故按其源码字面断言；服务端若改上限，本测试失败即提醒
// 同步描述（防手写漂移）。
func TestListInstancesPageSizeDescriptionMatchesServerClamp(t *testing.T) {
	tool := &ManagerListInstancesTool{}
	// SchemaObject 形态：{"type":"object","properties":{"page_size":{...}}}。
	var params struct {
		Properties struct {
			PageSize struct {
				Type        string `json:"type"`
				Description string `json:"description"`
			} `json:"page_size"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tool.Parameters(), &params); err != nil {
		t.Fatalf("parse parameters: %v", err)
	}
	desc := params.Properties.PageSize.Description
	if !strings.Contains(desc, "默认 50") {
		t.Fatalf("page_size 描述应保留工具侧默认 50: %q", desc)
	}
	if !strings.Contains(desc, "最大 100") {
		t.Fatalf("page_size 描述必须写服务端钳制上限 100（issue #15）: %q", desc)
	}
	if strings.Contains(desc, "500") {
		t.Fatalf("page_size 描述不应再写已废弃的 500: %q", desc)
	}
}

// 组合部署使用内部地址时可用，独立部署显式清空地址时不注册。
func TestManagerToolsRegistration(t *testing.T) {
	reg := NewRegistry()
	if RegisterManagerTools(reg, &conf.IntegrationConfig{}) || len(reg.Names()) != 0 {
		t.Fatal("empty manager URL must leave the registry untouched")
	}
	if !RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: "http://manage-service:18080"}) {
		t.Fatal("manager tools not registered")
	}
	for _, name := range []string{"manage_list_projects", "manage_list_instances", "manage_get_instance_asset_context"} {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("missing tool %s", name)
		}
	}
}

// 通过与线上相同的工具注册和用户委托路径，覆盖单页边界、小服务端页长和长列表续查。
func TestProjectListPagination(t *testing.T) {
	for _, tc := range []struct{ total, size, calls int }{
		{0, 100, 1}, {100, 100, 1}, {101, 100, 2}, {205, 100, 3}, {101, 40, 3}, {620, 100, 0}, {620, 40, 0},
	} {
		t.Run(fmt.Sprintf("%d_size_%d", tc.total, tc.size), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/api/v1/projects" || q.Get("keyword") != "研发 & QA" || r.Header.Get("Authorization") != "Bearer delegated" {
					t.Errorf("unexpected request: %s", r.URL)
				}
				page, _ := strconv.Atoi(q.Get("page"))
				requested, _ := strconv.Atoi(q.Get("page_size"))
				if page <= 0 || requested <= 0 || requested > 100 {
					t.Errorf("invalid paging: %s", r.URL)
					w.WriteHeader(400)
					return
				}
				size := min(tc.size, requested)
				calls.Add(1)
				list := make([]any, 0, size)
				for i := (page-1)*size + 1; i <= min(page*size, tc.total); i++ {
					list = append(list, map[string]any{"id": i, "name": fmt.Sprintf("研发-%d", i), "my_role": "member", "description": strings.Repeat("x", 300)})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"list": list, "total": tc.total, "page": page, "page_size": size}})
			}))
			defer srv.Close()
			reg := NewRegistry()
			if !RegisterManagerTools(reg, &conf.IntegrationConfig{ManagerBaseURL: srv.URL}) {
				t.Fatal("manager tools not registered")
			}
			got := 0
			for attempt := 0; ; attempt++ {
				if attempt >= 10 {
					t.Fatal("pagination did not terminate")
				}
				args, _ := json.Marshal(map[string]any{"keyword": " 研发 & QA ", "offset": got})
				raw, err := reg.Execute(context.Background(), "manage_list_projects", args, &ToolContext{RawJWT: "delegated"})
				if err != nil {
					t.Fatal(err)
				}
				if len(raw) > 16000 {
					t.Fatalf("tool reply exceeds chat limit: %d", len(raw))
				}
				var result struct {
					List []struct {
						ID   int
						Name string
					}
					Offset, Total, Returned int
					Next                    int `json:"next_offset"`
					Complete                bool
				}
				if err := json.Unmarshal([]byte(raw), &result); err != nil {
					t.Fatal(err)
				}
				if result.Total != tc.total || result.Returned != len(result.List) || result.Offset != got {
					t.Fatalf("wrong pagination metadata, got offset=%d, total=%d, returned=%d", result.Offset, result.Total, result.Returned)
				}
				for _, row := range result.List {
					got++
					if row.ID != got || row.Name != fmt.Sprintf("研发-%d", got) {
						t.Fatalf("row %d = %+v", got, row)
					}
				}
				if result.Complete {
					break
				}
				if result.Next != got || result.Next <= result.Offset {
					t.Fatalf("invalid continuation: %d", result.Next)
				}
			}
			if count := int(calls.Load()); got != tc.total || (tc.calls > 0 && count != tc.calls) {
				t.Fatalf("received=%d calls=%d", got, count)
			}
		})
	}
}

func TestProjectListRejectsIncompleteResult(t *testing.T) {
	for _, mode := range []string{"error", "repeated", "empty", "invalid total", "wrong page", "inconsistent total"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					switch mode {
					case "error":
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					case "empty":
						_, _ = w.Write([]byte(`{"list":[],"total":2,"page_size":1}`))
						return
					case "invalid total":
						_, _ = w.Write([]byte(`{"list":[],"total":"invalid","page_size":1}`))
						return
					case "wrong page":
						_, _ = w.Write([]byte(`{"list":[{"id":2}],"total":2,"page":1,"page_size":1}`))
						return
					case "inconsistent total":
						_, _ = w.Write([]byte(`{"list":[{"id":2}],"total":1,"page_size":1}`))
						return
					}
				}
				_, _ = w.Write([]byte(`{"list":[{"id":1,"name":"alpha"}],"total":2,"page_size":1}`))
			}))
			defer srv.Close()
			tool := ManagerListProjectsTool{Client: NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv.URL})}
			if out, err := tool.Execute(context.Background(), nil, nil); err == nil || out != nil {
				t.Fatalf("partial output returned as complete: %+v err=%v", out, err)
			}
		})
	}
}
