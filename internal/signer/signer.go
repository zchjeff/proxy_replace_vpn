//go:build !agent && !client

// Package signer:ZZ 服务端的密钥管理与签发。三类密钥物(均 0600,
// /etc/zz/keys/):
//
//	tunnel.crt/key   ZZ 隧道证书(EC P-256 自签,10 年)——身份 = 指纹
//	config.ed25519   配置签名对(公钥进 agent policy.yaml)
//	device-ca.crt/key 设备 CA(Ed25519 自签,10 年)
//
// agent 安装包:生成一次性 agent 证书对 + policy.yaml + docker compose
// 物料(install.sh / Dockerfile / compose.yaml / docker-entrypoint.sh)+
// manifest.json,打包 tar.gz;一次性下载 token(24h,sha256 入库)。
package signer

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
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
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"zz/internal/buildinfo"
	"zz/internal/config"
	"zz/internal/transport"
)

// Signer 持有服务端全部密钥物。
type Signer struct {
	Dir        string
	TunnelCert tls.Certificate    // ZZ 隧道证书(两腿共用)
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
	Dir          string // 解包后的明文目录(打包后即删除,不保留私钥)
	ArchivePath  string // tar.gz
	ManifestSHA  string // manifest.json 的 sha256(交付校验)
	Token        string // 一次性下载 token(只在此处可见)
	AgentID      string // zz-<cloud>-01
	AgentCertFP  transport.Pin
	CertNotAfter time.Time // agent 证书到期时间(S9 展示/轮换)
}

// BuildAgentPackage 为云上 agent 生成一次性安装包:agent 证书对只在包
// 内出现,ZZ 侧构建后即删私钥文件。listen 形如 "0.0.0.0:443"。
// capCIDRs 来自云登记表,预填进包内 cap.yaml(装机后只能上机改)。
func (s *Signer) BuildAgentPackage(outDir, cloudID, agentName, listen string, capCIDRs []string, agentBinary string) (*AgentPackage, error) {
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return nil, err
	}
	// 安装包里必须带可执行的 zz-agent;找不到就直接报错,绝不产出一个
	// install.sh 装不了的空包。
	binPath, err := findAgentBinary(agentBinary)
	if err != nil {
		return nil, err
	}
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		return nil, fmt.Errorf("signer: read agent binary: %w", err)
	}
	binSum := sha256.Sum256(binBytes)
	if err := os.WriteFile(filepath.Join(outDir, "zz-agent"), binBytes, 0o755); err != nil {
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
	// docker compose 物料 + 安装脚本(证书/cap/policy 落宿主 /etc/zz,镜像挂载)
	if err := writeFileStr(filepath.Join(outDir, "docker-entrypoint.sh"), dockerEntrypoint, 0o755); err != nil {
		return nil, err
	}
	if err := writeFileStr(filepath.Join(outDir, "Dockerfile"), agentDockerfile, 0o644); err != nil {
		return nil, err
	}
	if err := writeFileStr(filepath.Join(outDir, "compose.yaml"), agentCompose, 0o644); err != nil {
		return nil, err
	}
	if err := writeFileStr(filepath.Join(outDir, "install.sh"), installScript, 0o755); err != nil {
		return nil, err
	}

	agentID := "zz-" + cloudID + "-01"
	manifest := map[string]any{
		"cloud":              cloudID,
		"agent":              agentName,
		"agent_id":           agentID,
		"cert_fp":            transport.Fingerprint(der).String(),
		"tunnel_cert_sha256": transport.Fingerprint(der).String(),
		"zz_tunnel_sha256":   s.TunnelPin().String(),
		"binary_sha256":      hex.EncodeToString(binSum[:]),
		"version":            buildinfo.Version,
		"created_at":         time.Now().UTC().Format(time.RFC3339),
	}
	manifestJSON, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(outDir, "manifest.json"), manifestJSON, 0o644); err != nil {
		return nil, err
	}

	// 打包 tar.gz;随后删除明文目录——私钥只存在于一次性归档里。
	archive, err := tarDir(outDir)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(outDir); err != nil {
		return nil, fmt.Errorf("signer: destroy plaintext package dir: %w", err)
	}

	return &AgentPackage{
		ArchivePath:  archive,
		ManifestSHA:  config.SumHex(manifestJSON),
		AgentID:      agentID,
		AgentCertFP:  transport.Fingerprint(cert.Certificate[0]),
		CertNotAfter: cert.Leaf.NotAfter,
	}, nil
}

// findAgentBinary 定位 zz-agent:显式路径 > 与当前可执行文件同目录 >
// PATH > 当前目录。服务端产物与 agent 产物在发行包里同目录。
func findAgentBinary(explicit string) (string, error) {
	candidates := []string{}
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "zz-agent"))
	}
	if p, err := exec.LookPath("zz-agent"); err == nil {
		candidates = append(candidates, p)
	}
	candidates = append(candidates, "zz-agent")
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("找不到 zz-agent 可执行文件(用 --agent-binary 指定,或放在 zz 同目录/PATH)")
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
