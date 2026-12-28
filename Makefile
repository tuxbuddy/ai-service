.PHONY: build run dev test test-race test-cover clean lint vet tidy fmt diaglite diagagent diageval eval docker-build package-deb package-rpm

APP_NAME=ai-service
MODULE_NAME=github.com/tuxbuddy/ai-service
MAIN_PATH=./cmd/server

VERSION ?= 0.1.0
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
DATE    ?= $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(DATE) -s -w

# ===== 构建与运行 =====

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP_NAME) $(MAIN_PATH)
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/diaglite ./cmd/diaglite
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/diagagent ./cmd/diagagent

run:
	go run $(MAIN_PATH)/main.go

dev:
	go run $(MAIN_PATH)/main.go

diaglite:
	go build -o bin/diaglite ./cmd/diaglite

diagagent:
	go build -o bin/diagagent ./cmd/diagagent

diageval:
	go build -o bin/diageval ./cmd/diageval

## eval: 标准故障集评测（#9，fake 模式确定性回放；产物留档 logs/，CI 同口径）
eval:
	mkdir -p logs
	go run ./cmd/diageval -mode=fake -out logs/eval-report.json -md logs/eval-report.md

test:
	go test ./... -count=1

test-race:
	go test -race ./... -count=1

test-cover:
	go test ./... -coverprofile=coverage.out -count=1
	go tool cover -func=coverage.out | tail -1

clean:
	rm -rf bin/ logs/ data/ coverage.out

lint:
	golangci-lint run ./...

vet:
	go vet ./...

tidy:
	go mod tidy

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './.git/*')

# ===== Docker =====

# ===== 多发行版打包（nfpm：deb / rpm）=====

ARCH := $(shell uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')

## package-deb: Build .deb via nfpm (requires nfpm: go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest)
package-deb: build
	@command -v nfpm >/dev/null 2>&1 || { echo "nfpm 未安装：go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest"; exit 1; }
	@mkdir -p dist
	VERSION=$(VERSION) ARCH=$(ARCH) nfpm package -p deb -f nfpm.yaml -t dist/ai-service_$(VERSION)_$(ARCH).deb

## package-rpm: Build .rpm via nfpm
package-rpm: build
	@command -v nfpm >/dev/null 2>&1 || { echo "nfpm 未安装：go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest"; exit 1; }
	@mkdir -p dist
	VERSION=$(VERSION) ARCH=$(ARCH) nfpm package -p rpm -f nfpm.yaml -t dist/ai-service-$(VERSION).$(ARCH).rpm

docker-build:
	docker build -t $(APP_NAME):latest .

docker-run:
	docker run --rm -p 18000:18000 $(APP_NAME):latest
