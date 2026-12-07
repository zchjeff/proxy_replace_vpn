//go:build !agent && !client

package signer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// agentCompose 生成物料内 compose.yaml:解压即 docker compose 项目,
// 镜像写死为出包时的完整引用 <registry>/zz-agent:<tag>(镜像只含二进制
// 与入口脚本,无敏感物,由 make build-agent-image / push-agent-image
// 预先发布到镜像仓库)。host 网络直接占用宿主 agent 监听端口(tcp+udp 同端口,
// 默认 443;该端口由出物料时的 endpoint 决定,免 NAT);证书 / cap / policy
// 在物料 etc/zz 下,相对路径挂载。
// cap 上机改:编辑 etc/zz/cap.yaml,或
//
//	docker compose exec zz-agent zz-agent agent cap set <cidrs>
//	docker compose restart
const agentComposeTmpl = `# zz-agent 部署(解压即 compose 项目;装机:
#   tar xzf zz-agent-%s.tgz -C /opt/ && cd /opt/zz-agent-%s && docker compose up -d)
# 首次需 docker login <registry>(一次性),安全组放行 %d tcp+udp。
name: zz-agent
services:
  zz-agent:
    image: %s
    restart: unless-stopped
    network_mode: host
    volumes:
      - ./etc/zz:/etc/zz
      - ./var/lib/zz-agent:/var/lib/zz-agent
      - ./var/log/zz-agent:/var/log/zz-agent
`

// agentCompose 渲染物料 compose.yaml(imageRef 为完整镜像引用,port 为 agent
// 监听端口,与 endpoint 一致)。
func agentCompose(cloudID, imageRef string, port uint16) string {
	return fmt.Sprintf(agentComposeTmpl, cloudID, cloudID, port, imageRef)
}

// agentComposeBuildTmpl 是源码自建形态的 compose.yaml:镜像在目标机由包内
// src/ 现场构建,不依赖私有镜像仓库。build.context 是物料根目录,
// .dockerignore 把 etc/var/manifest.json 排除在构建上下文之外(agent 私钥
// 不进构建层)。基础镜像可通过 build.args 覆盖为内网镜像。
const agentComposeBuildTmpl = `# zz-agent 部署(源码自建镜像,无需镜像仓库;装机:
#   tar xzf zz-agent-%s.tgz -C /opt/ && cd /opt/zz-agent-%s && docker compose up -d --build)
# 首次构建需拉 golang/alpine 基础镜像并按 src/go.mod 下载依赖;内网可在
# 有网机器上 docker compose build 后 docker save/load,或改 build.args 指向内网镜像。
# 安全组放行 %d tcp+udp(agent 监听端口,与 endpoint 一致)。
name: zz-agent
services:
  zz-agent:
    build:
      context: .
      args:
        ZZ_VERSION: %q
    image: zz-agent:%s
    restart: unless-stopped
    network_mode: host
    volumes:
      - ./etc/zz:/etc/zz
      - ./var/lib/zz-agent:/var/lib/zz-agent
      - ./var/log/zz-agent:/var/log/zz-agent
`

// agentComposeBuild 渲染源码自建形态的 compose.yaml。
func agentComposeBuild(cloudID, tag string, port uint16) string {
	return fmt.Sprintf(agentComposeBuildTmpl, cloudID, cloudID, port, tag, cloudID)
}

