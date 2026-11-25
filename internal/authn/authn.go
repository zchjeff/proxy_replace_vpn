//go:build !agent && !client

// Package authn:密码哈希(Argon2id)、opaque token、登录限速锁定、
// TOTP、设备证书(Ed25519 自建 CA 签发/校验)。
package authn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/argon2"

	"zz/internal/store"
	"zz/internal/transport"
)

// ---- Argon2id ----

const (
	argonTime    = 1
	argonMemory  = 64 * 1024 // 64MB
	argonThreads = 4
	argonKeyLen  = 32
)

// HashPassword 生成 PHC 风格编码。
func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("argon2id$m=%d,t=%d,p=%d$%s$%s",
		argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword 校验 PHC 编码。恒定时间比较。
func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != "argon2id" {
		return false
	}
	var m uint32 = 64 * 1024
	var t uint32 = 1
	var p uint32 = 4
	if _, err := fmt.Sscanf(parts[1], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, m, uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---- opaque token ----

// NewToken 返回 (token, sha256-hex)。token 只在签发时可见;哈希与
// HashToken 完全一致(对 token 字符串取 SHA-256)。
func NewToken() (string, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	token := base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token), nil
}

// HashToken 计算存储哈希。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ---- 登录限速 / 锁定 ----

const (
	maxFails     = 5
	lockDuration = 10 * time.Minute
	failWindow   = 10 * time.Minute
)

type loginState struct {
	fails       int
	firstFail   time.Time
	lockedUntil time.Time
}

// Limiter 内存级登录限速(重启即清零,与 DB 状态独立)。
type Limiter struct {
	mu sync.Mutex
	m  map[string]*loginState
}

func NewLimiter() *Limiter { return &Limiter{m: make(map[string]*loginState)} }

// Allowed 检查是否允许尝试登录。
func (l *Limiter) Allowed(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.m[key]
	if st == nil {
		return true
	}
	if time.Now().Before(st.lockedUntil) {
		return false
	}
	return true
}

// Fail 记录一次失败,达到阈值则锁定。
func (l *Limiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	st := l.m[key]
	if st == nil || now.Sub(st.firstFail) > failWindow {
		st = &loginState{firstFail: now}
		l.m[key] = st
	}
	st.fails++
	if st.fails >= maxFails {
		st.lockedUntil = now.Add(lockDuration)
		st.fails = 0
		st.firstFail = now
	}
}

// Success 清零。
func (l *Limiter) Success(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, key)
}

// Reset 解除某账号的失败计数与锁定(S7 管理员解锁)。
func (l *Limiter) Reset(key string) {
	l.Success(key)
}

// ---- TOTP ----

// GenerateTOTP 生成 base32 secret(控制台管理员二次验证)。
func GenerateTOTP() (string, error) {
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "zz", AccountName: "console", Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		return "", err
	}
	return key.Secret(), nil
}

// ValidateTOTP 校验一次性验证码(±1 窗口)。
func ValidateTOTP(secret, code string) bool {
	if secret == "" || code == "" {
		return false
	}
	return totp.Validate(code, secret)
}

// ---- 设备证书 CA ----

// ---- 密码登录流程 ----

// PasswordLogin 完整密码登录:限速 → 用户查找 → Argon2 校验。
// 返回用户或 (nil, nil)=用户不存在(调用方统一回 E1001)。
func PasswordLogin(ctx context.Context, st *store.Store, limiter *Limiter, user, password string) (*store.User, error) {
	if !limiter.Allowed(user) {
		return nil, ErrLocked
	}
	u, err := st.UserByName(ctx, user)
	if err != nil {
		return nil, err
	}
	if u == nil || u.Status != "active" || !VerifyPassword(u.PasswordHash, password) {
		limiter.Fail(user)
		return nil, nil
	}
	limiter.Success(user)
	return u, nil
}

// ErrLocked 账号/来源被限速锁定。
var ErrLocked = errors.New("authn: 登录尝试过多,已临时锁定")

// IssueDeviceCert 用设备 CA 给用户公钥签设备证书(serial 唯一)。
// 返回 DER。
func IssueDeviceCert(caCert *x509.Certificate, caPriv ed25519.PrivateKey, userID int64, pubPEM string) ([]byte, string, error) {
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil {
		return nil, "", errors.New("authn: bad public key PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, "", err
	}
	edPub, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, "", errors.New("authn: device key must be Ed25519")
	}
	serialBig, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, "", err
	}
	serial := serialBig.String()
	tmpl := &x509.Certificate{
		SerialNumber: serialBig,
		Subject:      pkix.Name{CommonName: fmt.Sprintf("zz-device-%d", userID)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, edPub, caPriv)
	if err != nil {
		return nil, "", err
	}
	return der, serial, nil
}

// VerifyDeviceCert 是 TLS VerifyPeerCertificate 回调:链到自建 CA 即可
// (吊销与过期由会话层查库)。
func VerifyDeviceCert(caPool *x509.CertPool) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return nil // 无证书走密码认证
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return err
		}
		_, err = leaf.Verify(x509.VerifyOptions{
			Roots:     caPool,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		})
		return err
	}
}

// DeviceFP 返回设备证书指纹(用于会话绑定/审计)。
func DeviceFP(rawCerts [][]byte) transport.Pin {
	if len(rawCerts) == 0 {
		return ""
	}
	return transport.Fingerprint(rawCerts[0])
}
