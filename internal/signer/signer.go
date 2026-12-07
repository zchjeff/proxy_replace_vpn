//go:build !agent && !client

// Package signer:ZZ 服务端的密钥管理与签发。三类密钥物(均 0600,
// /etc/zz/keys/):
//
//	tunnel.crt/key   ZZ 隧道证书(EC P-256 自签,10 年)——身份 = 指纹
//	config.ed25519   配置签名对(公钥进 agent policy.yaml)
//	device-ca.crt/key 设备 CA(Ed25519 自签,10 年)
//
// agent 安装物料(镜像分发):生成一次性 agent 证书对 + policy.yaml +
// cap.yaml + compose.yaml(解压即 compose 项目,镜像写死完整引用)+
// manifest.json,打包 tar.gz;一次性下载 token(24h,sha256 入库)。
// 物料不含二进制与安装脚本——镜像由 make build-agent-image 预先发布。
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
	Mode         string // "image"(镜像分发) 或 "source"(目标机源码自建)
	ImageRef     string // 镜像模式为完整镜像引用;源码模式为本地镜像名 zz-agent:<cloud>
	ListenAddr   string // agent 监听地址(0.0.0.0:<port>,与 ZZ 拨号的 endpoint 端口一致)
	AgentCertFP  transport.Pin
	CertNotAfter time.Time // agent 证书到期时间(S9 展示/轮换)
}

// AgentPackageOptions 是生成安装物料的入参。
type AgentPackageOptions struct {
	CloudID  string
	CapCIDRs []string
	Image    string // 镜像仓库;SourceTar 为空时使用(空则 registry.example 占位)
	Tag      string // 镜像 tag / 源码构建写入的版本;空则当前版本
	// SourceTar 非空表示源码自建物料:归档解到包内 src/,并额外写
	// Dockerfile 与 .dockerignore,compose.yaml 用 build: 现场构建镜像。
	SourceTar []byte
	// ListenPort 是 agent 监听端口,写进 policy.yaml 的 tunnel.listen。
	// 必须与 ZZ 拨号的 endpoint 端口一致;0 表示默认 443。
	ListenPort uint16
}

