# syntax=docker/dockerfile:1.7
#
# e2e 用の Elythia の image。build context は Elythia のリポジトリのルートで、
# このプラグインが plugins/modshare に置かれていること。
#
# frontend は作らない (e2e は API だけを使う)。
#
# Go の版は本体の go.mod の go の行から run.sh が渡す。固定すると、本体が
# Go を上げたときに組めなくなる (公式の image は新しい toolchain を取りに
# 行かない)。
ARG GO_VERSION=1.27.5
FROM golang:${GO_VERSION}-alpine AS builder
RUN apk add --no-cache git
WORKDIR /app
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# プラグインを組み込む。組み込めていないと、以降は本体だけの image で緑に
# なりうるので、生成物に入っていることを確かめる。
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOWORK=off go run ./tools/pluginbuild && \
    grep -q 'elythia-plugin-modshare"' cmd/elythia/plugins_generated.go && \
    CGO_ENABLED=0 go build -tags nodynamic -trimpath -o /out/elythia ./cmd/elythia

FROM alpine:3.24
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /out/elythia /app/elythia
COPY --from=builder /app/migration /app/migration
COPY plugins/modshare/e2e/entrypoint.sh /entrypoint.sh
EXPOSE 3000
ENTRYPOINT ["/bin/sh", "/entrypoint.sh"]
