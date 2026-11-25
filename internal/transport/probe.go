package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"strings"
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
		// TLS 1.3 下服务端校验客户端证书在握手收尾,拒绝只在首次
		// 使用时可见:开一条流探一次,死于证书告警即判被拒。
		rejected := false
		if s, serr := c.OpenStreamSync(cctx); serr != nil {
			rejected = certAlert(serr)
		} else {
			rejected = firstUseRejected(s, timeout)
		}
		c.CloseWithError(0, "probe done")
		if rejected {
			return LegResult{Reachable: true, Rejected: true, RTT: rtt, RemotePin: pin}
		}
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
		if firstUseRejected(tc, timeout) {
			return LegResult{Reachable: true, Rejected: true, RTT: rtt, RemotePin: pin}
		}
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

// firstUseRejected 在握手成功后做一次最小业务流读写,判定对端是否在
// 认证层拒绝了我们。TLS 1.3 下服务端的客户端证书校验发生在握手收尾,
// 证书告警只会随首次使用暴露:写一个非法角色字节再读 ——
//   - 死于证书告警   → 被拒(四层防护②在位,预期)
//   - 对端按非法角色正常关流 → 未在认证层拦截,握手即通过
func firstUseRejected(s Stream, timeout time.Duration) bool {
	_ = s.SetWriteDeadline(time.Now().Add(timeout))
	if _, err := s.Write([]byte{0xFF}); err != nil {
		return certAlert(err)
	}
	_ = s.SetReadDeadline(time.Now().Add(timeout))
	if _, err := s.Read(make([]byte, 1)); err != nil {
		return certAlert(err)
	}
	return false
}

// certAlert 判定错误是否 TLS 证书告警(认证层拒绝的形态)。
// 正常关流是 EOF/reset,超时是 deadline,都不含 certificate。
func certAlert(err error) bool {
	return err != nil && strings.Contains(err.Error(), "certificate")
}
