package transport

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"zz/internal/proto"
)

// quicDialConfig / quicListenConfig 是 QUIC 传输参数:应用层另有 10s
// 心跳探测,这里配 transport 层 keepalive 15s、空闲超时 60s,不开 0-RTT。
func quicDialConfig() *quic.Config {
	return &quic.Config{
		EnableDatagrams:      true,
		MaxIdleTimeout:       60 * time.Second,
		HandshakeIdleTimeout: 10 * time.Second,
		KeepAlivePeriod:      15 * time.Second,
	}
}

// quicConn 把一个 QUIC 连接适配为 Conn。数据报用原生 DATAGRAM。
type quicConn struct {
	c   *quic.Conn
	pin Pin
}

func (q *quicConn) OpenStream(ctx context.Context, role proto.Role) (Stream, error) {
	s, err := q.c.OpenStreamSync(ctx)
	if err != nil {
		return nil, err
	}
	if err := writeRole(s, role); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (q *quicConn) AcceptStream(ctx context.Context) (proto.Role, Stream, error) {
	s, err := q.c.AcceptStream(ctx)
	if err != nil {
		return 0, nil, err
	}
	return peekRole(s)
}

func (q *quicConn) SendDatagram(b []byte) error { return q.c.SendDatagram(b) }

func (q *quicConn) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	return q.c.ReceiveDatagram(ctx)
}

func (q *quicConn) RemoteAddr() net.Addr { return q.c.RemoteAddr() }

func (q *quicConn) PeerPin() Pin { return q.pin }

func (q *quicConn) Transport() string { return "quic" }

func (q *quicConn) Close() error { return q.c.CloseWithError(0, "closed") }

// pinFromTLSState 从 TLS 状态提取对端叶子证书指纹。
func pinFromTLSState(cs tls.ConnectionState) Pin {
	if len(cs.PeerCertificates) == 0 {
		return ""
	}
	return Fingerprint(cs.PeerCertificates[0].Raw)
}
