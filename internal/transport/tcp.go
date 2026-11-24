package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"zz/internal/proto"
)

// yamuxCfg:连接写超时 10s,流打开超时 10s,keepalive 15s。
func yamuxCfg() *yamux.Config {
	c := yamux.DefaultConfig()
	c.EnableKeepAlive = true
	c.KeepAliveInterval = 15 * time.Second
	c.ConnectionWriteTimeout = 10 * time.Second
	c.StreamOpenTimeout = 10 * time.Second
	c.MaxStreamWindowSize = 1 << 20
	c.LogOutput = io.Discard
	return c
}

// tcpSession 是一条 TCP+TLS+yamux 会话。seq 是到达序(仅接受侧用于
// 单活判定:新控制流到来时驱逐 seq 更小的会话)。
type tcpSession struct {
	raw     net.Conn
	sess    *yamux.Session
	pin     Pin
	seq     int64
	evicted bool // 被单活驱逐主动关闭,不算异常
}

func (s *tcpSession) close() { s.raw.Close() }

// tcpTunnel 把同指纹的一组 yamux 会话聚合成一条逻辑 Conn。
// 拨号侧建 K 条会话;接受侧按指纹吸收到达的会话。
// 任一会话意外死亡 → 整条 Conn 重建(不引入"部分存活"状态)。
type tcpTunnel struct {
	mu       sync.Mutex
	sessions []*tcpSession
	lanes    []*tcpLane
	dead     bool
	ctrlSeq  int64 // 当前控制流所在会话的 seq
	nextRR   int   // 拨号侧数据流轮询游标

	streamQ  chan roleStream
	recvQ    chan []byte
	closeCh  chan struct{}
	closeOne sync.Once
	onDead   func() // 接受侧:从 listener 注册表摘除

	remoteAddr net.Addr
	pin        Pin
}

type roleStream struct {
	role proto.Role
	s    Stream
}

// tcpLane 是一条数据报 lane('L' 流):[u32 len][数据报帧] 序列。
type tcpLane struct {
	s   Stream
	wmu sync.Mutex
}

func newTCPTunnel(pin Pin, remote net.Addr, onDead func()) *tcpTunnel {
	return &tcpTunnel{
		streamQ:    make(chan roleStream, 64),
		recvQ:      make(chan []byte, 256),
		closeCh:    make(chan struct{}),
		onDead:     onDead,
		remoteAddr: remote,
		pin:        pin,
	}
}

// addSession 挂接一条会话并启动接受循环。
func (t *tcpTunnel) addSession(s *tcpSession) {
	t.mu.Lock()
	if t.dead {
		t.mu.Unlock()
		s.close()
		return
	}
	t.sessions = append(t.sessions, s)
	t.mu.Unlock()
	go t.acceptLoop(s)
}

// acceptLoop 处理对端打开的流:peek 角色后分发。
func (t *tcpTunnel) acceptLoop(s *tcpSession) {
	for {
		ys, err := s.sess.AcceptStream()
		if err != nil {
			t.sessionDied(s)
			return
		}
		role, st, err := peekRole(ys)
		if err != nil {
			continue
		}
		switch role {
		case proto.RoleLane:
			lane := &tcpLane{s: st}
			t.addLane(lane)
			go t.laneLoop(lane)
		case proto.RoleControl, proto.RoleData:
			if role == proto.RoleControl {
				t.controlArrived(s)
			}
			select {
			case t.streamQ <- roleStream{role, st}:
			case <-t.closeCh:
				st.Close()
				return
			}
		default:
			// 未知角色:防御性关闭该流,隧道不动
			st.Close()
		}
	}
}

// controlArrived 实现单活:新控制流落在更新会话上时,驱逐所有更旧的
// 会话(对端一定是整池重建)。同会话重开控制流不算切换。
func (t *tcpTunnel) controlArrived(s *tcpSession) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctrlSeq != 0 && t.ctrlSeq != s.seq {
		for _, ss := range t.sessions {
			if ss.seq < s.seq {
				ss.evicted = true
				go ss.close()
			}
		}
	}
	t.ctrlSeq = s.seq
}

// sessionDied 处理会话退出:主动驱逐只摘除;意外死亡整条 Conn 关闭
// (任一死 = 整池重建,不引入部分存活状态)。
func (t *tcpTunnel) sessionDied(s *tcpSession) {
	t.mu.Lock()
	t.sessions = removeSession(t.sessions, s)
	t.mu.Unlock()
	if s.evicted {
		return
	}
	t.Close()
}

