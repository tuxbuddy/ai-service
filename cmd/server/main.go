// ai-service 服务入口：oekit bootstrap 组合根 + Hertz RunServer。
package main

import (
	"os"

	"github.com/tuxbuddy/ai-service/cmd/server/bootstrap"
)

// 版本元数据由 Makefile / Dockerfile -ldflags -X 注入。
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	// 构建指纹进 /health：发布守护用它判断"线上跑的是不是我这一版"。
	bootstrap.SetBuildInfo(version, commit, buildDate)
	if err := bootstrap.Run(); err != nil {
		os.Exit(1)
	}
}
