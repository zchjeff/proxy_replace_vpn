package transport

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/quic-go/quic-go"
)

// DualListener 在同一 host:port 上同时监听 UDP(QUIC)与 TCP,
// 统一产出 Conn。QUIC:一个连接 = 一条隧道;TCP:同指纹的会话聚合
// 为一条隧道(拨号侧整池重建时,新会话并入同一隧道,由单活逻辑
// 驱逐旧会话)。
type DualListener struct {
	sc     ServerConfig
	ql     *quic.Listener
	tl     *net.TCPListener
	ch     chan Conn
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	tunnels map[Pin]*tcpTunnel
	closed  bool
}

// Listen 在 addr(host:port,同端口双栈)上监听。
func Listen(addr string, sc ServerConfig) (*DualListener, error) {
	udpConn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	ql, err := quic.Listen(udpConn, serverTLS(sc), quicDialConfig())
	if err != nil {
		udpConn.Close()
		return nil, err
	}
	tlRaw, err := net.Listen("tcp", addr)
	if err != nil {
		ql.Close()
		return nil, err
	}
	tl := tlRaw.(*net.TCPListener)
	ctx, cancel := context.WithCancel(context.Background())
	l := &DualListener{
		sc: sc, ql: ql, tl: tl,
		ch:      make(chan Conn, 16),
		ctx:     ctx,
		cancel:  cancel,
		tunnels: make(map[Pin]*tcpTunnel),
	}
	l.wg.Add(2)
	go l.acceptQUIC()
	go l.acceptTCP()
	return l, nil
}

func (l *DualListener) acceptQUIC() {
	defer l.wg.Done()
	for {
		c, err := l.ql.Accept(l.ctx)
		if err != nil {
			return
		}
		pin := pinFromTLSState(c.ConnectionState().TLS)
		if pin == "" && !l.sc.AllowNoClientCert {
			c.CloseWithError(0, "no client cert")
			continue
		}
		conn := &quicConn{c: c, pin: pin}
		select {
		case l.ch <- conn:
		case <-l.ctx.Done():
			conn.Close()
			return
		}
	}
}

func (l *DualListener) acceptTCP() {
	defer l.wg.Done()
	for {
		raw, err := l.tl.Accept()
		if err != nil {
			return
		}
		select {
		case <-l.ctx.Done():
			raw.Close()
			return
		default:
		}
		go l.handleTCPConn(raw)
	}
}

func (l *DualListener) handleTCPConn(raw net.Conn) {
	tc := tls.Server(raw, serverTLS(l.sc))
	hsCtx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
	defer cancel()
	if err := tc.HandshakeContext(hsCtx); err != nil {
		raw.Close()
		return
	}
	pin := pinFromTLSState(tc.ConnectionState())
	if pin == "" && !l.sc.AllowNoClientCert {
		raw.Close()
		return
	}
	sess, err := yamux.Server(tc, yamuxCfg())
	if err != nil {
		raw.Close()
		return
	}
	ts := &tcpSession{raw: tc, sess: sess, pin: pin, seq: nextSessionSeq()}

	if pin == "" {
		// 匿名客户端(密码认证):每条 TCP 会话独立成隧道,不聚合、
		// 不做单活 —— 不同客户端不能互并。
		tun := newTCPTunnel("", raw.RemoteAddr(), nil)
		select {
		case l.ch <- tun:
		case <-l.ctx.Done():
			ts.close()
			return
		}
		tun.addSession(ts)
		return
	}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		ts.close()
		return
	}
	tun := l.tunnels[pin]
	isNew := false
	if tun == nil {
		tun = newTCPTunnel(pin, raw.RemoteAddr(), func() {
			l.mu.Lock()
			delete(l.tunnels, pin)
			l.mu.Unlock()
		})
		l.tunnels[pin] = tun
		isNew = true
	}
	l.mu.Unlock()
	if isNew {
		// 新隧道交给 Accept;会话随即可并入
		select {
		case l.ch <- tun:
		case <-l.ctx.Done():
			tun.Close()
			ts.close()
			return
		}
	}
	tun.addSession(ts)
}

func (l *DualListener) Accept(ctx context.Context) (Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.ctx.Done():
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *DualListener) Addr() net.Addr { return l.ql.Addr() }

func (l *DualListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	tunnels := make([]*tcpTunnel, 0, len(l.tunnels))
	for _, t := range l.tunnels {
		tunnels = append(tunnels, t)
	}
	l.tunnels = nil
	l.mu.Unlock()

	l.cancel()
	l.ql.Close()
	l.tl.Close()
	for _, t := range tunnels {
		t.Close()
	}
	return nil
}
