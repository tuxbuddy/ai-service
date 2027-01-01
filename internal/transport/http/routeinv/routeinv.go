// Package routeinv 采集 ai-service 全量 HTTP 路由清单（对齐 manage-service
// 同名包的漂移检测形态，issue #7 引入）。
//
// 单一真相源：清单不手写维护——构造一个不监听端口的 Hertz 实例、调用与
// 生产相同的注册函数（handler.RegisterAI / RegisterIncident + 运维探针），
// 再走 Hertz 路由树导出 (method, path, handler)，按路径推导域与鉴权/风险。
//
// 漂移检测：inventory_test 的 TestRoutesInventory 用本包重新生成清单，
// 与入库的 docs/routes.json 逐字节比对，不一致即判红（CI go test ./... 覆盖）。
// 更新清单：go test ./internal/transport/http/routeinv -run TestRoutesInventory -update
package routeinv

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cloudwego/hertz/pkg/app/server"
	hzmetrics "github.com/oekit/hertz/metrics"

	"github.com/tuxbuddy/ai-service/internal/transport/http/handler"
	"github.com/tuxbuddy/ai-service/internal/transport/http/ops"
)

// 鉴权取值（与 bootstrap 中间件规则对齐：业务路由全部经全局 JWT 中间件，
// 免鉴权仅探活/指标面——见 conf 的 PassPaths 缺省）。
const (
	AuthPublic = "public"
	AuthUser   = "user"
)

// 风险级别取值。
const (
	RiskRead  = "read"
	RiskWrite = "write"
)

// Route 清单中的一条路由。
type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	// Domain 业务域：/api/v2/ai/{sessions,...} 取 ai 后的首段；运维探针取首段。
	Domain string `json:"domain"`
	// Auth 鉴权要求（public=免鉴权探针/指标；user=JWT）。
	Auth string `json:"auth"`
	// Risk 风险级别（read=GET/HEAD；write=其余方法）。
	Risk string `json:"risk"`
	// Handler 运行时函数名（漂移定位与人工核对用）。
	Handler string `json:"handler"`
}

// Summary 清单统计。
type Summary struct {
	Total    int            `json:"total"`
	ByDomain map[string]int `json:"by_domain"`
	ByAuth   map[string]int `json:"by_auth"`
	ByRisk   map[string]int `json:"by_risk"`
}

// Inventory 机器可读的全量路由清单。
type Inventory struct {
	Summary Summary `json:"summary"`
	Routes  []Route `json:"routes"`
}

// Collect 构造不监听端口的 Hertz 实例、按生产顺序注册全部业务与探针路由
// 并导出清单。注册期不触达数据库/网络（deps 只被闭包捕获），无需任何环境。
func Collect() (*Inventory, error) {
	h := server.New()
	// 与生产 registerRoutes 相同的业务注册（零值 deps：处理器只在请求期取用）。
	handler.RegisterAI(h, &handler.AiDeps{})
	handler.RegisterIncident(h, &handler.IncidentDeps{})
	// 统一运维接口（healthz/readyz/version/status）+ Prometheus 抓取。
	ops.Register(h, ops.Deps{})
	h.GET("/metrics", hzmetrics.MetricsHandler())

	byKey := map[string]*Route{}
	order := []string{}
	for _, ri := range h.Routes() {
		if ri.Method == "" || ri.Path == "" {
			continue
		}
		r, err := classify(ri.Method, ri.Path, ri.Handler)
		if err != nil {
			return nil, err
		}
		key := r.Method + " " + r.Path
		if old, ok := byKey[key]; ok {
			// 同 (method,path) 重复注册：属性必须一致（否则清单不可复现）。
			if *old != *r {
				return nil, fmt.Errorf("route %s 属性重复且不一致: %+v vs %+v", key, *old, *r)
			}
			continue
		}
		byKey[key] = r
		order = append(order, key)
	}

	routes := make([]Route, 0, len(order))
	for _, key := range order {
		routes = append(routes, *byKey[key])
	}
	// 稳定排序：路径 → 方法，保证清单可复现、diff 可读。
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path != routes[j].Path {
			return routes[i].Path < routes[j].Path
		}
		return routes[i].Method < routes[j].Method
	})
	return &Inventory{Summary: summarize(routes), Routes: routes}, nil
}

// classify 由原始条目推导完整清单条目；无法归类返回 error（判红）。
func classify(method, path, handlerName string) (*Route, error) {
	domain, err := domainOf(path)
	if err != nil {
		return nil, fmt.Errorf("route %s %s: %w", method, path, err)
	}
	risk := RiskRead
	if method != "GET" && method != "HEAD" {
		risk = RiskWrite
	}
	return &Route{
		Method:  method,
		Path:    path,
		Domain:  domain,
		Auth:    authFor(path),
		Risk:    risk,
		Handler: handlerName,
	}, nil
}

// passPaths 免鉴权路径（conf.Load 缺省 PassPaths + 运维探针）。
var passPaths = map[string]bool{
	"/healthz": true, "/readyz": true, "/version": true,
	"/status": true, "/metrics": true,
}

func authFor(path string) string {
	if passPaths[path] {
		return AuthPublic
	}
	return AuthUser
}

// domainOf 路径 → 业务域：
//
//	/api/v2/ai/{seg}/... → {seg}（sessions/chat/attachments/...）；
//	/api/v1/{seg}/...     → {seg}（incident-cases/diagnosis-tasks）；
//	其余（探针/指标）     → 首段去斜杠（health/ping/version/metrics）。
func domainOf(path string) (string, error) {
	p := strings.Trim(path, "/")
	if p == "" {
		return "", fmt.Errorf("空路径")
	}
	for _, prefix := range []string{"api/v2/ai/", "api/v1/"} {
		if strings.HasPrefix(p, prefix) {
			rest := strings.TrimPrefix(p, prefix)
			seg, _, _ := strings.Cut(rest, "/")
			if seg == "" {
				return "", fmt.Errorf("前缀 %s 后无业务段", prefix)
			}
			return seg, nil
		}
	}
	seg, _, _ := strings.Cut(p, "/")
	return seg, nil
}

func summarize(routes []Route) Summary {
	s := Summary{
		ByDomain: map[string]int{},
		ByAuth:   map[string]int{},
		ByRisk:   map[string]int{},
	}
	s.Total = len(routes)
	for _, r := range routes {
		s.ByDomain[r.Domain]++
		s.ByAuth[r.Auth]++
		s.ByRisk[r.Risk]++
	}
	return s
}
