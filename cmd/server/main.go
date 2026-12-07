// tuxai-service 服务入口：oekit bootstrap 组合根 + Hertz RunServer。
package main

import (
	"os"

	"github.com/tuxbuddy/tuxai-service/cmd/server/bootstrap"
)

// 版本元数据由 Makefile / Dockerfile -ldflags -X 注入。
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func main() {
	if err := bootstrap.Run(); err != nil {
		os.Exit(1)
	}
}
