# ---- 版本管理:Git 标签 vX.Y.Z 是唯一来源 ----
# VERSION:完整 git describe,注入二进制 -X buildinfo.Version(本地可见 -dirty / -N-g<hash>)。
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# GUI_VERSION:安装包/Fyne 版本,取最近 vX.Y.Z 标签并去掉前缀 v;无标签回退 0.0.0(仅本地开发,不代表发布)。
RELEASE_TAG ?= $(shell git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null || echo v0.0.0)
GUI_VERSION ?= $(patsubst v%,%,$(RELEASE_TAG))
# BUILD_NUMBER:Fyne/安装包 build 号,随提交单调递增(CI 中由 workflow 传入 run_number 覆盖)。
BUILD_NUMBER ?= $(shell git rev-list --count HEAD 2>/dev/null || echo 1)

GO ?= go
FYNE ?= $(shell if command -v fyne >/dev/null 2>&1; then echo fyne; else echo "$(GO) run fyne.io/tools/cmd/fyne@latest"; fi)
GOOS_SERVER ?= linux
GOARCH ?= amd64
GUI_OS ?= $(shell $(GO) env GOOS)
DOCKER_COMPOSE ?= docker compose
DOCKER_GOARCH ?= $(or $(shell docker info --format '{{.Architecture}}' 2>/dev/null | sed 's/aarch64/arm64/;s/x86_64/amd64/'),arm64)
LDFLAGS := -s -w -X zz/internal/buildinfo.Version=$(VERSION)
# 安装包预置(client_download):发布时把服务器地址与指纹编进员工端
# (zz-gui 与 zz-client 共用 clientconfig 注入点)。
# 例:make build-gui ZZ_DEFAULT_SERVER=10.0.0.8:7000 ZZ_DEFAULT_PIN=<64hex>
ZZ_DEFAULT_SERVER ?=
ZZ_DEFAULT_PIN ?=
ZZ_DEFAULT_UPDATE_URL ?=
ZZ_DEFAULT_UPDATE_GITHUB_REPO ?=
ZZ_DEFAULT_UPDATE_MIRROR ?=
PRESET_LDFLAGS := $(LDFLAGS) -X zz/internal/clientconfig.DefaultServerAddr=$(ZZ_DEFAULT_SERVER) -X zz/internal/clientconfig.DefaultServerPin=$(ZZ_DEFAULT_PIN) -X zz/internal/clientconfig.DefaultUpdateURL=$(ZZ_DEFAULT_UPDATE_URL) -X zz/internal/clientconfig.DefaultUpdateGitHubRepo=$(ZZ_DEFAULT_UPDATE_GITHUB_REPO) -X zz/internal/clientconfig.DefaultUpdateMirror=$(ZZ_DEFAULT_UPDATE_MIRROR)
REGISTRY ?= registry.example
ZZ_AGENT_BASE_IMAGE ?= alpine:3.20
AGENT_IMAGE_CTX ?= .build/agent-image
AGENT_IMAGE_REF ?= $(REGISTRY)/zz/zz-agent:$(VERSION)
AGENT_SRC_ARCHIVE ?= dist/zz-agent-src.tgz

.PHONY: build-server build-agent build-client build-client-linux build-gui version agent-src test test-gui test-ui test-ui-console test-e2e lint fyne-tool clean \
	package-linux package-client-linux package-windows package-macos \
	build-agent-image push-agent-image \
	docker-build docker-up docker-down docker-test docker-logs docker-local-bin docker-build-local docker-test-local

# agent 源码归档:只含 -tags agent 依赖的模块内包子集(无 signer/store/console),
# 供「源码自建」安装物料与服务端镜像内置(/usr/share/zz/agent-src.tgz)。
agent-src:
	sh scripts/build-agent-src.sh $(AGENT_SRC_ARCHIVE)

# ZZ 服务端全量产物(含签发私钥加载、控制台;部署在办公室 KVM)
build-server: agent-src
	CGO_ENABLED=0 GOOS=$(GOOS_SERVER) GOARCH=$(GOARCH) $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/zz-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) ./cmd/zz
	cd dist && shasum -a 256 zz-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) > zz-$(VERSION)-$(GOOS_SERVER)-$(GOARCH).sha256

# 云上 agent 产物(-tags agent 物理剔除签名/存储/控制台代码)
build-agent:
	CGO_ENABLED=0 GOOS=$(GOOS_SERVER) GOARCH=$(GOARCH) $(GO) build -tags agent -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/zz-agent-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) ./cmd/zz
	cd dist && shasum -a 256 zz-agent-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) > zz-agent-$(VERSION)-$(GOOS_SERVER)-$(GOARCH).sha256

