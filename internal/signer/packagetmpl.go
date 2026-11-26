//go:build !agent && !client

package signer

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// agentCompose 生成物料内 compose.yaml:解压即 docker compose 项目,
// 镜像写死为出包时的完整引用 <registry>/zz-agent:<tag>(镜像只含二进制
// 与入口脚本,无敏感物,由 make build-agent-image / push-agent-image
// 预先发布到镜像仓库)。host 网络直接占用宿主 443(tcp+udp 同端口,
// 免 NAT);证书 / cap / policy 在物料 etc/zz 下,相对路径挂载。
// cap 上机改:编辑 etc/zz/cap.yaml,或
//
//	docker compose exec zz-agent zz-agent agent cap set <cidrs>
//	docker compose restart
const agentComposeTmpl = `# zz-agent 部署(解压即 compose 项目;装机:
#   tar xzf zz-agent-%s.tgz -C /opt/ && cd /opt/zz-agent-%s && docker compose up -d)
# 首次需 docker login <registry>(一次性),安全组放行 443 tcp+udp。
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

// agentCompose 渲染物料 compose.yaml(imageRef 为完整镜像引用)。
func agentCompose(cloudID, imageRef string) string {
	return fmt.Sprintf(agentComposeTmpl, cloudID, cloudID, imageRef)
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