func removeSession(list []*tcpSession, s *tcpSession) []*tcpSession {
	for i, ss := range list {
		if ss == s {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

// addLane 注册 lane 并择新使用。
func (t *tcpTunnel) addLane(l *tcpLane) {
	t.mu.Lock()
	if t.dead {
		t.mu.Unlock()
		l.s.Close()
		return
	}
	t.lanes = append(t.lanes, l)
	t.mu.Unlock()
}

func (t *tcpTunnel) removeLane(l *tcpLane) {
	t.mu.Lock()
	for i, ll := range t.lanes {
		if ll == l {
			t.lanes = append(t.lanes[:i], t.lanes[i+1:]...)
			break
		}
	}
	t.mu.Unlock()
}

// laneLoop 读 lane 帧进 recvQ。
func (t *tcpTunnel) laneLoop(l *tcpLane) {
	defer t.removeLane(l)
	for {
		b, err := readLaneFrame(l.s)
		if err != nil {
			l.s.Close()
			return
		}
		select {
		case t.recvQ <- b:
		case <-t.closeCh:
			return
		}
	}
}

// ---- Conn 接口实现 ----

var errTunnelDead = errors.New("transport: tcp tunnel closed")

func (t *tcpTunnel) OpenStream(ctx context.Context, role proto.Role) (Stream, error) {
	t.mu.Lock()
	if t.dead || len(t.sessions) == 0 {
		t.mu.Unlock()
		return nil, errTunnelDead
	}
	sess := t.sessions[t.nextRR%len(t.sessions)]
	t.nextRR++
	t.mu.Unlock()

	type res struct {
		s   Stream
		err error
	}
	ch := make(chan res, 1)
	go func() {
		ys, err := sess.sess.OpenStream()
		if err != nil {
			ch <- res{err: err}
			return
		}
		if err := writeRole(ys, role); err != nil {
			ys.Close()
			ch <- res{err: err}
			return
		}
		ch <- res{s: ys}
	}()
	select {
	case r := <-ch:
		return r.s, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.closeCh:
		return nil, errTunnelDead
	}
}

func (t *tcpTunnel) AcceptStream(ctx context.Context) (proto.Role, Stream, error) {
	select {
	case rs := <-t.streamQ:
		return rs.role, rs.s, nil
	case <-t.closeCh:
		return 0, nil, ErrClosed
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func (t *tcpTunnel) SendDatagram(b []byte) error {
	t.mu.Lock()
	if t.dead || len(t.lanes) == 0 {
		t.mu.Unlock()
		return errors.New("transport: no datagram lane")
	}
	lane := t.lanes[len(t.lanes)-1]
	t.mu.Unlock()
	return writeLaneFrame(lane.s, b)
}

func (t *tcpTunnel) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	select {
	case b := <-t.recvQ:
		return b, nil
	case <-t.closeCh:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *tcpTunnel) RemoteAddr() net.Addr { return t.remoteAddr }

func (t *tcpTunnel) PeerPin() Pin { return t.pin }

func (t *tcpTunnel) Transport() string { return "tcp" }

// Close 关闭整条 Conn(全部会话)。幂等。
func (t *tcpTunnel) Close() error {
	t.closeOne.Do(func() {
		t.mu.Lock()
		t.dead = true
		sessions := append([]*tcpSession(nil), t.sessions...)
		lanes := append([]*tcpLane(nil), t.lanes...)
		t.sessions = nil
		t.lanes = nil
		t.mu.Unlock()
		for _, s := range sessions {
			s.close()
		}
		for _, l := range lanes {
			l.s.Close()
		}
		close(t.closeCh)
		if t.onDead != nil {
			t.onDead()
		}
	})
	return nil
}

// dialTCPSession 建立单条 TCP+TLS+yamux 会话。
func dialTCPSession(ctx context.Context, addr string, tlsCfg *tls.Config) (*tcpSession, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(raw, tlsCfg)
	hsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := tc.HandshakeContext(hsCtx); err != nil {
		raw.Close()
		return nil, err
	}
	pin := pinFromTLSState(tc.ConnectionState())
	if pin == "" {
		raw.Close()
		return nil, errors.New("transport: tcp peer presented no certificate")
	}
	sess, err := yamux.Client(tc, yamuxCfg())
	if err != nil {
		raw.Close()
		return nil, err
	}
	return &tcpSession{raw: tc, sess: sess, pin: pin}, nil
}
