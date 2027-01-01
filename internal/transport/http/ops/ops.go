// Package ops 提供平台统一的服务运维接口。
//
// 统一契约（HTTP 8080，免鉴权）：
//   - GET /healthz  存活
//   - GET /readyz   就绪（查数据库）
//   - GET /version  构建版本与运行时信息
//   - GET /status   服务状态（版本 + 依赖检查 + 能力/依赖配置）
package ops

import (
	"context"
	"database/sql"
	"runtime"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	mw "github.com/oekit/middleware"
	"github.com/oekit/middleware/hmw"
)

// Check 是单个依赖检查结果。
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// HealthData 是 /healthz、/readyz 的 data。
type HealthData struct {
	Status string  `json:"status"`
	Checks []Check `json:"checks,omitempty"`
}

// VersionData 是 /version 的 data。
type VersionData struct {
	Service   string `json:"service"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
	GoVersion string `json:"go_version"`
	StartTime string `json:"start_time"`
	Uptime    string `json:"uptime"`
}

// StatusData 是 /status 的 data，也是各服务统一的服务状态模型。
type StatusData struct {
	Service      string         `json:"service"`
	Status       string         `json:"status"`
	Version      string         `json:"version"`
	StartTime    string         `json:"start_time"`
	Uptime       string         `json:"uptime"`
	Checks       []Check        `json:"checks"`
	Capabilities []string       `json:"capabilities,omitempty"`
	Dependencies map[string]any `json:"dependencies,omitempty"`
}

// Deps 是注册统一运维接口所需的依赖。
type Deps struct {
	Service      string
	Version      string
	Commit       string
	BuildTime    string
	StartTime    time.Time
	DB           *sql.DB
	Capabilities []string
	Dependencies func() map[string]any
}

// Register 注册统一运维接口。
func Register(h *server.Hertz, d Deps) {
	if d.Service == "" {
		d.Service = "ai-service"
	}
	if d.Version == "" {
		d.Version = "dev"
	}
	if d.StartTime.IsZero() {
		d.StartTime = time.Now()
	}
	h.GET("/healthz", func(ctx context.Context, c *app.RequestContext) {
		write(c, consts.StatusOK, 0, "ok", HealthData{Status: "ok"})
	})
	h.GET("/readyz", func(ctx context.Context, c *app.RequestContext) {
		status, checks := d.checks(ctx)
		if status == "ok" {
			write(c, consts.StatusOK, 0, "ok", HealthData{Status: status, Checks: checks})
			return
		}
		write(c, consts.StatusServiceUnavailable, consts.StatusServiceUnavailable, "service unhealthy", HealthData{Status: status, Checks: checks})
	})
	h.GET("/version", func(ctx context.Context, c *app.RequestContext) {
		start, uptime := runtimeInfo(d.StartTime)
		write(c, consts.StatusOK, 0, "ok", VersionData{
			Service: d.Service, Version: d.Version, Commit: d.Commit,
			BuildTime: d.BuildTime, GoVersion: runtime.Version(),
			StartTime: start, Uptime: uptime,
		})
	})
	h.GET("/status", func(ctx context.Context, c *app.RequestContext) {
		status, checks := d.checks(ctx)
		start, uptime := runtimeInfo(d.StartTime)
		data := StatusData{
			Service: d.Service, Status: status, Version: d.Version,
			StartTime: start, Uptime: uptime, Checks: checks,
			Capabilities: d.Capabilities,
		}
		if d.Dependencies != nil {
			data.Dependencies = d.Dependencies()
		}
		if status == "ok" {
			write(c, consts.StatusOK, 0, "ok", data)
			return
		}
		write(c, consts.StatusServiceUnavailable, consts.StatusServiceUnavailable, "service unhealthy", data)
	})
}

func (d Deps) checks(ctx context.Context) (string, []Check) {
	check := Check{Name: "database", Status: "ok"}
	if d.DB == nil {
		check.Status = "error"
		check.Error = "database not configured"
		return "error", []Check{check}
	}
	cctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := d.DB.PingContext(cctx); err != nil {
		check.Status = "error"
		check.Error = err.Error()
		return "error", []Check{check}
	}
	return "ok", []Check{check}
}

func runtimeInfo(start time.Time) (string, string) {
	return start.UTC().Format(time.RFC3339), time.Since(start).Truncate(time.Second).String()
}

func write(c *app.RequestContext, httpStatus, code int, message string, data any) {
	mw.SkipResponseWrap(c)
	c.JSON(httpStatus, mw.Response{
		Code: code, Data: data, Message: message, TraceID: hmw.FromRequestContext(c),
	})
	if httpStatus >= 400 {
		c.Abort()
	}
}