// BuildAgentPackage 为云上 agent 生成一次性安装物料:
// 物料解压即 docker compose 项目 zz-agent-<cloud>/{compose.yaml,
// manifest.json, etc/zz/{certs/{agent.crt,agent.key},policy.yaml,
// cap.yaml}},不含二进制与安装脚本。
//
// 两种形态:
//   - 镜像分发(SourceTar 为空):compose.yaml 写死 <image>:<tag>,由
//     make build-agent-image / push-agent-image 预先发布,目标机
//     docker compose up -d 即装机;
//   - 源码自建(SourceTar 非空):包内另有 Dockerfile/.dockerignore/src/
//     (仅 agent 所需源码子集,不含 signer/store/console),目标机
//     docker compose up -d --build 现场构建,无需镜像仓库。
//
// agent 证书对只在物料内出现,ZZ 侧打包后即删私钥文件。capCIDRs 来自
// 云登记表,预填进物料 cap.yaml(装机后只能上机改)。
// listen 默认 0.0.0.0:443;opt.ListenPort 非 0 时改用该端口(与 endpoint 一致)。
func (s *Signer) BuildAgentPackage(outDir string, opt AgentPackageOptions) (*AgentPackage, error) {
	cloudID := opt.CloudID
	tag := opt.Tag
	if tag == "" {
		tag = buildinfo.Version
	}
	listenPort := opt.ListenPort
	if listenPort == 0 {
		listenPort = 443
	}
	listenAddr := fmt.Sprintf("0.0.0.0:%d", listenPort)
	sourceMode := len(opt.SourceTar) > 0
	imageRef := "zz-agent:" + cloudID // 源码模式的本地镜像名
	mode := "source"
	if !sourceMode {
		mode = "image"
		image := opt.Image
		if image == "" {
			// 未配置镜像仓库时的占位(部署方应在 server.yaml 配置真实地址)。
			image = "registry.example/zz/zz-agent"
		}
		imageRef = image + ":" + tag
	}
	root := filepath.Join(outDir, "zz-agent-"+cloudID)
	if err := os.MkdirAll(filepath.Join(root, "etc", "zz", "certs"), 0o700); err != nil {
		return nil, err
	}
	cert, der, keyDER, err := newSelfSignedEC("zz-agent-"+cloudID, 10*365*24*time.Hour)
	if err != nil {
		return nil, err
	}
	if err := writePEM(filepath.Join(root, "etc/zz/certs/agent.crt"), "CERTIFICATE", der, 0o644); err != nil {
		return nil, err
	}
	if err := writePEM(filepath.Join(root, "etc/zz/certs/agent.key"), "PRIVATE KEY", keyDER, 0o600); err != nil {
		return nil, err
	}

	policyYAML := fmt.Sprintf(`# zz-agent 策略(安装物料生成,勿手改 zz.* 字段)
zz:
  sha256: "%s"
  sign_pubkey: "%s"
tunnel:
  listen: "0.0.0.0:%d"
  cert: /etc/zz/certs/agent.crt
  key: /etc/zz/certs/agent.key
state:
  dir: /var/lib/zz-agent
  on_start_without_config: refuse
log:
  level: info
  file: ""
cap: /etc/zz/cap.yaml
`, s.TunnelPin(), s.ConfigPubHex(), listenPort)
	if err := os.WriteFile(filepath.Join(root, "etc/zz/policy.yaml"), []byte(policyYAML), 0o600); err != nil {
		return nil, err
	}

	// cap.yaml:按云登记表预填(0600;装机后只能上机改)
	capYAML := &strings.Builder{}
	capYAML.WriteString("# 本云 VPC 网段 cap(来自 ZZ 云登记表,装机后只能上机改)\n")
	capYAML.WriteString("# 调整: 编辑本文件,或 docker compose exec zz-agent zz-agent agent cap set 10.0.0.0/8,172.16.0.0/12\n")
	capYAML.WriteString("cap_cidrs:\n")
	for _, cidr := range opt.CapCIDRs {
		capYAML.WriteString("  - " + cidr + "\n")
	}
	if len(opt.CapCIDRs) == 0 {
		capYAML.WriteString("  - 10.0.0.0/8\n")
	}
	if err := writeFileStr(filepath.Join(root, "etc/zz/cap.yaml"), capYAML.String(), 0o600); err != nil {
		return nil, err
	}
	// compose.yaml + 源码形态的构建文件
	compose := agentCompose(cloudID, imageRef, listenPort)
	if sourceMode {
		if err := writeSourceTree(root, opt.SourceTar); err != nil {
			return nil, fmt.Errorf("signer: 展开源码归档: %w", err)
		}
		if err := writeFileStr(filepath.Join(root, "Dockerfile"), agentBuildDockerfile, 0o644); err != nil {
			return nil, err
		}
		if err := writeFileStr(filepath.Join(root, ".dockerignore"), agentDockerignore, 0o644); err != nil {
			return nil, err
		}
		compose = agentComposeBuild(cloudID, tag, listenPort)
	}
	if err := writeFileStr(filepath.Join(root, "compose.yaml"), compose, 0o644); err != nil {
		return nil, err
	}

	agentID := "zz-" + cloudID + "-01"
	manifest := map[string]any{
		"cloud":            cloudID,
		"agent_id":         agentID,
		"cert_fp":          transport.Fingerprint(der).String(),
		"zz_tunnel_sha256": s.TunnelPin().String(),
		"mode":             mode,
		"image":            imageRef,
		"listen":           listenAddr,
		"version":          tag,
		"created_at":       time.Now().UTC().Format(time.RFC3339),
	}
	if sourceMode {
		manifest["source_sha256"] = config.SumHex(opt.SourceTar)
	}
	manifestJSON, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), manifestJSON, 0o644); err != nil {
		return nil, err
	}

	// 打包 tar.gz(归档保留 zz-agent-<cloud>/ 顶层目录);随后删除明文
	// 目录——私钥只存在于一次性归档里。
	archive, err := tarChild(outDir, "zz-agent-"+cloudID)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(root); err != nil {
		return nil, fmt.Errorf("signer: destroy plaintext package dir: %w", err)
	}

	return &AgentPackage{
		Dir:          root,
		ArchivePath:  archive,
		ManifestSHA:  config.SumHex(manifestJSON),
		AgentID:      agentID,
		Mode:         mode,
		ImageRef:     imageRef,
		ListenAddr:   listenAddr,
		AgentCertFP:  transport.Fingerprint(cert.Certificate[0]),
		CertNotAfter: cert.Leaf.NotAfter,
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
