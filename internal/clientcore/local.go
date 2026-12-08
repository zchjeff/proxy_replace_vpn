//go:build !agent

package clientcore

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"zz/internal/proto"
	"zz/internal/transport"
)

// listenLocalTCP 在客户端配置的本地端口范围内选一个空闲端口;
// 未配置范围(或范围已满)时退回系统随机端口。
func (c *Client) listenLocalTCP() (net.Listener, error) {
	if c.opts.PortMin <= 0 || c.opts.PortMax < c.opts.PortMin {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	for port := c.opts.PortMin; port <= c.opts.PortMax; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return ln, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

// listenLocalUDP 同上,UDP 版本。
func (c *Client) listenLocalUDP() (net.PacketConn, error) {
	if c.opts.PortMin <= 0 || c.opts.PortMax < c.opts.PortMin {
		return net.ListenPacket("udp", "127.0.0.1:0")
	}
	for port := c.opts.PortMin; port <= c.opts.PortMax; port++ {
		pc, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return pc, nil
		}
	}
	return net.ListenPacket("udp", "127.0.0.1:0")
}

func jsonMarshal(v any) ([]byte, error)   { return json.Marshal(v) }
func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
func minI(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// localTCP 是 tcp 通道的本地回环监听(127.0.0.1 自动端口)。
// 断链时保持监听,新连接立即断开(模拟 RST);重连后自动恢复。
type localTCP struct {
	channelID string
	ln        *net.TCPListener
	port      int
	status    *ChannelStatus
	client    *Client
	closeOnce sync.Once
}

// ConnectChannel 为通道开启本地监听。重复调用幂等,返回本地端口。
func (c *Client) ConnectChannel(channelID string) (int, error) {
	ch := c.channel(channelID)
	if ch == nil {
		return 0, &proto.Error{Code: proto.E2001}
	}
	if ch.View.Proto == "tcp" {
		return c.connectTCPChannel(channelID, ch)
	}
	return c.connectUDPChannel(channelID, ch)
}

// DisconnectChannel 停止本地监听。
// 锁内只做摘除,关闭动作放锁外:localUDP.close 经 sendUDPClose 会再拿
// listenersMu 删 udpRefs,持锁调用等于同 goroutine 重入,必死锁。
func (c *Client) DisconnectChannel(channelID string) {
	c.listenersMu.Lock()
	var lt *localTCP
	if l := c.listeners[channelID]; l != nil {
		lt = l
		delete(c.listeners, channelID)
	}
	var lu *localUDP
	if l := c.udps[channelID]; l != nil {
		lu = l
		delete(c.udps, channelID)
	}
	c.listenersMu.Unlock()
	if lt != nil {
		lt.closeOnce.Do(func() { lt.ln.Close() })
	}
	if lu != nil {
		lu.close()
	}
	c.sendListenAck(channelID, false, 0)
	if ch := c.channel(channelID); ch != nil {
		ch.Listening = false
		ch.LocalPort = 0
		c.emit(EventChannel, channelID, "", 0)
	}
}

func (c *Client) connectTCPChannel(channelID string, ch *ChannelStatus) (int, error) {
	c.listenersMu.Lock()
	if old := c.listeners[channelID]; old != nil {
		port := old.port
		c.listenersMu.Unlock()
		return port, nil
	}
	ln, err := c.listenLocalTCP()
	if err != nil {
		c.listenersMu.Unlock()
		return 0, &proto.Error{Code: proto.E4001, Msg: err.Error()}
	}
	lt := &localTCP{
		channelID: channelID,
		ln:        ln.(*net.TCPListener),
		port:      ln.Addr().(*net.TCPAddr).Port,
		status:    ch,
		client:    c,
	}
	c.listeners[channelID] = lt
	c.listenersMu.Unlock()

	ch.LocalPort = lt.port
	ch.Listening = true
	ch.Error = ""
	c.sendListenAck(channelID, true, lt.port)
	c.emit(EventChannel, channelID, "", 0)
	go lt.acceptLoop()
	return lt.port, nil
}

func (lt *localTCP) acceptLoop() {
	for {
		conn, err := lt.ln.Accept()
		if err != nil {
			return
		}
		go lt.serve(conn)
	}
}

// serve:有隧道 → 开数据流双向搬运;无隧道 → 立即断开(SetLinger(0) 尽力 RST)。
func (lt *localTCP) serve(conn net.Conn) {
	lt.status.Sessions.Add(1)
	defer lt.status.Sessions.Add(-1)
	stream, err := lt.client.openDataStream(lt.channelID)
	if err != nil {
		forceClose(conn)
		if pe, ok := err.(*proto.Error); ok {
			lt.status.Error = pe.Msg
			lt.client.emit(EventToast, lt.channelID, pe.Error(), pe.Code)
		}
		return
	}
	defer stream.Close()
	defer forceClose(conn)
	lt.client.spliceCounted(stream, conn, lt.status)
}

// spliceCounted 双向搬运 + 计数 + 完成事件。
func (c *Client) spliceCounted(stream transport.Stream, conn net.Conn, st *ChannelStatus) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		n := copyLoop(conn, stream)
		st.BytesOut.Add(n)
		forceClose(conn)
		stream.Close()
	}()
	go func() {
		defer wg.Done()
		n := copyLoop(stream, conn)
		st.BytesIn.Add(n)
		forceClose(conn)
		stream.Close()
	}()
	wg.Wait()
	c.emit(EventChannel, st.View.ChannelID, "", 0)
}

