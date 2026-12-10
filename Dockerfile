# 一个镜像同时放 redirector、console、migrate 与前端控制台静态产物（/srv/web）。
# 部署清单用命令选进程，默认是 redirector；console 配置 console.web_dist_dir: "/srv/web" 即可同进程托管前端。
# migrate 通过 go:embed 内嵌 migrations/*.sql，不依赖容器内工作目录。

ARG GO_VERSION=1.27.4
ARG NODE_VERSION=24

# 构建前端静态产物（HTML/JS/CSS 架构无关，在 BUILDPLATFORM 原生执行避免多架构构建时 QEMU 模拟 Node/Rust）。
FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS web-build

WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
ARG NPM_REGISTRY=
RUN if [ -n "${NPM_REGISTRY}" ]; then export npm_config_registry="${NPM_REGISTRY}"; fi \
    && pnpm_spec=$(node -p 'require("./package.json").packageManager.split("+")[0]') \
    && npm install -g "${pnpm_spec}" \
    && CI=true pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

# 纯静态 Go 二进制（CGO_ENABLED=0），在 BUILDPLATFORM 原生交叉编译到 TARGETOS/TARGETARCH。
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build

# 显式确保根证书包存在，供下方 scratch 运行阶段仅拷贝单文件 PEM 证书。
RUN apk add --no-cache ca-certificates

WORKDIR /src
COPY go.mod go.sum ./
ARG GOPROXY=
RUN if [ -n "${GOPROXY}" ]; then export GOPROXY="${GOPROXY}"; fi \
    && go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN LDFLAGS="-s -w -X ori/internal/platform/buildinfo.Version=${VERSION} -X ori/internal/platform/buildinfo.Commit=${COMMIT} -X ori/internal/platform/buildinfo.BuildTime=${BUILD_TIME}" \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o /out/redirector ./cmd/redirector \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o /out/console ./cmd/console \
    && GOOS=${TARGETOS} GOARCH=${TARGETARCH} CGO_ENABLED=0 go build -trimpath -ldflags="${LDFLAGS}" -o /out/migrate ./cmd/migrate

# 运行阶段使用 scratch：三个 Go 产物均为纯静态编译（CGO_ENABLED=0），零 OS 软件包攻击面，
# 避免基础镜像无关系统包的新 CVE 阻断 CI/发版；Compose 探活由镜像内建 console healthcheck 承担。
FROM scratch

LABEL org.opencontainers.image.source="https://github.com/XiaoYu994/ori"

ENV PATH="/usr/local/bin"

# 按变更频率与体积拆层：前端与证书稳定复用，三个 Go 二进制独立成层便于并发推送与重试断点跳过。
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=web-build /src/web/dist /srv/web
COPY --from=build /out/migrate /usr/local/bin/migrate
COPY --from=build /out/redirector /usr/local/bin/redirector
COPY --from=build /out/console /usr/local/bin/console
WORKDIR /app
USER 65532:65532
EXPOSE 8080 8081
CMD ["redirector"]
