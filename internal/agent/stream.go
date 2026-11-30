package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"zz/internal/config"
	"zz/internal/policy"
	"zz/internal/proto"
	"zz/internal/transport"
)

// defaultIdleS / defaultMaxSessions 是通道级参数缺省值。
const (
	defaultIdleS    = 1800
	defaultMaxSess  = 8
	dialBackendWait = 5 * time.Second
)

// streamSess 是一条 TCP 通道会话(数据流 ↔ 后端连接)。
type streamSess struct {
	channelID string
	stream    transport.Stream
	backend   net.Conn
	idle      time.Duration
	bwKBps    int
	closed    chan struct{}
	closeOnce sync.Once
	rx, tx    atomic.Int64
}

func (ss *streamSess) close(reason string) {
	ss.closeOnce.Do(func() {
		close(ss.closed)
		// QUIC Close 仅结束写方向,同时唤醒阻塞的读写。
		now := time.Now()
		_ = ss.stream.SetReadDeadline(now)
		_ = ss.stream.SetWriteDeadline(now)
		ss.backend.Close()
		ss.stream.Close()
	})
}

// channelView 是从配置包取出的通道快照。
type channelView struct {
	id               string
	proto            string
	target           string
	maxSess          int
	idleS            int
	timeFrom, timeTo string
	bwKBps           int
}

// serveData 处理一条数据流:OPEN → 校验 → 拨后端 → OK → 双向转发。
// 校验顺序即错误码顺序:无配置 E2010 → 通道不存在/停用 E2002 →
// 并发超限 E2003 →(拨号前)target 越界 E3002 + 告警 → 后端失败 E3003。
func (a *Agent) serveData(ctx context.Context, tun *tunnel, s transport.Stream) {
	defer s.Close()
	id, err := proto.ReadDataOpen(s)
	if err != nil {
		return
	}
	pkg, allowed, _ := a.snapshot()
	if pkg == nil {
		proto.WriteDataErr(s, proto.E2010, "")
		return
	}
	var ch *channelView
	for i := range pkg.Channels {
		c := &pkg.Channels[i]
		if c.ChannelID == id {
			ch = &channelView{id: c.ChannelID, proto: c.Proto, target: c.Target,
				maxSess: c.MaxSessions, idleS: c.IdleTimeoutS,
				timeFrom: c.TimeFrom, timeTo: c.TimeTo, bwKBps: c.BandwidthKBps}
			break
		}
	}
	if ch == nil || ch.proto != "tcp" {
		proto.WriteDataErr(s, proto.E2002, "")
		return
	}
	if ch.maxSess <= 0 {
		ch.maxSess = defaultMaxSess
	}
	if ch.idleS <= 0 {
		ch.idleS = defaultIdleS
	}
	if !config.WithinWindow(ch.timeFrom, ch.timeTo, time.Now()) {
		proto.WriteDataErr(s, proto.E2004, "")
		return
	}
	// 并发上限(该通道的 TCP 流 + UDP 会话)
	if !a.reserveSlot(ch.id, ch.maxSess) {
		proto.WriteDataErr(s, proto.E2003, "")
		return
	}
	defer a.releaseSlot(ch.id)
	// 拨号前用当前 allowed 再校验(配置可能已轮转)
	host, port, err := policy.ParseTarget(ch.target)
	if err != nil || allowed == nil || allowed.CheckTarget(host, port) != nil {
		proto.WriteDataErr(s, proto.E3002, "")
		go tun.sendAlarm(a.logger, proto.E3002, "channel "+ch.id+" target out of allowed set: "+ch.target)
		return
	}
	if !isIPLiteral(host) {
		if err := resolveAndCheck(host, allowed); err != nil {
			if errors.Is(err, errTargetOutsideAllowed) {
				proto.WriteDataErr(s, proto.E3002, "")
				go tun.sendAlarm(a.logger, proto.E3002, "channel "+ch.id+" resolved target rejected: "+err.Error())
			} else {
				// 解析失败属于后端不可达,不是白名单越界。
				proto.WriteDataErr(s, proto.E3003, "")
			}
			return
		}
	}
	a.backendAttempts.Add(1)
	backend, err := net.DialTimeout("tcp", ch.target, dialBackendWait)
	if err != nil {
		a.backendFailures.Add(1)
		proto.WriteDataErr(s, proto.E3003, "")
		return
	}
	if err := proto.WriteDataOK(s); err != nil {
		backend.Close()
		return
	}

	ss := &streamSess{channelID: ch.id, stream: s, backend: backend,
		idle: time.Duration(ch.idleS) * time.Second, bwKBps: ch.bwKBps, closed: make(chan struct{})}
	a.sessMu.Lock()
	a.streams[ss] = struct{}{}
	a.sessMu.Unlock()
	defer func() {
		a.sessMu.Lock()
		delete(a.streams, ss)
		a.sessMu.Unlock()
		ss.close("stream end")
	}()
	a.logger.Info("channel open", "channel", ch.id, "backend", ch.target, "tunnel", tun.key)

	splice(ss)
	a.logger.Info("channel close", "channel", ch.id, "rx", ss.rx.Load(), "tx", ss.tx.Load())
}