func copyLoop(r io.Reader, w io.Writer) int64 {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		_ = setReadDeadline(r, time.Now().Add(10*time.Minute))
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total + int64(n)
			}
			total += int64(n)
		}
		if err != nil {
			return total
		}
	}
}

func setReadDeadline(r io.Reader, t time.Time) error {
	if d, ok := r.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

// forceClose 立即断开本地连接(TCP 用 SetLinger(0) 触发 RST)。
func forceClose(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	conn.Close()
}

// sendListenAck 向服务端确认本地端口监听结果(尽力而为)。
func (c *Client) sendListenAck(channelID string, ok bool, port int) {
	ack := proto.ListenAck{ChannelID: channelID, OK: ok, Port: port}
	_ = c.ctrlWrite(proto.NewEnvelope(proto.TypeListenAck, ack))
}

// ---- UDP 本地监听 ----

// localUDP 是 udp 通道的本地回环端口;不同远端地址各自对应一条
// agent 会话(DNS 场景:多个客户端 socket 复用一个本地端口)。
type localUDP struct {
	channelID string
	pc        *net.UDPConn
	port      int
	status    *ChannelStatus
	client    *Client

	mu     sync.Mutex
	flows  map[string]*udpFlow // 远端地址 → 会话
	closed bool
}

type udpFlow struct {
	sid        uint32
	lastActive time.Time
}

func (c *Client) connectUDPChannel(channelID string, ch *ChannelStatus) (int, error) {
	c.listenersMu.Lock()
	if old := c.udps[channelID]; old != nil {
		port := old.port
		c.listenersMu.Unlock()
		return port, nil
	}
	pc, err := c.listenLocalUDP()
	if err != nil {
		c.listenersMu.Unlock()
		return 0, &proto.Error{Code: proto.E4001, Msg: err.Error()}
	}
	lu := &localUDP{
		channelID: channelID,
		pc:        pc.(*net.UDPConn),
		port:      pc.LocalAddr().(*net.UDPAddr).Port,
		status:    ch,
		client:    c,
		flows:     make(map[string]*udpFlow),
	}
	c.udps[channelID] = lu
	c.listenersMu.Unlock()

	ch.LocalPort = lu.port
	ch.Listening = true
	ch.Error = ""
	c.sendListenAck(channelID, true, lu.port)
	c.emit(EventChannel, channelID, "", 0)
	go lu.readLoop()
	return lu.port, nil
}

func (lu *localUDP) close() {
	lu.mu.Lock()
	lu.closed = true
	flows := make([]*udpFlow, 0, len(lu.flows))
	for _, f := range lu.flows {
		flows = append(flows, f)
	}
	lu.flows = map[string]*udpFlow{}
	lu.mu.Unlock()
	for _, f := range flows {
		lu.client.sendUDPClose(f.sid)
	}
	lu.pc.Close()
}

// deliver 回程数据报:agent → 本地客户端地址。
func (lu *localUDP) deliver(payload []byte, addr string) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return
	}
	_, _ = lu.pc.WriteTo(payload, udpAddr)
}

