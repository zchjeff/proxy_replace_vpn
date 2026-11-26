// Package transport 实现双传输载体:QUIC(首选,原生 DATAGRAM 承载 UDP)
// 与 TCP+TLS 1.3+yamux 池(fallback,UDP 报文走专用 lane 流)。
//
// 每条流的首字节声明角色('C' 控制流 / 'O' 数据流 / 'L' 数据报 lane),
// 由发起方写入、transport 在 AcceptStream 时 peek 回放,接受侧不依赖流
// 顺序。身份一律用证书叶子 SHA-256 指纹固定(Pin),双向校验在 TLS 握手
// 内完成,错指纹连接在握手阶段即失败。
package transport

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"zz/internal/proto"
)

// Stream 是一条双向流(QUIC stream 或 yamux stream)。
type Stream interface {
	io.ReadWriteCloser
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
}

// Conn 是一条到对端的逻辑连接:QUIC 上是一个 QUIC 连接,TCP 上是同
// 指纹的 yamux 会话池(拨号侧)或会话聚合(接受侧)。UDP 报文经
// SendDatagram/ReceiveDatagram 收发,两载体共用同一帧编解码。
type Conn interface {
	// OpenStream 打开一条流并以 role 声明其角色(角色字节由 transport
	// 写入,上层不会忘写)。控制流必须是拨号后打开的第一条流(TCP 池
	// 上固定落在第 1 条会话)。
	OpenStream(ctx context.Context, role proto.Role) (Stream, error)
	AcceptStream(ctx context.Context) (proto.Role, Stream, error)
	SendDatagram(b []byte) error
	ReceiveDatagram(ctx context.Context) ([]byte, error)
	RemoteAddr() net.Addr
	PeerPin() Pin
	Transport() string
	Close() error
}

// Listener 在同一端口上监听 UDP(QUIC)与 TCP,接受侧统一产出 Conn。
type Listener interface {
	Accept(ctx context.Context) (Conn, error)
	Addr() net.Addr
	Close() error
}

// ErrClosed 在连接/监听器已关闭时返回。
var ErrClosed = fmt.Errorf("transport: closed")

// Pin 是证书叶子 SHA-256 指纹,规范形态为 64 位小写 hex。
type Pin string

// Fingerprint 计算证书 DER 的规范 Pin。
func Fingerprint(der []byte) Pin {
	sum := sha256.Sum256(der)
	return Pin(hex.EncodeToString(sum[:]))
}

// ParsePin 解析任意常见形态(带/不带冒号、大小写)为规范 Pin。
func ParsePin(s string) (Pin, error) {
	clean := strings.ToLower(strings.NewReplacer(":", "", " ", "").Replace(strings.TrimSpace(s)))
	if len(clean) != 64 {
		return "", fmt.Errorf("transport: bad pin %q (want 64 hex chars)", s)
	}
	if _, err := hex.DecodeString(clean); err != nil {
		return "", fmt.Errorf("transport: bad pin %q: %w", s, err)
	}
	return Pin(clean), nil
}

// Matches 报告 der 的指纹是否等于 p。
func (p Pin) Matches(der []byte) bool { return len(p) == 64 && string(p) == string(Fingerprint(der)) }

// Colons 返回 AA:BB:… 展示形态。
func (p Pin) Colons() string {
	raw := strings.ToLower(string(p))
	if len(raw) != 64 {
		return string(p)
	}
	var b strings.Builder
	for i := 0; i < 64; i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(strings.ToUpper(raw[i : i+2]))
	}
	return b.String()
}

func (p Pin) String() string { return string(p) }

// VerifyPeerPins 是证书轮换期使用的双指纹校验:新旧任一匹配即放行。
func VerifyPeerPins(pins []Pin) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return fmt.Errorf("transport: peer presented no certificate")
		}
		got := Fingerprint(rawCerts[0])
		for _, p := range pins {
			if p != "" && got == p {
				return nil
			}
		}
		return fmt.Errorf("transport: peer certificate fingerprint mismatch (got %s)", got.Colons())
	}
}

// VerifyPeerPin 返回 crypto/tls 的 VerifyPeerCertificate 回调:要求对端
// 叶子证书指纹与 pin 完全一致。配合 RequireAnyClientCert / InsecureSkipVerify
// 使用——身份完全由指纹决定,不引入 CA 信任。
func VerifyPeerPin(pin Pin) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return fmt.Errorf("transport: peer presented no certificate")
		}
		if got := Fingerprint(rawCerts[0]); got != pin {
			return fmt.Errorf("transport: peer certificate fingerprint mismatch (got %s, want %s)", got.Colons(), pin.Colons())
		}
		return nil
	}
}

// ServerConfig 是监听侧配置。ClientPin 非空(agent 隧道腿)时要求拨入方
// 证书指纹固定;否则可传 ClientVerify 做自定义设备证书校验(客户端腿)。
type ServerConfig struct {
	ALPN         string
	Cert         tls.Certificate
	ClientPin    Pin
	ClientVerify func(rawCerts [][]byte, chains [][]*x509.Certificate) error
	// AllowNoClientCert 允许无客户端证书接入(客户端腿:先密码后证书)。
	AllowNoClientCert bool
}

// serverTLS 构造监听侧 TLS 配置。MinVersion 1.3,不用 0-RTT。
func serverTLS(sc ServerConfig) *tls.Config {
	cfg := &tls.Config{
		Certificates: []tls.Certificate{sc.Cert},
		NextProtos:   []string{sc.ALPN},
		MinVersion:   tls.VersionTLS13,
	}
	switch {
	case sc.ClientPin != "":
		cfg.ClientAuth = tls.RequireAnyClientCert
		cfg.VerifyPeerCertificate = VerifyPeerPin(sc.ClientPin)
	case sc.ClientVerify != nil:
		cfg.ClientAuth = tls.RequestClientCert
		cfg.VerifyPeerCertificate = sc.ClientVerify
	default:
		cfg.ClientAuth = tls.NoClientCert
	}
	return cfg
}

// writeRole 在新开的流上写入角色字节(流的第一字节)。
func writeRole(s Stream, role proto.Role) error {
	_, err := s.Write([]byte{byte(role)})
	return err
}

// peekRole 读取并消费流首字节(角色声明)。角色属于传输层,上层拿到
// 的流从角色字节之后开始。
func peekRole(s Stream) (proto.Role, Stream, error) {
	var b [1]byte
	if _, err := io.ReadFull(s, b[:]); err != nil {
		s.Close()
		return 0, nil, fmt.Errorf("transport: read stream role: %w", err)
	}
	return proto.Role(b[0]), s, nil
}

// writeLaneFrame 在 lane 流上写一帧 [u32 len][payload]。
func writeLaneFrame(w Stream, payload []byte) error {
	var hdr [4]byte
	putU32(hdr[:], uint32(len(payload)))
	if err := w.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// readLaneFrame 从 lane 流读一帧。
func readLaneFrame(r Stream) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := u32(hdr[:])
	if n > 1<<20 {
		return nil, fmt.Errorf("transport: lane frame too large (%d)", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

func putU32(b []byte, v uint32) {
	b[0] = byte(v >> 24)
	b[1] = byte(v >> 16)
	b[2] = byte(v >> 8)
	b[3] = byte(v)
}

func u32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}
