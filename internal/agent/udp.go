package agent

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"zz/internal/config"
	"zz/internal/policy"
	"zz/internal/proto"
	"zz/internal/transport"
)

// udpIdleS 是 UDP 会话空闲回收时限(PROJECT.md:60s)。
const udpIdleS = 60

// udpSess 是一条 UDP 会话:sid 由 ZZ 分配,agent 侧按 (隧道, sid)
// 唯一;业务报文经数据报帧收发。
type udpSess struct {
	sid         uint32
	channel     string
	target      string
	backend     *net.UDPConn
	lastActive  atomic.Int64 // unix nano
	closed      chan struct{}
	closeOnce   sync.Once
	releaseSlot func(string)
}

func (u *udpSess) close() {
	u.closeOnce.Do(func() { close(u.closed); u.backend.Close(); u.releaseSlot(u.channel) })
}

func (u *udpSess) touch() { u.lastActive.Store(time.Now().UnixNano()) }

func (u *udpSess) idleTooLong(now time.Time) bool {
	last := u.lastActive.Load()
	return now.Sub(time.Unix(0, last)) > udpIdleS*time.Second
}

// handleUDPOpen 在控制流上建立 UDP 会话(鉴权在这一步完成)。
// 错误码口径与 TCP 数据流一致:E2010/E2002/E2003/E3002/E3003。
func (a *Agent) handleUDPOpen(tun *tunnel, s transport.Stream, env *proto.Envelope, req *proto.UDPOpen) {
	fail := func(code uint16, msg string) {
		a.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Code: code, Msg: msg})
	}
	pkg, allowed, _ := a.snapshot()
	if pkg == nil {
		fail(proto.E2010, "")
		return
	}
	var ch *channelView
	for i := range pkg.Channels {
		c := &pkg.Channels[i]
		if c.ChannelID == req.ChannelID {
			ch = &channelView{id: c.ChannelID, proto: c.Proto, target: c.Target,
				maxSess: c.MaxSessions, idleS: c.IdleTimeoutS,
				timeFrom: c.TimeFrom, timeTo: c.TimeTo, bwKBps: c.BandwidthKBps}
			break
		}
	}
	if ch == nil || ch.proto != "udp" {
		fail(proto.E2002, "")
		return
	}
	if ch.maxSess <= 0 {
		ch.maxSess = defaultMaxSess
	}
	if !config.WithinWindow(ch.timeFrom, ch.timeTo, time.Now()) {
		fail(proto.E2004, "")
		return
	}
	if !a.reserveSlot(ch.id, ch.maxSess) {
		fail(proto.E2003, "")
		return
	}
	// 成功登记后由会话 close 释放,此前的失败路径在返回时释放。
	registered := false
	defer func() {
		if !registered {
			a.releaseSlot(ch.id)
		}
	}()
	host, port, err := policy.ParseTarget(ch.target)
	if err != nil || allowed == nil || allowed.CheckTarget(host, port) != nil {
		fail(proto.E3002, "")
		go tun.sendAlarm(a.logger, proto.E3002, "channel "+ch.id+" target out of allowed set: "+ch.target)
		return
	}
	if !isIPLiteral(host) {
		if err := resolveAndCheck(host, allowed); err != nil {
			if errors.Is(err, errTargetOutsideAllowed) {
				fail(proto.E3002, "")
				go tun.sendAlarm(a.logger, proto.E3002, "channel "+ch.id+" resolved target rejected: "+err.Error())
			} else {
				// 解析失败属于后端不可达,不是白名单越界。
				fail(proto.E3003, "")
			}
			return
		}
	}
	backend, err := net.DialTimeout("udp", ch.target, dialBackendWait)
	if err != nil {
		fail(proto.E3003, "")
		return
	}
	sess := &udpSess{sid: req.SID, channel: ch.id, target: ch.target,
		backend: backend.(*net.UDPConn), closed: make(chan struct{}), releaseSlot: a.releaseSlot}
	sess.touch()

	// 同 sid 重复 open:先关旧会话再覆盖
	tun.udpMu.Lock()
	if tun.udp == nil {
		tun.udpMu.Unlock()
		backend.Close()
		fail(proto.E3001, "")
		return
	}
	if old, ok := tun.udp[req.SID]; ok {
		old.close()
	}
	tun.udp[req.SID] = sess
	registered = true
	tun.udpMu.Unlock()

	go a.udpReturnPump(tun, sess)
	a.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: true})
}

// closeUDPSession 显式关闭(ZZ 侧 udp_close 或会话回收)。
func (a *Agent) closeUDPSession(tun *tunnel, sid uint32, expected *udpSess) {
	tun.udpMu.Lock()
	if u := tun.udp[sid]; u != nil && (expected == nil || expected == u) {
		delete(tun.udp, sid)
		u.close()
	}
	tun.udpMu.Unlock()
}

func (t *tunnel) closeAllUDP() {
	t.udpMu.Lock()
	for _, u := range t.udp {
		u.close()
	}
	t.udp = nil
	t.udpMu.Unlock()
}

// pumpDatagrams 是入向数据报泵:ZZ → 后端。按 (隧道, sid) 找会话,
// 找不到(刚关闭/过期)静默丢弃——UDP 语义允许丢。
func (a *Agent) pumpDatagrams(ctx context.Context, tun *tunnel) {
	for {
		b, err := tun.conn.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		sid, payload, err := proto.DecodeDatagram(b)
		if err != nil {
			continue
		}
		tun.udpMu.Lock()
		u := tun.udp[sid]
		tun.udpMu.Unlock()
		if u == nil {
			continue
		}
		u.touch()
		if _, err := u.backend.Write(payload); err != nil {
			a.closeUDPSession(tun, sid, u)
		}
	}
}

// udpReturnPump 是回向数据报泵:后端 → ZZ。超大报文(>1300 字节)
// 丢弃并计数——QUIC DATAGRAM 有 ~1350 字节预算,超限报文必须走 TCP
// 通道,这是协议文档写明的物理限制。
func (a *Agent) udpReturnPump(tun *tunnel, u *udpSess) {
	defer a.closeUDPSession(tun, u.sid, u)
	buf := make([]byte, 65535)
	for {
		n, err := u.backend.Read(buf)
		if n > 0 {
			u.touch()
			if frame := proto.EncodeDatagram(nil, u.sid, buf[:n]); frame != nil {
				if err := tun.conn.SendDatagram(frame); err != nil {
					return
				}
			} else {
				a.logger.Warn("udp payload too large, dropped", "channel", u.channel, "sid", u.sid, "size", n)
			}
		}
		if err != nil {
			return
		}
	}
}

// udpReaper 周期回收空闲 UDP 会话(60s 无流量即回收)。
func (a *Agent) udpReaper(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			a.tunMu.Lock()
			for _, tun := range a.tunnels {
				tun.udpMu.Lock()
				for sid, u := range tun.udp {
					if u.idleTooLong(now) {
						delete(tun.udp, sid)
						go u.close()
					}
				}
				tun.udpMu.Unlock()
			}
			a.tunMu.Unlock()
		}
	}
}