// readLoop 本地→agent:新远端地址按需 udp_open。
func (lu *localUDP) readLoop() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := lu.pc.ReadFrom(buf)
		if err != nil {
			return
		}
		key := addr.String()
		lu.mu.Lock()
		if lu.closed {
			lu.mu.Unlock()
			return
		}
		flow := lu.flows[key]
		if flow == nil {
			flow = &udpFlow{}
			lu.flows[key] = flow
		}
		flow.lastActive = time.Now()
		lu.mu.Unlock()

		if err := lu.client.udpEnsure(flow, lu, key, lu.channelID); err != nil {
			if pe, ok := err.(*proto.Error); ok {
				lu.status.Error = pe.Msg
				lu.client.emit(EventToast, lu.channelID, pe.Error(), pe.Code)
			}
			continue
		}
		frame := proto.EncodeDatagram(nil, flow.sid, buf[:n])
		if frame == nil {
			continue // 超 1300 字节丢弃(UDP 语义)
		}
		lu.client.sendDatagram(frame)
	}
}

// udpEnsure 确保该 flow 有 agent 会话;应答由 readLoop 分发。
func (c *Client) udpEnsure(flow *udpFlow, lu *localUDP, key, channelID string) error {
	if flow.sid != 0 {
		return nil
	}
	c.listenersMu.Lock()
	c.nextSid++
	sid := c.nextSid
	c.listenersMu.Unlock()

	ch := make(chan *proto.UDPOpenResp, 1)
	c.pendMu.Lock()
	c.pendingUDP[sid] = ch
	c.pendMu.Unlock()

	if err := c.ctrlWrite(proto.NewEnvelope(proto.TypeUDPOpen, proto.UDPOpen{
		SID: sid, ChannelID: channelID,
	})); err != nil {
		c.pendMu.Lock()
		delete(c.pendingUDP, sid)
		c.pendMu.Unlock()
		return &proto.Error{Code: proto.E3001, Msg: err.Error()}
	}
	select {
	case resp := <-ch:
		if !resp.OK {
			return &proto.Error{Code: resp.Code, Msg: resp.Msg}
		}
		flow.sid = sid
		c.listenersMu.Lock()
		c.udpRefs[sid] = &udpRef{flow: flow, lu: lu, addr: key}
		c.listenersMu.Unlock()
		return nil
	case <-time.After(5 * time.Second):
		c.pendMu.Lock()
		delete(c.pendingUDP, sid)
		c.pendMu.Unlock()
		return &proto.Error{Code: proto.E3001, Msg: "udp_open 超时"}
	case <-c.stopCh:
		return &proto.Error{Code: proto.E3001, Msg: "已退出"}
	}
}

// sendDatagram 本地→agent 数据报。
func (c *Client) sendDatagram(frame []byte) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return
	}
	_ = conn.SendDatagram(frame)
}

// sendUDPClose 尽力关闭 agent 侧 UDP 会话。
func (c *Client) sendUDPClose(sid uint32) {
	if sid == 0 {
		return
	}
	_ = c.ctrlWrite(proto.NewEnvelope(proto.TypeUDPClose, proto.UDPClose{SID: sid}))
	c.listenersMu.Lock()
	delete(c.udpRefs, sid)
	c.listenersMu.Unlock()
}
