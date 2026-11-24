VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GO ?= go
GOOS_SERVER ?= linux
GOARCH ?= amd64
LDFLAGS := -s -w -X zz/internal/buildinfo.Version=$(VERSION)

.PHONY: build-server build-agent build-client build-gui test lint clean

# ZZ 服务端全量产物(含签发私钥加载、控制台;部署在办公室 KVM)
build-server:
	CGO_ENABLED=0 GOOS=$(GOOS_SERVER) GOARCH=$(GOARCH) $(GO) build -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/zz-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) ./cmd/zz
	cd dist && shasum -a 256 zz-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) > zz-$(VERSION)-$(GOOS_SERVER)-$(GOARCH).sha256

# 云上 agent 产物(-tags agent 物理剔除签名/存储/控制台代码)
build-agent:
	CGO_ENABLED=0 GOOS=$(GOOS_SERVER) GOARCH=$(GOARCH) $(GO) build -tags agent -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/zz-agent-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) ./cmd/zz
	cd dist && shasum -a 256 zz-agent-$(VERSION)-$(GOOS_SERVER)-$(GOARCH) > zz-agent-$(VERSION)-$(GOOS_SERVER)-$(GOARCH).sha256

# 无 GUI 客户端(CI 机场景,可选)
build-client:
	CGO_ENABLED=0 $(GO) build -tags client -trimpath -ldflags "$(LDFLAGS)" \
		-o dist/zz-client-$(VERSION) ./cmd/zz

# GUI 客户端:须在目标平台原生执行(fyne package 出 .app / NSIS)
build-gui:
	$(GO) run fyne.io/fyne/v2/cmd/fyne package -src ./cmd/zz-gui -name zz -appVersion $(VERSION)

test:
	CGO_ENABLED=0 $(GO) test ./...

lint:
	CGO_ENABLED=0 $(GO) vet ./...

clean:
	rm -rf dist
