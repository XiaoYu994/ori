# 一个镜像同时放 redirector、console 和 migrate。
# 部署清单用命令选进程，默认是 redirector。
# migrate 通过 go:embed 内嵌 migrations/*.sql，不依赖容器内工作目录。

ARG GO_VERSION=1.27.4
FROM golang:${GO_VERSION}-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN LDFLAGS="-s -w -X ori/internal/platform/buildinfo.Version=${VERSION} -X ori/internal/platform/buildinfo.Commit=${COMMIT} -X ori/internal/platform/buildinfo.BuildTime=${BUILD_TIME}" \
    && CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o /out/redirector ./cmd/redirector \
    && CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o /out/console ./cmd/console \
    && CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o /out/migrate ./cmd/migrate

FROM alpine:3.22

LABEL org.opencontainers.image.source="https://github.com/XiaoYu994/ori"

RUN apk upgrade --no-cache \
    && apk add --no-cache ca-certificates \
    && adduser -D -H -u 65532 nonroot
WORKDIR /app
COPY --from=build /out/redirector /out/console /out/migrate /usr/local/bin/
USER nonroot
EXPOSE 8080 8081
CMD ["redirector"]
