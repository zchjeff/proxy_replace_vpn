//go:build !agent && !client

package server

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"zz/internal/console"
)

// SSHInstall 把已生成的安装包上传到云主机并执行 install.sh。
//
// 安全边界:只在管理员显式提交后调用;密码/私钥只在本
// 函数内存里存在,不落库、不写日志。安装完成后 22 端口即可关闭——agent 的
// 数据面只依赖 443(ZZ 主动拨入),不需要 SSH 常驻。
func (srv *Server) SSHInstall(req console.InstallRequest, archive string) ([]console.InstallStep, error) {
	var steps []console.InstallStep
	add := func(label, detail string, ok bool) {
		steps = append(steps, console.InstallStep{Label: label, Detail: detail, OK: ok})
	}
	fail := func(label string, err error) ([]console.InstallStep, error) {
		add(label, err.Error(), false)
		return steps, err
	}

	data, err := os.ReadFile(archive)
	if err != nil {
		return fail("读取安装包", err)
	}
	if req.Port == 0 {
		req.Port = 22
	}
	if req.User == "" {
		req.User = "root"
	}
	if req.Dir == "" {
		req.Dir = "/root/zz-install"
	}
	addr := net.JoinHostPort(req.Host, fmt.Sprint(req.Port))

	var seenKey string
	cfg := &ssh.ClientConfig{
		User: req.User,
		Auth: nil,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			seenKey = ssh.FingerprintSHA256(key)
			if want := strings.TrimSpace(req.HostKey); want != "" && !strings.EqualFold(want, seenKey) {
				return fmt.Errorf("SSH 主机指纹不匹配: 期望 %s, 实际 %s", want, seenKey)
			}
			return nil
		},
		Timeout: 15 * time.Second,
	}
	if req.PrivateKey != "" {
		var sg ssh.Signer
		if req.Passphrase != "" {
			sg, err = ssh.ParsePrivateKeyWithPassphrase([]byte(req.PrivateKey), []byte(req.Passphrase))
		} else {
			sg, err = ssh.ParsePrivateKey([]byte(req.PrivateKey))
		}
		if err != nil {
			return fail("解析 SSH 私钥", err)
		}
		cfg.Auth = append(cfg.Auth, ssh.PublicKeys(sg))
	}
	if req.Password != "" {
		cfg.Auth = append(cfg.Auth, ssh.Password(req.Password))
	}
	if len(cfg.Auth) == 0 {
		return fail("SSH 认证", fmt.Errorf("请提供密码或私钥"))
	}

	client, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return fail("连接 "+addr, err)
	}
	defer client.Close()
	keyNote := seenKey
	if req.HostKey == "" {
		keyNote += "(未预置指纹,已首次信任;建议填写指纹防中间人)"
	}
	add("连接 "+addr, "主机指纹 "+keyNote, true)

	// 安装脚本本身很快,但慢盘解压/系统加固可能超过一分钟。
	timer := time.AfterFunc(3*time.Minute, func() { _ = client.Close() })
	defer timer.Stop()
	defer func() { _, _ = sshRun(client, "rm -rf "+shellQuote(req.Dir), nil) }()

	mkdirCmd := "mkdir -p " + shellQuote(req.Dir) + " && cat > " + shellQuote(req.Dir+"/pkg.tgz")
	if out, err := sshRun(client, mkdirCmd, data); err != nil {
		return fail("上传安装包", fmt.Errorf("%v: %s", err, tail(out, 2000)))
	}
	add("上传安装包", fmt.Sprintf("%s/pkg.tgz (%d 字节)", req.Dir, len(data)), true)

	installCmd := "set -e\ncd " + shellQuote(req.Dir) + "\ntar xzf pkg.tgz\n" +
		"if [ \"$(id -u)\" -eq 0 ]; then sh ./install.sh; else sudo -n sh ./install.sh; fi"
	out, err := sshRun(client, installCmd, nil)
	if err != nil {
		return fail("执行 install.sh", fmt.Errorf("%v: %s", err, tail(out, 4000)))
	}
	add("执行 install.sh", "二进制校验、证书就位 /etc/zz、镜像构建、compose 拉起完成", true)

	// install.sh 会把 agent_id / 指纹打印出来;再独立确认一次容器状态
	// (selfcheck 在新容器入口内执行,未全绿容器不会保持 running)。
	verify := "cd /opt/zz-agent && docker compose ps zz-agent; " +
		"sed -n 's/.*\"agent_id\": *\"\\([^\"]*\\)\".*/agent_id=\\1/p; s/.*\"cert_fp\": *\"\\([^\"]*\\)\".*/fingerprint=\\1/p' /etc/zz/manifest.json"
	vout, verr := sshRun(client, verify, nil)
	if verr != nil {
		return fail("校验 agent 容器", fmt.Errorf("%v: %s", verr, tail(vout, 2000)))
	}
	add("校验 agent 容器", strings.TrimSpace(vout), true)

	// 安装输出可能包含 agent_id/指纹,原样回显给管理员核对。
	if s := lastLines(out, 12); s != "" {
		add("安装输出(末尾)", s, true)
	}
	return steps, nil
}

func sshRun(client *ssh.Client, cmd string, stdin []byte) (string, error) {
	s, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	var buf bytes.Buffer
	s.Stdout = &buf
	s.Stderr = &buf
	if stdin != nil {
		s.Stdin = bytes.NewReader(stdin)
	}
	err = s.Run(cmd)
	return buf.String(), err
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
