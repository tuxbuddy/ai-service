# tuxai-service 多阶段构建。目标平台 linux/amd64 + linux/arm64（buildx --platform）。
FROM golang:1.26-alpine AS builder
RUN apk add --no-cache git ca-certificates
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=unknown
RUN CGO_ENABLED=0 go build -ldflags "-s -w -trimpath \
    -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o /out/tuxai-service ./cmd/server && \
    CGO_ENABLED=0 go build -ldflags "-s -w -trimpath" -o /out/diaglite ./cmd/diaglite && \
    CGO_ENABLED=0 go build -ldflags "-s -w -trimpath" -o /out/diagagent ./cmd/diagagent

FROM alpine:3.19
RUN apk --no-cache add ca-certificates tzdata && \
    addgroup -S tuxai && adduser -S tuxai -G tuxai && \
    mkdir -p /var/lib/tuxai-service && chown tuxai:tuxai /var/lib/tuxai-service
COPY --from=builder /out/tuxai-service /usr/local/bin/tuxai-service
COPY --from=builder /out/diaglite /usr/local/bin/diaglite
COPY --from=builder /out/diagagent /usr/local/bin/diagagent
USER tuxai
WORKDIR /var/lib/tuxai-service
EXPOSE 18000
ENTRYPOINT ["tuxai-service"]