# zz-agent 运行镜像(二进制 + 容器入口,无敏感物;安装物料的 compose
# 写死完整镜像引用)。构建上下文在 .build/agent-image/(git 忽略)。
build-agent-image:
	CGO_ENABLED=0 GOOS=$(GOOS_SERVER) GOARCH=$(GOARCH) $(GO) build -tags agent -trimpath -ldflags "$(LDFLAGS)" \
		-o $(AGENT_IMAGE_CTX)/zz-agent ./cmd/zz
	cp docker/agent/Dockerfile docker/agent/docker-entrypoint.sh $(AGENT_IMAGE_CTX)/
	docker build --build-arg ZZ_AGENT_BASE_IMAGE=$(ZZ_AGENT_BASE_IMAGE) -t $(REGISTRY)/zz/zz-agent:$(VERSION) $(AGENT_IMAGE_CTX)

# 推送 zz-agent 驱动镜像(目标机 docker login 后可拉;先 build-agent-image)
push-agent-image: build-agent-image
	docker push $(REGISTRY)/zz/zz-agent:$(VERSION)

# 无 GUI 客户端(CI 机场景,可选)
build-client:
	CGO_ENABLED=0 $(GO) build -tags client -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/zz-client-$(VERSION) ./cmd/zz

# 无头客户端 Linux 二进制:纯 Go,可在任意平台交叉编译 amd64+arm64。
# 供 package-client-linux 打 deb/RPM;预置注入与 zz-gui 共用 PRESET_LDFLAGS。
build-client-linux:
	for arch in amd64 arm64; do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -tags client -trimpath \
			-ldflags "$(PRESET_LDFLAGS)" -o dist/zz-client-linux-$$arch ./cmd/zz; \
	done

# GUI 客户端:须在目标平台原生执行(fyne package 出 .app / .zip / .tar.gz)
# 先安装 Fyne 打包工具(不要用旧路径 fyne.io/fyne/v2/cmd/fyne):
#   make fyne-tool
# Windows 例外:fyne 打包 Windows 时会重新 go build(把图标/清单编进 fyne.syso)并把
# 产物写回源码目录,所以统一交给 build.ps1 产出 dist/zz-gui.exe。
ifeq ($(GUI_OS),windows)
build-gui:
	mkdir -p dist
	powershell -NoProfile -ExecutionPolicy Bypass -File scripts/packaging/windows/build.ps1 -Version "$(GUI_VERSION)" -Build $(BUILD_NUMBER) -ExeOnly -Server "$(ZZ_DEFAULT_SERVER)" -Pin "$(ZZ_DEFAULT_PIN)" -UpdateUrl "$(ZZ_DEFAULT_UPDATE_URL)" -UpdateRepo "$(ZZ_DEFAULT_UPDATE_GITHUB_REPO)" -UpdateMirror "$(ZZ_DEFAULT_UPDATE_MIRROR)"
else
build-gui:
	mkdir -p dist
	CGO_ENABLED=1 $(GO) build -trimpath -ldflags "$(PRESET_LDFLAGS)" -o $(CURDIR)/dist/zz-gui ./cmd/zz-gui
	cd dist && $(FYNE) package --executable $(CURDIR)/dist/zz-gui -src $(CURDIR)/cmd/zz-gui -name zz -appVersion $(GUI_VERSION) -appBuild $(BUILD_NUMBER) -os $(GUI_OS)
endif

fyne-tool:
	$(GO) install fyne.io/tools/cmd/fyne@latest

# 打印当前版本口径,便于本地核对(发布以 git tag 为准)。
version:
	@echo "VERSION      = $(VERSION)"
	@echo "GUI_VERSION  = $(GUI_VERSION)"
	@echo "BUILD_NUMBER = $(BUILD_NUMBER)"

# Linux 安装包：需在 Linux 上原生构建（Fyne/cgo 不能从 macOS 交叉编译）。
package-linux:
	@case "$$(uname -s)" in Linux) ;; *) echo "package-linux 需在 Linux 上运行" >&2; exit 1;; esac
	$(MAKE) build-gui GUI_OS=linux
	sh scripts/packaging/linux/build-deb.sh "$(GUI_VERSION)" "$$(dpkg --print-architecture)"
	sh scripts/packaging/linux/build-rpm.sh "$(GUI_VERSION)" "$$(uname -m)"

