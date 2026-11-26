package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"zz/internal/proto"
)

// DefaultTCPConns 是 TCP fallback 池大小(K 条会话)。
const DefaultTCPConns = 3

// lastGoodTTL 是 last-good 传输记录的有效期:期间优先复用上次成功的
// 载体,避免每次拨号都先吃一次 QUIC 超时。
const lastGoodTTL = time.Hour

// sessionSeq 给接受侧到达的 TCP 会话编号(单活判定用)。
var sessionSeq atomic.Int64

func nextSessionSeq() int64 { return sessionSeq.Add(1) }

// Dialer 拨号器:prefer-quic,QUIC 3s 超时后回退 TCP;last-good 记录
// 上次成功的载体(TTL 1h),期间先试它。
type Dialer struct {
	ALPN         string
	ServerPin    Pin
	ServerPins   []Pin            // 轮换期:新旧指纹任一匹配即接受
	Cert         *tls.Certificate // 可选:对端要求客户端证书时使用
	ForceTCP     bool             // 测试/诊断:强制 TCP
	ForceQUIC    bool             // 测试/诊断:强制 QUIC
	QUICTimeout  time.Duration    // 默认 3s
	TCPConns     int              // 默认 3
	LastGoodPath string           // 可选:last-good 缓存文件
}

type lastGood struct {
	Transport string    `json:"transport"`
	At        time.Time `json:"at"`
}

func (d *Dialer) verifyPeer() func([][]byte, [][]*x509.Certificate) error {
	pins := d.ServerPins
	if len(pins) == 0 && d.ServerPin != "" {
		pins = []Pin{d.ServerPin}
	}
	if len(pins) == 1 {
		return VerifyPeerPin(pins[0])
	}
	return VerifyPeerPins(pins)
}

func (d *Dialer) quicTimeout() time.Duration {
	if d.QUICTimeout > 0 {
		return d.QUICTimeout
	}
	return 3 * time.Second
}

func (d *Dialer) tcpConns() int {
	if d.TCPConns > 0 {
		return d.TCPConns
	}
	return DefaultTCPConns
}

// Dial 建立到 addr 的连接,返回实际使用的载体由 Conn.Transport() 给出。
func (d *Dialer) Dial(ctx context.Context, addr string) (Conn, error) {
	if d.ServerPin == "" && len(d.ServerPins) == 0 {
		return nil, errors.New("transport: dialer has no server pin")
	}
	if d.ForceQUIC {
		return d.dialQUIC(ctx, addr)
	}
	if d.ForceTCP {
		return d.dialTCP(ctx, addr)
	}
	last, _ := d.readLastGood()
	if last.Transport == "tcp" && time.Since(last.At) < lastGoodTTL {
		c, err := d.dialTCP(ctx, addr)
		if err == nil {
			d.writeLastGood("tcp")
			return c, nil
		}
		d.clearLastGood()
		// 落回正常顺序:QUIC 优先
	}
	qctx, cancel := context.WithTimeout(ctx, d.quicTimeout())
	defer cancel()
	qc, qerr := d.dialQUIC(qctx, addr)
	if qerr == nil {
		d.writeLastGood("quic")
		return qc, nil
	}
	tc, terr := d.dialTCP(ctx, addr)
	if terr == nil {
		d.writeLastGood("tcp")
		return tc, nil
	}
	return nil, fmt.Errorf("transport: dial %s failed: quic: %v; tcp: %v", addr, qerr, terr)
}

func (d *Dialer) dialQUIC(ctx context.Context, addr string) (Conn, error) {
	cfg := &tls.Config{
		NextProtos:            []string{d.ALPN},
		MinVersion:            tls.VersionTLS13,
		InsecureSkipVerify:    true, // 身份完全由指纹固定,不信 CA 链
		VerifyPeerCertificate: d.verifyPeer(),
	}
	if d.Cert != nil {
		cfg.Certificates = []tls.Certificate{*d.Cert}
	}
	c, err := quic.DialAddr(ctx, addr, cfg, quicDialConfig())
	if err != nil {
		return nil, err
	}
	pin := pinFromTLSState(c.ConnectionState().TLS)
	if pin == "" {
		c.CloseWithError(0, "no peer cert")
		return nil, errors.New("transport: quic peer presented no certificate")
	}
	return &quicConn{c: c, pin: pin}, nil
}

// dialTCP 建 K 条会话的池;首条失败即失败(整池语义),全部成功才返回。
// 数据报 lane 固定开在第 2 条会话上(控制流由上层首先打开,自然落在
// 第 1 条;数据流轮询)。
func (d *Dialer) dialTCP(ctx context.Context, addr string) (Conn, error) {
	cfg := &tls.Config{
		NextProtos:            []string{d.ALPN},
		MinVersion:            tls.VersionTLS13,
		InsecureSkipVerify:    true,
		VerifyPeerCertificate: d.verifyPeer(),
	}
	if d.Cert != nil {
		cfg.Certificates = []tls.Certificate{*d.Cert}
	}
	tun := newTCPTunnel("", nil, nil)
	for i := 0; i < d.tcpConns(); i++ {
		s, err := dialTCPSession(ctx, addr, cfg)
		if err != nil {
			tun.Close()
			return nil, fmt.Errorf("transport: tcp pool dial %d/%d: %w", i+1, d.tcpConns(), err)
		}
		s.seq = nextSessionSeq()
		tun.addSession(s)
	}
	tun.mu.Lock()
	if tun.dead || len(tun.sessions) == 0 {
		// TLS 1.3 客户端可能先于服务端完成握手;错误指纹的池在
		// 建立瞬间就被服务端掐死——整池判死,返回错误
		tun.mu.Unlock()
		tun.Close()
		return nil, errTunnelDead
	}
	laneSess := tun.sessions[1%len(tun.sessions)]
	if tun.pin == "" {
		tun.pin = tun.sessions[0].pin
	}
	if tun.remoteAddr == nil {
		tun.remoteAddr = tun.sessions[0].raw.RemoteAddr()
	}
	tun.mu.Unlock()
	// 数据报 lane:第 2 条会话上开 'L' 流
	ys, err := laneSess.sess.OpenStream()
	if err != nil {
		tun.Close()
		return nil, err
	}
	if err := writeRole(ys, proto.RoleLane); err != nil {
		ys.Close()
		tun.Close()
		return nil, err
	}
	lane := &tcpLane{s: ys}
	tun.addLane(lane)
	go tun.laneLoop(lane)
	return tun, nil
}

func (d *Dialer) readLastGood() (lastGood, error) {
	if d.LastGoodPath == "" {
		return lastGood{}, os.ErrNotExist
	}
	b, err := os.ReadFile(d.LastGoodPath)
	if err != nil {
		return lastGood{}, err
	}
	var lg lastGood
	if err := json.Unmarshal(b, &lg); err != nil {
		return lastGood{}, err
	}
	return lg, nil
}

func (d *Dialer) writeLastGood(transport string) {
	if d.LastGoodPath == "" {
		return
	}
	b, _ := json.Marshal(lastGood{Transport: transport, At: time.Now()})
	tmp := d.LastGoodPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, d.LastGoodPath)
}

func (d *Dialer) clearLastGood() {
	if d.LastGoodPath == "" {
		return
	}
	_ = os.Remove(d.LastGoodPath)
}
