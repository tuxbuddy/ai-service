# ai-service 多阶段构建。目标平台 linux/amd64 + linux/arm64（buildx --platform）。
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
    -o /out/ai-service ./cmd/server && \
    CGO_ENABLED=0 go build -ldflags "-s -w -trimpath" -o /out/diaglite ./cmd/diaglite && \
    CGO_ENABLED=0 go build -ldflags "-s -w -trimpath" -o /out/diagagent ./cmd/diagagent

FROM alpine:3.19
RUN apk --no-cache add ca-certificates tzdata && \
    addgroup -S ai && adduser -S ai -G ai && \
    mkdir -p /var/lib/ai-service && chown ai:ai /var/lib/ai-service
COPY --from=builder /out/ai-service /usr/local/bin/ai-service
COPY --from=builder /out/diaglite /usr/local/bin/diaglite
COPY --from=builder /out/diagagent /usr/local/bin/diagagent
USER ai
WORKDIR /var/lib/ai-service
EXPOSE 18000
ENTRYPOINT ["ai-service"]