# 无头客户端 Linux 安装包：deb + RPM（含用户级 systemd 单元），amd64 + arm64。
# 二进制纯 Go 可交叉编译，但打包依赖 dpkg-deb/rpmbuild，须在 Linux 运行。
# 发布后 latest.json 的 linux/amd64、linux/arm64 键指向 zz-client 包
# （Linux 员工端以无头 CLI 为准）。
package-client-linux:
	@case "$$(uname -s)" in Linux) ;; *) echo "package-client-linux 需在 Linux 上运行" >&2; exit 1;; esac
	$(MAKE) build-client-linux
	sh scripts/packaging/linux/build-deb-cli.sh "$(GUI_VERSION)" amd64
	sh scripts/packaging/linux/build-rpm-cli.sh "$(GUI_VERSION)" amd64
	sh scripts/packaging/linux/build-deb-cli.sh "$(GUI_VERSION)" arm64
	sh scripts/packaging/linux/build-rpm-cli.sh "$(GUI_VERSION)" arm64

# Windows 安装包：需在 Windows 上原生构建（Fyne/cgo + Inno Setup 6）。
package-windows:
	@case "$$(uname -s)" in MINGW*|MSYS*|CYGWIN*) ;; *) echo "package-windows 需在 Windows 上运行" >&2; exit 1;; esac
	powershell -NoProfile -ExecutionPolicy Bypass -File scripts/packaging/windows/build.ps1 -Version "$(GUI_VERSION)"

# macOS 分发：DMG + PKG；签名/公证需 Developer ID。
package-macos:
	@case "$$(uname -s)" in Darwin) ;; *) echo "package-macos 需在 macOS 上运行" >&2; exit 1;; esac
	$(MAKE) build-gui GUI_OS=darwin
	sh scripts/packaging/macos/build-dmg.sh "$(GUI_VERSION)" "$$(uname -m)"

test:
	CGO_ENABLED=0 $(GO) test ./...

# GUI 自动化 UI 测试(Fyne test driver,离屏运行;须在目标平台原生跑,需 cgo)
test-gui:
	$(GO) test ./internal/gui -race -count=1

# 控制台浏览器级 UI 测试(S1–S11):真实 zz 服务端 + Playwright Chromium。
# 首次运行会自动 npm ci;截图/报告/服务端日志在 test-results/<日期>/ui-console/。
test-ui-console:
	@cd e2e/console && { [ -d node_modules/@playwright/test ] || npm ci; }
	@node e2e/console/run.js

# 全量 UI:控制台 E2E + GUI 离屏自动化
test-ui: test-ui-console test-gui

# Docker 联合测试:server + agent-a/b + backend-a/b,再用真 clientcore 跑双云 TCP/UDP。
docker-build:
	$(DOCKER_COMPOSE) build

docker-up:
	$(DOCKER_COMPOSE) up -d --build --wait

docker-down:
	$(DOCKER_COMPOSE) down -v

docker-test:
	$(DOCKER_COMPOSE) up -d --build --wait
	$(DOCKER_COMPOSE) run --rm --no-deps client-a
	$(DOCKER_COMPOSE) run --rm --no-deps client-b
	$(DOCKER_COMPOSE) run --rm --no-deps client-cli

test-e2e: docker-test

# 本机交叉编译后塞进 alpine:不需要拉 golang 镜像(Docker Hub 不可达时用)。
docker-local-bin: agent-src
	mkdir -p dist/docker
	CGO_ENABLED=0 GOOS=linux GOARCH=$(DOCKER_GOARCH) $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/docker/zz ./cmd/zz
	CGO_ENABLED=0 GOOS=linux GOARCH=$(DOCKER_GOARCH) $(GO) build -tags agent -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/docker/zz-agent ./cmd/zz
	CGO_ENABLED=0 GOOS=linux GOARCH=$(DOCKER_GOARCH) $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/docker/zzselftest ./scripts/zzselftest
	CGO_ENABLED=0 GOOS=linux GOARCH=$(DOCKER_GOARCH) $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/docker/zz-testbackend ./cmd/zz-testbackend

docker-build-local: docker-local-bin
	ZZ_DOCKERFILE=Dockerfile.local $(DOCKER_COMPOSE) build

docker-test-local: docker-local-bin
	ZZ_DOCKERFILE=Dockerfile.local $(DOCKER_COMPOSE) up -d --build --wait
	$(DOCKER_COMPOSE) run --rm --no-deps client-a
	$(DOCKER_COMPOSE) run --rm --no-deps client-b
	$(DOCKER_COMPOSE) run --rm --no-deps client-cli

docker-logs:
	$(DOCKER_COMPOSE) logs -f server agent-a agent-b

lint:
	CGO_ENABLED=0 $(GO) vet ./...

clean:
	rm -rf dist