// agentBuildDockerfile 是物料根目录的 Dockerfile:从 src/ 构建 agent
// (-tags agent,物理剔除 signer/store/console),运行层只留二进制与入口脚本。
const agentBuildDockerfile = `# zz-agent 源码自建镜像(物料内 src/ 即构建 agent 所需的源码子集)。
# 无需私有镜像仓库;基础镜像可用
#   docker compose build --build-arg ZZ_AGENT_GO_IMAGE=<内网 golang 镜像>
# 覆盖。版本号由 compose 的 build.args.ZZ_VERSION 注入。
ARG ZZ_AGENT_GO_IMAGE=golang:1.27-alpine
ARG ZZ_AGENT_BASE_IMAGE=alpine:3.20

FROM ${ZZ_AGENT_GO_IMAGE} AS build
ARG ZZ_VERSION=dev
ARG ZZ_GOPROXY=https://goproxy.cn,direct
ARG ZZ_GOSUMDB=sum.golang.google.cn
ENV GOPROXY=${ZZ_GOPROXY} GOSUMDB=${ZZ_GOSUMDB} GOTOOLCHAIN=local
WORKDIR /src
COPY src/ /src/
RUN CGO_ENABLED=0 go build -tags agent -trimpath \
      -ldflags "-s -w -X zz/internal/buildinfo.Version=${ZZ_VERSION}" \
      -o /out/zz-agent ./cmd/zz

FROM ${ZZ_AGENT_BASE_IMAGE}
ENV TZ=Asia/Shanghai
COPY --from=build /out/zz-agent /usr/local/bin/zz-agent
COPY src/docker/agent/docker-entrypoint.sh /usr/local/bin/zz-agent-entrypoint
RUN chmod 0755 /usr/local/bin/zz-agent /usr/local/bin/zz-agent-entrypoint
ENTRYPOINT ["/usr/local/bin/zz-agent-entrypoint"]
`

// agentDockerignore 让 etc/(私钥)、var/(状态)、manifest.json 远离构建上下文。
const agentDockerignore = `# 构建上下文只需要 Dockerfile 与 src/;凭据、状态与物料清单不进镜像层。
etc
var
manifest.json
`

// ErrNoAgentSource 表示既未配置源码归档,也未在约定位置找到。
var ErrNoAgentSource = errors.New("未找到 agent 源码归档")

// LoadAgentSource 读取 agent 源码归档(make agent-src 生成)。configured
// 非空时只读该路径,读失败直接报错;否则依次尝试服务端镜像内置位置
// /usr/share/zz/agent-src.tgz 与可执行文件同目录的 zz-agent-src.tgz。
func LoadAgentSource(configured string) ([]byte, string, error) {
	if configured != "" {
		b, err := os.ReadFile(configured)
		if err != nil {
			return nil, configured, fmt.Errorf("读取 console.agent_source %s: %w", configured, err)
		}
		if len(b) == 0 {
			return nil, configured, fmt.Errorf("console.agent_source %s 为空", configured)
		}
		return b, configured, nil
	}
	candidates := []string{"/usr/share/zz/agent-src.tgz"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "zz-agent-src.tgz"))
	}
	for _, p := range candidates {
		b, err := os.ReadFile(p)
		if err == nil && len(b) > 0 {
			return b, p, nil
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
			return nil, p, err
		}
	}
	return nil, "", ErrNoAgentSource
}

// writeSourceTree 把源码归档解到 <root>/src。只接受普通文件与目录
// (拒绝符号链接/设备/绝对路径/..),权限按归档头设定,目录统一 0755。
func writeSourceTree(root string, tgz []byte) error {
	dst := filepath.Join(root, "src")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if name == "." {
			continue // tar -C dir . 产生的根目录项
		}
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("源码归档含非法路径 %q", hdr.Name)
		}
		target := filepath.Join(dst, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			perm := os.FileMode(hdr.Mode).Perm()
			if perm == 0 {
				perm = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("源码归档含不支持的文件类型 %q", hdr.Name)
		}
	}
	return nil
}

// writeFileStr 辅助。
func writeFileStr(path, content string, perm os.FileMode) error {
	return os.WriteFile(path, []byte(content), perm)
}

// tarChild 把 parent/child 打包为 parent/child+".tar.gz":归档内保留
// child/ 顶层目录(解压即得到该目录;cert/key/policy/cap 均 0600,
// 由写入时设定,物料内无脚本)。
func tarChild(parent, child string) (string, error) {
	dir := filepath.Join(parent, child)
	archive := dir + ".tar.gz"
	f, err := os.Create(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	err = filepath.Walk(dir, func(path string, info os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(parent, path)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		hdr.Mode = int64(info.Mode().Perm())
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	})
	if err != nil {
		return "", err
	}
	return archive, nil
}
