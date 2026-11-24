package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"time"

	"github.com/quic-go/quic-go"
)

// LegResult 是单栈(UDP/QUIC 或 TCP)探测结果。
type LegResult struct {
	Reachable bool          // 对端在对应端口上应答了 TLS
	Rejected  bool          // 传输层通,但在认证阶段拒绝了我们(预期行为)
	RTT       time.Duration // 到 TLS 握手(或被拒)的往返
	RemotePin Pin           // 抓到的对端证书指纹
	Err       string        // 不可达时的错误摘要
}

// ProbeResult 是双栈探测结果。
type ProbeResult struct {
	UDP LegResult
	TCP LegResult
}

// Probe 用一张丢弃型证书从两端各探一次:目的不是通过认证,而是确认
// 「端口开、握手有应答」并抓取对端证书指纹。探测不出正确客户端证书
// 时被拒(Rejected)是预期结果,说明四层防护的第 2 层在位。
func Probe(ctx context.Context, addr, alpn string, timeout time.Duration) *ProbeResult {
	r := &ProbeResult{}
	r.UDP = probeQUIC(ctx, addr, alpn, timeout)
	r.TCP = probeTCP(ctx, addr, alpn, timeout)
	return r
}

func captureTLSConfig(alpn string) (cfg *tls.Config, captured *Pin) {
	var pin Pin
	cfg = &tls.Config{
		NextProtos:         []string{alpn},
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) > 0 {
				pin = Fingerprint(rawCerts[0])
			}
			return nil // 探测阶段不校验,只抓指纹
		},
	}
	return cfg, &pin
}

func probeQUIC(ctx context.Context, addr, alpn string, timeout time.Duration) LegResult {
	probeCert, err := NewSelfSigned("zz-probe", nil, nil, 24*time.Hour)
	if err != nil {
		return LegResult{Err: err.Error()}
	}
	cfg, captured := captureTLSConfig(alpn)
	cfg.Certificates = []tls.Certificate{probeCert}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	c, err := quic.DialAddr(cctx, addr, cfg, quicDialConfig())
	rtt := time.Since(start)
	if err == nil {
		pin := pinFromTLSState(c.ConnectionState().TLS)
		c.CloseWithError(0, "probe done")
		return LegResult{Reachable: true, RTT: rtt, RemotePin: pin}
	}
	if *captured != "" {
		return LegResult{Reachable: true, Rejected: true, RTT: rtt, RemotePin: *captured}
	}
	return LegResult{Err: err.Error()}
}

func probeTCP(ctx context.Context, addr, alpn string, timeout time.Duration) LegResult {
	probeCert, err := NewSelfSigned("zz-probe", nil, nil, 24*time.Hour)
	if err != nil {
		return LegResult{Err: err.Error()}
	}
	cfg, captured := captureTLSConfig(alpn)
	cfg.Certificates = []tls.Certificate{probeCert}
	d := &net.Dialer{Timeout: timeout}
	start := time.Now()
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return LegResult{Err: err.Error()}
	}
	defer raw.Close()
	tc := tls.Client(raw, cfg)
	hsCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err = tc.HandshakeContext(hsCtx)
	rtt := time.Since(start)
	if err == nil {
		pin := pinFromTLSState(tc.ConnectionState())
		return LegResult{Reachable: true, RTT: rtt, RemotePin: pin}
	}
	if *captured != "" {
		return LegResult{Reachable: true, Rejected: true, RTT: rtt, RemotePin: *captured}
	}
	return LegResult{Err: err.Error()}
}

func (l LegResult) String() string {
	switch {
	case l.Reachable && !l.Rejected:
		return fmt.Sprintf("可达(握手成功) rtt=%s pin=%s", l.RTT, l.RemotePin.Colons())
	case l.Reachable:
		return fmt.Sprintf("可达但被拒(认证层拦截,预期) rtt=%s pin=%s", l.RTT, l.RemotePin.Colons())
	default:
		return fmt.Sprintf("不可达:%s", l.Err)
	}
}

func (p *ProbeResult) String() string {
	return fmt.Sprintf("UDP/QUIC: %s\nTCP/TLS:  %s", p.UDP, p.TCP)
}