// handleTestTarget 控制台「连接测试」:按与业务链路相同的校验顺序对
// 通道目标做一次真实校验/拨号(TCP 拨通即关并测 RTT;UDP 只校验白名单,
// 拨不出「监听不存在」),结果按 TestTargetResp.ID 原路带回。
// 不占会话名额、不计入业务指标。
func (a *Agent) handleTestTarget(tun *tunnel, s transport.Stream, env *proto.Envelope, req *proto.TestTargetReq) {
	resp := proto.TestTargetResp{ID: req.ID, ChannelID: req.ChannelID}
	fail := func(code uint16, msg string) {
		resp.OK, resp.Code, resp.Msg = false, code, msg
		a.reply(s, env, proto.TypeTestTargetResp, resp)
	}
	pkg, allowed, _ := a.snapshot()
	if pkg == nil {
		fail(proto.E2010, "agent 无生效配置")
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
	if ch == nil {
		fail(proto.E2002, "通道未下发(不存在或已停用)")
		return
	}
	// 拨号前用当前 allowed 再校验(配置可能已轮转)
	host, port, err := policy.ParseTarget(ch.target)
	if err != nil || allowed == nil || allowed.CheckTarget(host, port) != nil {
		fail(proto.E3002, "目标不在白名单内: "+ch.target)
		go tun.sendAlarm(a.logger, proto.E3002, "test channel "+ch.id+" target out of allowed set: "+ch.target)
		return
	}
	if !isIPLiteral(host) {
		if err := resolveAndCheck(host, allowed); err != nil {
			if errors.Is(err, errTargetOutsideAllowed) {
				fail(proto.E3002, "解析结果不在白名单内: "+err.Error())
				go tun.sendAlarm(a.logger, proto.E3002, "test channel "+ch.id+" resolved target rejected: "+err.Error())
			} else {
				// 解析失败属于后端不可达,不是白名单越界。
				fail(proto.E3003, "域名解析失败: "+err.Error())
			}
			return
		}
	}
	if ch.proto != "tcp" {
		resp.OK = true
		resp.Msg = "UDP 通道仅校验白名单,不验证后端监听"
		a.reply(s, env, proto.TypeTestTargetResp, resp)
		return
	}
	start := time.Now()
	conn, err := net.DialTimeout("tcp", ch.target, dialBackendWait)
	if err != nil {
		fail(proto.E3003, "后端拨号失败: "+err.Error())
		return
	}
	_ = conn.Close()
	resp.OK = true
	resp.RTTms = time.Since(start).Milliseconds()
	a.reply(s, env, proto.TypeTestTargetResp, resp)
}

// splice 双向搬运,任一方向出错/空闲超时即结束。
func splice(ss *streamSess) {
	start := time.Now()
	var last atomic.Int64
	touch := func() { last.Store(int64(time.Since(start))) }
	go func() {
		timer := time.NewTimer(ss.idle)
		defer timer.Stop()
		for {
			select {
			case <-ss.closed:
				return
			case <-timer.C:
				remaining := ss.idle - (time.Since(start) - time.Duration(last.Load()))
				if remaining <= 0 {
					ss.close("idle")
					return
				}
				timer.Reset(remaining)
			}
		}
	}()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyLoop(ss.backend, ss.stream, touch, ss.bwKBps, &ss.rx)
		ss.close("upstream done")
	}()
	go func() {
		defer wg.Done()
		copyLoop(ss.stream, ss.backend, touch, ss.bwKBps, &ss.tx)
		ss.close("downstream done")
	}()
	wg.Wait()
}

// copyLoop 双向搬运并可选限速:bwKBps>0 时按每会话 KB/s 节流。
func copyLoop(r io.Reader, w io.Writer, touch func(), bwKBps int, counter *atomic.Int64) {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			start := time.Now()
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			counter.Add(int64(n))
			touch()
			if bwKBps > 0 {
				// 本块允许耗时 = n / (KB/s * 1024);写入过快则补睡差额。
				want := time.Duration(float64(n) / float64(bwKBps*1024) * float64(time.Second))
				if d := want - time.Since(start); d > 0 {
					time.Sleep(d)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// 拨号前预占名额,使建连中的 TCP/UDP 会话也计入通道上限。
func (a *Agent) reserveSlot(id string, limit int) bool {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	if a.slots[id] >= limit {
		return false
	}
	a.slots[id]++
	return true
}

func (a *Agent) releaseSlot(id string) {
	a.sessMu.Lock()
	defer a.sessMu.Unlock()
	a.slots[id]--
	if a.slots[id] == 0 {
		delete(a.slots, id)
	}
}

func isIPLiteral(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil
}

// errTargetOutsideAllowed 区分“解析成功但 IP 不在白名单”与“根本解析不到”。
var errTargetOutsideAllowed = errors.New("target outside allowed cidrs")

func resolveAndCheck(host string, allowed *policy.Set) error {
	ips, err := net.LookupIP(host)
	if err != nil {
		return err
	}
	for _, ip := range ips {
		if !allowed.ContainsIP(ip) {
			return fmt.Errorf("%s not in allowed cidrs: %w", ip, errTargetOutsideAllowed)
		}
	}
	return nil
}
