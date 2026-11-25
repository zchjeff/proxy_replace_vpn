//go:build !agent && !client

// Package signer:ZZ 服务端的密钥管理与签发。三类密钥物(均 0600,
// /etc/zz/keys/):
//
//	tunnel.crt/key   ZZ 隧道证书(EC P-256 自签,10 年)——身份 = 指纹
//	config.ed25519   配置签名对(公钥进 agent policy.yaml)
//	device-ca.crt/key 设备 CA(Ed25519 自签,10 年)
//
// agent 安装包:生成一次性 agent 证书对 + policy.yaml + install.sh +
// manifest.json,打包 tar.gz;一次性下载 token(24h,sha256 入库)。
package signer

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"zz/internal/config"
	"zz/internal/transport"
)

// Signer 持有服务端全部密钥物。
type Signer struct {
	Dir        string
	TunnelCert tls.Certificate   // ZZ 隧道证书(两腿共用)
	ConfigPriv ed25519.PrivateKey // 配置签名私钥
	ConfigPub  ed25519.PublicKey
	CACert     *x509.Certificate // 设备 CA
	CAPriv     ed25519.PrivateKey
}

// Init 打开或初始化密钥目录。
func Init(dir string) (*Signer, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Signer{Dir: dir}

	// 1) 隧道证书
	crtPath := filepath.Join(dir, "tunnel.crt")
	keyPath := filepath.Join(dir, "tunnel.key")
	if _, err := os.Stat(crtPath); os.IsNotExist(err) {
		cert, der, keyDER, err := newSelfSignedEC("zz-server", 10*365*24*time.Hour)
		if err != nil {
			return nil, err
		}
		if err := writePEM(crtPath, "CERTIFICATE", der, 0o644); err != nil {
			return nil, err
		}
		if err := writePEM(keyPath, "PRIVATE KEY", keyDER, 0o600); err != nil {
			return nil, err
		}
		s.TunnelCert = cert
	} else {
		cert, err := transport.LoadCert(crtPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("signer: load tunnel cert: %w", err)
		}
		s.TunnelCert = cert
	}

	// 2) 配置签名对
	cfgKeyPath := filepath.Join(dir, "config.ed25519")
	if _, err := os.Stat(cfgKeyPath); os.IsNotExist(err) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(cfgKeyPath, []byte(hex.EncodeToString(priv)), 0o600); err != nil {
			return nil, err
		}
		s.ConfigPriv, s.ConfigPub = priv, pub
	} else {
		raw, err := os.ReadFile(cfgKeyPath)
		if err != nil {
			return nil, err
		}
		priv, err := hex.DecodeString(string(raw))
		if err != nil || len(priv) != ed25519.PrivateKeySize {
			return nil, errors.New("signer: bad config.ed25519")
		}
		s.ConfigPriv = ed25519.PrivateKey(priv)
		s.ConfigPub = s.ConfigPriv.Public().(ed25519.PublicKey)
	}

	// 3) 设备 CA(Ed25519)
	caCrt := filepath.Join(dir, "device-ca.crt")
	caKey := filepath.Join(dir, "device-ca.key")
	if _, err := os.Stat(caCrt); os.IsNotExist(err) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
		tmpl := &x509.Certificate{
			SerialNumber:          serial,
			Subject:               pkix.Name{CommonName: "zz-device-ca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
		if err != nil {
			return nil, err
		}
		if err := writePEM(caCrt, "CERTIFICATE", der, 0o644); err != nil {
			return nil, err
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			return nil, err
		}
		if err := writePEM(caKey, "PRIVATE KEY", keyDER, 0o600); err != nil {
			return nil, err
		}
		s.CACert, s.CAPriv = mustParseCert(der), priv
	} else {
		pb, err := os.ReadFile(caCrt)
		if err != nil {
			return nil, err
		}
		blk, _ := pem.Decode(pb)
		if blk == nil {
			return nil, errors.New("signer: bad device-ca.crt")
		}
		s.CACert = mustParseCert(blk.Bytes)
		kb, err := os.ReadFile(caKey)
		if err != nil {
			return nil, err
		}
		kblk, _ := pem.Decode(kb)
		if kblk == nil {
			return nil, errors.New("signer: bad device-ca.key")
		}
		key, err := x509.ParsePKCS8PrivateKey(kblk.Bytes)
		if err != nil {
			return nil, err
		}
		s.CAPriv = key.(ed25519.PrivateKey)
	}
	return s, nil
}

// TunnelPin 是 ZZ 隧道证书指纹(agent policy.yaml 的 zz.sha256)。
func (s *Signer) TunnelPin() transport.Pin {
	return transport.Fingerprint(s.TunnelCert.Certificate[0])
}

// ConfigPubHex 是配置签名公钥(policy.yaml 的 zz.sign_pubkey)。
func (s *Signer) ConfigPubHex() string {
	return hex.EncodeToString(s.ConfigPub)
}

