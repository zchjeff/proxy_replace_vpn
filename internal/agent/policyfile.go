// Package agent 是跑在各云 ECS 上的 zz-agent:单活隧道接入 ZZ、验签
// 加载签名配置、按通道转发 TCP/UDP 业务流。
package agent

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"zz/internal/policy"
	"zz/internal/transport"
)

// Policy 是 /etc/zz/policy.yaml 的解析结果。连接 ZZ 所需的一切都在
// 这里;业务白名单只来自签名配置包。
type Policy struct {
	// ZZ 接入
	ZZ struct {
		Sha256     string `yaml:"sha256"`      // ZZ 服务端证书指纹(安装时写死)
		SignPubkey string `yaml:"sign_pubkey"` // 配置签名公钥(hex Ed25519)
	} `yaml:"zz"`

	// 隧道监听(UDP 与 TCP 同端口)
	Tunnel struct {
		Listen string `yaml:"listen"`
		Cert   string `yaml:"cert"`
		Key    string `yaml:"key"`
	} `yaml:"tunnel"`

	// 状态目录与自举
	State struct {
		Dir                  string `yaml:"dir"`
		OnStartWithoutConfig string `yaml:"on_start_without_config"` // refuse
	} `yaml:"state"`

	// 日志
	Log struct {
		Level string `yaml:"level"`
		File  string `yaml:"file"`
	} `yaml:"log"`

	// cap 文件路径(默认与 policy.yaml 同目录的 cap.yaml)
	Cap string `yaml:"cap"`
}

// LoadPolicy 读取并校验 policy.yaml。
func LoadPolicy(path string) (*Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agent: read policy: %w", err)
	}
	var p Policy
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("agent: parse policy %s: %w", path, err)
	}
	if p.ZZ.Sha256 == "" {
		return nil, fmt.Errorf("agent: policy missing zz.sha256")
	}
	if p.ZZ.SignPubkey == "" {
		return nil, fmt.Errorf("agent: policy missing zz.sign_pubkey")
	}
	if p.Tunnel.Listen == "" {
		return nil, fmt.Errorf("agent: policy missing tunnel.listen")
	}
	if p.Tunnel.Cert == "" || p.Tunnel.Key == "" {
		return nil, fmt.Errorf("agent: policy missing tunnel.cert/key")
	}
	if p.State.Dir == "" {
		p.State.Dir = "/var/lib/zz-agent"
	}
	if p.State.OnStartWithoutConfig == "" {
		p.State.OnStartWithoutConfig = "refuse"
	}
	if p.State.OnStartWithoutConfig != "refuse" {
		return nil, fmt.Errorf("agent: state.on_start_without_config only supports \"refuse\"")
	}
	if p.Cap == "" {
		p.Cap = filepath.Join(filepath.Dir(path), "cap.yaml")
	}
	return &p, nil
}

// SignPub 解析签名公钥。
func (p *Policy) SignPub() (ed25519.PublicKey, error) {
	raw, err := hex.DecodeString(p.ZZ.SignPubkey)
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("agent: bad zz.sign_pubkey")
	}
	return ed25519.PublicKey(raw), nil
}

// ZZPin 解析 ZZ 证书指纹。
func (p *Policy) ZZPin() (transport.Pin, error) {
	return transport.ParsePin(p.ZZ.Sha256)
}

// LoadCapSet 加载本地 cap(0600 强制)。
func (p *Policy) LoadCapSet() (*policy.Set, error) {
	return policy.LoadCap(p.Cap)
}

// CapPath 返回 cap 文件路径。
func (p *Policy) CapPath() string { return p.Cap }