// SignConfig 编码并签名配置包,返回 (blob, sig, sha256hex)。
func (s *Signer) SignConfig(pkg *config.Package) (blob, sig []byte, sha string, err error) {
	blob = config.Encode(pkg)
	sig = config.Sign(s.ConfigPriv, blob)
	return blob, sig, config.SumHex(blob), nil
}

// AgentPackage 是安装包构建结果。
type AgentPackage struct {
	Dir         string   // 解包后的明文目录(仅服务端留存用于打包)
	ArchivePath string   // tar.gz
	ManifestSHA string   // manifest.json 的 sha256(交付校验)
	Token       string   // 一次性下载 token(只在此处可见)
	AgentCertFP transport.Pin
}

// BuildAgentPackage 为云上 agent 生成一次性安装包:agent 证书对只在包
// 内出现,ZZ 侧构建后即删私钥文件。listen 形如 "0.0.0.0:443"。
// capCIDRs 来自云登记表,预填进包内 cap.yaml(装机后只能上机改)。
func (s *Signer) BuildAgentPackage(outDir, cloudID, agentName, listen string, capCIDRs []string) (*AgentPackage, error) {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, err
	}
	cert, der, keyDER, err := newSelfSignedEC("zz-agent-"+cloudID, 10*365*24*time.Hour)
	if err != nil {
		return nil, err
	}
	if err := writePEM(filepath.Join(outDir, "agent.crt"), "CERTIFICATE", der, 0o644); err != nil {
		return nil, err
	}
	if err := writePEM(filepath.Join(outDir, "agent.key"), "PRIVATE KEY", keyDER, 0o600); err != nil {
		return nil, err
	}

	policyYAML := fmt.Sprintf(`# zz-agent 策略(安装包生成,勿手改 zz.* 字段)
zz:
  sha256: "%s"
  sign_pubkey: "%s"
tunnel:
  listen: "%s"
  cert: /etc/zz/certs/agent.crt
  key: /etc/zz/certs/agent.key
state:
  dir: /var/lib/zz-agent
  on_start_without_config: refuse
log:
  level: info
  file: ""
cap: /etc/zz/cap.yaml
`, s.TunnelPin(), s.ConfigPubHex(), listen)
	if err := os.WriteFile(filepath.Join(outDir, "policy.yaml"), []byte(policyYAML), 0o600); err != nil {
		return nil, err
	}

	// cap.yaml:按云登记表预填(0600;装机后只能上机改 zz agent cap set)
	capYAML := &strings.Builder{}
	capYAML.WriteString("# 本云 VPC 网段 cap(来自 ZZ 云登记表,装机后只能上机改)\n")
	capYAML.WriteString("# 调整: zz agent cap set 10.0.0.0/8,172.16.0.0/12\n")
	capYAML.WriteString("cap_cidrs:\n")
	for _, cidr := range capCIDRs {
		capYAML.WriteString("  - " + cidr + "\n")
	}
	if len(capCIDRs) == 0 {
		capYAML.WriteString("  - 10.0.0.0/8\n")
	}
	if err := writeFileStr(filepath.Join(outDir, "cap.yaml"), capYAML.String(), 0o600); err != nil {
		return nil, err
	}
	// systemd 单元 + 安装脚本
	if err := writeFileStr(filepath.Join(outDir, "zz-agent.service"), agentServiceUnit, 0o644); err != nil {
		return nil, err
	}
	if err := writeFileStr(filepath.Join(outDir, "install.sh"), installScript, 0o755); err != nil {
		return nil, err
	}

	manifest := map[string]any{
		"cloud":              cloudID,
		"agent":              agentName,
		"tunnel_cert_sha256": transport.Fingerprint(der).String(),
		"created_at":         time.Now().UTC().Format(time.RFC3339),
	}
	manifestJSON, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), manifestJSON, 0o644); err != nil {
		return nil, err
	}

	// 打包 tar.gz
	archive, err := tarDir(outDir)
	if err != nil {
		return nil, err
	}

	return &AgentPackage{
		Dir:         outDir,
		ArchivePath: archive,
		ManifestSHA: config.SumHex(manifestJSON),
		AgentCertFP: transport.Fingerprint(cert.Certificate[0]),
	}, nil
}

// ---- 内部辅助 ----

func mustParseCert(der []byte) *x509.Certificate {
	c, err := x509.ParseCertificate(der)
	if err != nil {
		panic("signer: parse cert: " + err.Error())
	}
	return c
}

func writePEM(path, blockType string, der []byte, perm os.FileMode) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), perm)
}

// newSelfSignedEC 生成 EC P-256 自签证书对(隧道用,身份=指纹)。
func newSelfSignedEC(cn string, ttl time.Duration) (cert tls.Certificate, der, keyDER []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(ttl),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return
	}
	keyDER, err = x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return
	}
	c, perr := x509.ParseCertificate(der)
	if perr != nil {
		err = perr
		return
	}
	cert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: c}
	return
}
