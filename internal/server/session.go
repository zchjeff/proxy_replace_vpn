//go:build !agent && !client

package server

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"zz/internal/authn"
	"zz/internal/passpolicy"
	"zz/internal/proto"
	"zz/internal/store"
	"zz/internal/transport"
)

func timeNow() time.Time { return time.Now() }

// remoteIP 取连接对端 IP(去掉端口);用于 S8 连接日志的“来源内网 IP”。
func remoteIP(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

const (
	tokenAccessTTL  = 12 * time.Hour
	tokenRefreshTTL = 7 * 24 * time.Hour
)

// udpRoute 是客户端会话里的一条 UDP 会话映射(clientSid → agent 侧)。
type udpRoute struct {
	tunnel   *agentTunnel
	agentSid uint32
}

// clientSession 是一条客户端连接的会话状态。
type clientSession struct {
	srv  *Server
	id   uint64
	conn transport.Conn

	mu   sync.Mutex
	user *store.User
	udp  map[uint32]*udpRoute

	ctrlMu    sync.Mutex
	ctrl      transport.Stream
	listenMu  sync.Mutex
	listening map[string]bool
}

// liveSession 是一条正在中继的数据流(控制台“实时会话”用)。
type liveSession struct {
	id        uint64
	sess      *clientSession
	userID    int64
	userName  string
	channelID string
	cloudID   string
	source    string
	startedAt time.Time

	mu     sync.Mutex
	rx, tx int64
	client transport.Stream
	agent  transport.Stream
	reason string
}

func (ls *liveSession) setStreams(c, a transport.Stream) {
	ls.mu.Lock()
	ls.client, ls.agent = c, a
	ls.mu.Unlock()
}

func (ls *liveSession) kick(reason string) {
	ls.mu.Lock()
	if ls.reason == "" {
		ls.reason = reason
	}
	c, a := ls.client, ls.agent
	ls.mu.Unlock()
	if c != nil {
		c.Close()
	}
	if a != nil {
		a.Close()
	}
}

func (ls *liveSession) kickReason() string {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.reason
}

func (ls *liveSession) addRx(n int64) {
	ls.mu.Lock()
	ls.rx += n
	ls.mu.Unlock()
}

func (ls *liveSession) addTx(n int64) {
	ls.mu.Lock()
	ls.tx += n
	ls.mu.Unlock()
}

func (ls *liveSession) snapshot() (rx, tx int64) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.rx, ls.tx
}

func (srv *Server) registerLive(sess *clientSession, u *store.User, ch *store.Channel) *liveSession {
	srv.liveMu.Lock()
	srv.nextLive++
	ls := &liveSession{
		id: srv.nextLive, sess: sess, userID: u.ID, userName: u.Name,
		channelID: ch.ChannelID, cloudID: ch.CloudID,
		source: remoteIP(sess.conn.RemoteAddr()), startedAt: time.Now(),
	}
	srv.live[ls.id] = ls
	srv.liveMu.Unlock()
	return ls
}

func (srv *Server) unregisterLive(id uint64) {
	srv.liveMu.Lock()
	delete(srv.live, id)
	srv.liveMu.Unlock()
}

func (srv *Server) liveCount(channelID string) int {
	srv.liveMu.Lock()
	defer srv.liveMu.Unlock()
	n := 0
	for _, ls := range srv.live {
		if ls.channelID == channelID {
			n++
		}
	}
	return n
}

func (sess *clientSession) dropUDP() {
	sess.mu.Lock()
	routes := make([]*udpRoute, 0, len(sess.udp))
	for _, r := range sess.udp {
		routes = append(routes, r)
	}
	sess.udp = make(map[uint32]*udpRoute)
	sess.mu.Unlock()
	for _, r := range routes {
		r.tunnel.sendUDPClose(r.agentSid)
		r.tunnel.unregisterRoute(r.agentSid)
	}
}

func (sess *clientSession) currentUser() *store.User {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.user
}

// reply 写控制帧(带超时保护)。
func (sess *clientSession) reply(s transport.Stream, env *proto.Envelope, typ string, payload any) {
	sess.ctrlMu.Lock()
	defer sess.ctrlMu.Unlock()
	_ = s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := proto.WriteControlFrame(s, env.Reply(typ, payload)); err != nil {
		sess.srv.log.Warn("gateway reply", "type", typ, "err", err)
	}
	_ = s.SetWriteDeadline(time.Time{})
}

func (sess *clientSession) setCtrl(s transport.Stream) {
	sess.ctrlMu.Lock()
	sess.ctrl = s
	sess.ctrlMu.Unlock()
}

// pushControl 从服务端主动推一条控制帧(与 reply 共用写锁,避免帧交错)。
func (sess *clientSession) pushControl(typ string, payload any) {
	sess.ctrlMu.Lock()
	defer sess.ctrlMu.Unlock()
	s := sess.ctrl
	if s == nil {
		return
	}
	_ = s.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := proto.WriteControlFrame(s, proto.NewEnvelope(typ, payload)); err != nil {
		sess.srv.log.Warn("client push", "type", typ, "session", sess.id, "err", err)
	}
	_ = s.SetWriteDeadline(time.Time{})
}

func (sess *clientSession) setListening(channelID string, ok bool) {
	sess.listenMu.Lock()
	if sess.listening == nil {
		sess.listening = make(map[string]bool)
	}
	sess.listening[channelID] = ok
	sess.listenMu.Unlock()
}

func (sess *clientSession) isListening(channelID string) (known, listening bool) {
	sess.listenMu.Lock()
	defer sess.listenMu.Unlock()
	v, ok := sess.listening[channelID]
	return ok, v
}

// channelViews 组装该用户的通道卡视图(只暴露本地端口语义需要的信息)。
func (sess *clientSession) channelViews(ctx context.Context) []proto.ChannelView {
	chs, err := sess.srv.st.ListChannelsForUser(ctx, sess.currentUser().ID)
	if err != nil {
		return nil
	}
	clouds, _ := sess.srv.st.ListClouds(ctx)
	disp := map[string]string{}
	for _, c := range clouds {
		disp[c.ID] = c.Display
	}
	var out []proto.ChannelView
	for _, ch := range chs {
		out = append(out, proto.ChannelView{
			Name:         ch.Name,
			ChannelID:    ch.ChannelID,
			Cloud:        ch.CloudID,
			CloudDisplay: disp[ch.CloudID],
			Proto:        ch.Proto,
			MaxSessions:  ch.MaxSessions,
		})
	}
	return out
}

// serveControl 处理控制流。
func (sess *clientSession) serveControl(ctx context.Context, s transport.Stream) {
	defer s.Close()
	sess.setCtrl(s)
	defer sess.setCtrl(nil)
	for {
		env, err := proto.ReadControlFrame(s)
		if err != nil {
			if ctx.Err() == nil {
				sess.srv.log.Info("client control closed", "session", sess.id, "err", err)
			}
			return
		}
		sess.handleControl(ctx, s, env)
	}
}

func (sess *clientSession) handleControl(ctx context.Context, s transport.Stream, env *proto.Envelope) {
	switch env.Type {
	case proto.TypeAuthPassword:
		sess.handleAuthPassword(ctx, s, env)
	case proto.TypeAuthToken:
		sess.handleAuthToken(ctx, s, env)
	case proto.TypeCertEnroll:
		sess.handleCertEnroll(ctx, s, env)
	case proto.TypeChangePassword:
		sess.handleChangePassword(ctx, s, env)
	case proto.TypePing:
		var ping proto.Ping
		_ = env.Decode(&ping)
		sess.reply(s, env, proto.TypePong, proto.Pong{SentAt: ping.SentAt})
	case proto.TypeListChannels:
		if u := sess.currentUser(); u == nil {
			sess.reply(s, env, proto.TypeChannelsResp, proto.Error{Code: proto.E1003})
			return
		}
		sess.reply(s, env, proto.TypeChannelsResp, sess.channelViews(ctx))
	case proto.TypeUDPOpen:
		sess.handleUDPOpen(ctx, s, env)
	case proto.TypeUDPClose:
		var req proto.UDPClose
		_ = env.Decode(&req)
		sess.mu.Lock()
		r := sess.udp[req.SID]
		if r != nil {
			delete(sess.udp, req.SID)
		}
		sess.mu.Unlock()
		if r != nil {
			r.tunnel.sendUDPClose(r.agentSid)
			r.tunnel.unregisterRoute(r.agentSid)
		}
	case proto.TypeListenAck:
		var ack proto.ListenAck
		_ = env.Decode(&ack)
		sess.setListening(ack.ChannelID, ack.OK)
		if !ack.OK {
			sess.srv.log.Warn("client listen failed", "session", sess.id,
				"channel", ack.ChannelID, "code", ack.Code, "msg", ack.Msg)
		}
	default:
		sess.srv.log.Warn("unknown client control", "type", env.Type, "session", sess.id)
	}
}

func (sess *clientSession) handleAuthPassword(ctx context.Context, s transport.Stream, env *proto.Envelope) {
	var req proto.AuthPasswordReq
	if err := env.Decode(&req); err != nil {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Msg: err.Error()})
		return
	}
	u, err := authn.PasswordLogin(ctx, sess.srv.st, sess.srv.lim, req.User, req.Password)
	if errors.Is(err, authn.ErrLocked) {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Code: proto.E1002})
		return
	}
	if err != nil || u == nil {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Code: proto.E1001})
		return
	}
	access, accessHash, err := authn.NewToken()
	if err != nil {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Msg: err.Error()})
		return
	}
	refresh, refreshHash, err := authn.NewToken()
	if err != nil {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Msg: err.Error()})
		return
	}
	now := timeNow()
	_ = sess.srv.st.SaveToken(ctx, u.ID, "access", accessHash, now.Add(tokenAccessTTL).Unix())
	_ = sess.srv.st.SaveToken(ctx, u.ID, "refresh", refreshHash, now.Add(tokenRefreshTTL).Unix())
	_ = sess.srv.st.Log(ctx, u.Name, "login", "password", sess.conn.RemoteAddr().String())

	sess.mu.Lock()
	sess.user = u
	sess.mu.Unlock()
	_ = sess.srv.st.SetUserLastLogin(ctx, u.ID) // 客户端登录也刷新 S7「最近登录」列
	certCount, _ := sess.srv.st.CountClientCerts(ctx, u.ID)

	sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{
		OK:           true,
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresInS:   int(tokenAccessTTL.Seconds()),
		Channels:     sess.channelViews(ctx),
		CertCount:    certCount,
		CertQuota:    sess.srv.cfg.ClientCertQuota,
	})
}

func (sess *clientSession) handleAuthToken(ctx context.Context, s transport.Stream, env *proto.Envelope) {
	var req struct {
		Token string `json:"token"`
	}
	if err := env.Decode(&req); err != nil {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Msg: err.Error()})
		return
	}
	userID, _, err := sess.srv.st.TokenByHash(ctx, authn.HashToken(req.Token))
	if err != nil || userID == 0 {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Code: proto.E1003})
		return
	}
	u, err := sess.srv.st.UserByID(ctx, userID)
	if err != nil || u == nil || u.Status != "active" {
		sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{OK: false, Code: proto.E1003})
		return
	}
	sess.mu.Lock()
	sess.user = u
	sess.mu.Unlock()
	_ = sess.srv.st.SetUserLastLogin(ctx, u.ID) // 客户端登录也刷新 S7「最近登录」列
	certCount, _ := sess.srv.st.CountClientCerts(ctx, u.ID)
	sess.reply(s, env, proto.TypeAuthResp, proto.AuthResp{
		OK:         true,
		ExpiresInS: int(tokenAccessTTL.Seconds()),
		Channels:   sess.channelViews(ctx),
		CertCount:  certCount,
		CertQuota:  sess.srv.cfg.ClientCertQuota,
	})
}

// handleChangePassword 处理客户端自助改密:校验旧密码 → 校验强度 → 存新哈希 →
// 吊销该账号全部登录 token → 留痕。当前在线会话不受影响,断线/重连需重登。
func (sess *clientSession) handleChangePassword(ctx context.Context, s transport.Stream, env *proto.Envelope) {
	u := sess.currentUser()
	if u == nil {
		sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: false, Code: proto.E1003})
		return
	}
	var req proto.ChangePasswordReq
	if err := env.Decode(&req); err != nil {
		sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: false, Msg: err.Error()})
		return
	}
	if !authn.VerifyPassword(u.PasswordHash, req.OldPassword) {
		sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: false, Code: proto.E1001, Msg: "当前密码不正确"})
		return
	}
	if err := passpolicy.Validate(req.NewPassword); err != nil {
		sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: false, Msg: err.Error()})
		return
	}
	hash, err := authn.HashPassword(req.NewPassword)
	if err != nil {
		sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: false, Msg: err.Error()})
		return
	}
	if err := sess.srv.st.SetUserPassword(ctx, u.ID, hash); err != nil {
		sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: false, Msg: err.Error()})
		return
	}
	_ = sess.srv.st.RevokeUserTokens(ctx, u.ID)
	_ = sess.srv.st.Log(ctx, u.Name, "user.passwd", "self", "客户端自助改密")
	sess.mu.Lock()
	if sess.user != nil {
		sess.user.PasswordHash = hash
	}
	sess.mu.Unlock()
	sess.reply(s, env, proto.TypeChangePasswordResp, proto.ChangePasswordResp{OK: true})
}

func (sess *clientSession) handleCertEnroll(ctx context.Context, s transport.Stream, env *proto.Envelope) {
	u := sess.currentUser()
	if u == nil {
		sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Code: proto.E1003})
		return
	}
	var req proto.CertEnrollReq
	if err := env.Decode(&req); err != nil {
		sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Msg: err.Error()})
		return
	}
	reissue := req.Password != ""
	if reissue {
		// 重签:必须验密;通过后吊销该账号全部旧证书,再签发新证书。
		if !authn.VerifyPassword(u.PasswordHash, req.Password) {
			sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Code: proto.E1003, Msg: "密码错误"})
			return
		}
		certs, err := sess.srv.st.ListClientCerts(ctx, u.ID)
		if err != nil {
			sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Msg: err.Error()})
			return
		}
		for _, c := range certs {
			if !c.Revoked {
				_ = sess.srv.st.RevokeClientCert(ctx, c.Serial)
			}
		}
	} else {
		// 每账号设备证书上限可配(server.yaml client_cert_quota,默认 3)
		n, err := sess.srv.st.CountClientCerts(ctx, u.ID)
		if err != nil {
			sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Msg: err.Error()})
			return
		}
		if n >= sess.srv.cfg.ClientCertQuota {
			sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Code: proto.E1004,
				Msg: fmt.Sprintf("每账号最多 %d 张设备证书", sess.srv.cfg.ClientCertQuota)})
			return
		}
	}
	der, serial, err := authn.IssueDeviceCert(sess.srv.cfg.DeviceCA, sess.srv.cfg.Signer.CAPriv, u.ID, req.PublicKeyPEM)
	if err != nil {
		sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Msg: err.Error()})
		return
	}
	if err := sess.srv.st.SaveClientCert(ctx, u.ID, serial, req.PublicKeyPEM, timeNow().AddDate(10, 0, 0).Unix()); err != nil {
		sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: false, Msg: err.Error()})
		return
	}
	action := "cert.enroll"
	if reissue {
		action = "cert.reissue"
	}
	_ = sess.srv.st.Log(ctx, u.Name, action, serial, "")
	n, _ := sess.srv.st.CountClientCerts(ctx, u.ID)
	sess.reply(s, env, proto.TypeCertResp, proto.CertResp{OK: true, Count: n, Quota: sess.srv.cfg.ClientCertQuota,
		CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))})
}

func (sess *clientSession) handleUDPOpen(ctx context.Context, s transport.Stream, env *proto.Envelope) {
	u := sess.currentUser()
	if u == nil {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{OK: false, Code: proto.E1003})
		return
	}
	var req proto.UDPOpen
	if err := env.Decode(&req); err != nil {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{OK: false, Msg: err.Error()})
		return
	}
	// 通道校验:先存在性/停用(E2002),再授权(E2001)
	ch, err := sess.srv.st.GetChannel(ctx, req.ChannelID)
	if err != nil {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Msg: err.Error()})
		return
	}
	if ch == nil || !ch.Enabled || ch.Proto != "udp" {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Code: proto.E2002})
		return
	}
	granted, err := sess.srv.st.UserHasGrant(ctx, u.ID, req.ChannelID)
	if err != nil {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Msg: err.Error()})
		return
	}
	if !granted {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Code: proto.E2001})
		return
	}
	tun := sess.srv.tunnels.Get(ch.CloudID)
	if tun == nil {
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Code: proto.E3001})
		return
	}
	agentSid := sess.srv.tunnels.allocRoute(sess, req.SID, tun)
	if err := tun.sendUDPOpen(req.ChannelID, agentSid); err != nil {
		sess.srv.tunnels.unregisterRoute(agentSid)
		sess.mu.Lock()
		delete(sess.udp, req.SID)
		sess.mu.Unlock()
		code := uint16(proto.E3001)
		if pe, ok := err.(*proto.Error); ok {
			code = pe.Code
		}
		sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: false, Code: code, Msg: err.Error()})
		return
	}
	sess.reply(s, env, proto.TypeUDPOpenResp, proto.UDPOpenResp{SID: req.SID, OK: true})
}

// serveData 处理数据流:授权校验 → 中继到 agent 隧道 → 双向搬运。
func (sess *clientSession) serveData(ctx context.Context, s transport.Stream) {
	defer s.Close()
	u := sess.currentUser()
	if u == nil {
		proto.WriteDataErr(s, proto.E1003, "")
		return
	}
	cid, err := proto.ReadDataOpen(s)
	if err != nil {
		return
	}
	ch, err := sess.srv.st.GetChannel(ctx, cid)
	if err != nil {
		proto.WriteDataErr(s, proto.E3001, "内部错误")
		return
	}
	if ch == nil || !ch.Enabled {
		proto.WriteDataErr(s, proto.E2002, "")
		return
	}
	granted, err := sess.srv.st.UserHasGrant(ctx, u.ID, cid)
	if err != nil {
		proto.WriteDataErr(s, proto.E3001, "内部错误")
		return
	}
	if !granted {
		proto.WriteDataErr(s, proto.E2001, "")
		return
	}
	if ch.MaxSessions > 0 && sess.srv.liveCount(cid) >= ch.MaxSessions {
		proto.WriteDataErr(s, proto.E2003, "")
		return
	}
	tun := sess.srv.tunnels.Get(ch.CloudID)
	if tun == nil {
		proto.WriteDataErr(s, proto.E3001, "")
		return
	}
	agentStream, err := tun.conn.OpenStream(ctx, proto.RoleData)
	if err != nil {
		proto.WriteDataErr(s, proto.E3001, "")
		return
	}
	defer agentStream.Close()
	if err := proto.WriteDataOpen(agentStream, cid); err != nil {
		proto.WriteDataErr(s, proto.E3001, "")
		return
	}
	if res := proto.ReadDataResult(agentStream); res != nil {
		if pe, ok := res.(*proto.Error); ok {
			proto.WriteDataErr(s, pe.Code, pe.Msg)
		} else {
			proto.WriteDataErr(s, proto.E3001, res.Error())
		}
		return
	}
	if err := proto.WriteDataOK(s); err != nil {
		return
	}

	logID, _ := sess.srv.st.ConnStart(ctx, u.ID, cid, ch.CloudID, remoteIP(sess.conn.RemoteAddr()), ch.Target)
	ls := sess.srv.registerLive(sess, u, ch)
	defer sess.srv.unregisterLive(ls.id)
	ls.setStreams(s, agentStream)
	rx, tx := relaySplice(s, agentStream, ls)

	reason := "正常关闭"
	switch {
	case ls.kickReason() != "":
		reason = ls.kickReason()
	case tun.closed():
		reason = "隧道异常"
	default:
		// 会话存续期间被撤权/停用/删除:结束原因是权限吊销
		ch2, _ := sess.srv.st.GetChannel(ctx, cid)
		g2, _ := sess.srv.st.UserHasGrant(ctx, u.ID, cid)
		if ch2 == nil || !ch2.Enabled || !g2 {
			reason = "权限吊销"
		}
	}
	if logID != 0 {
		_ = sess.srv.st.ConnEnd(ctx, logID, rx, tx, reason)
	}
	sess.srv.log.Info("relay done", "user", u.Name, "channel", cid, "rx", rx, "tx", tx, "reason", reason)
}

// relaySplice 双向搬运,返回 (client→agent 字节, agent→client 字节)。
func relaySplice(client, agent transport.Stream, ls *liveSession) (int64, int64) {
	var rx, tx int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		rx = copyStream(client, agent, ls.addRx)
		client.Close()
		agent.Close()
	}()
	go func() {
		defer wg.Done()
		tx = copyStream(agent, client, ls.addTx)
		client.Close()
		agent.Close()
	}()
	wg.Wait()
	return rx, tx
}

func copyStream(r, w io.Writer, onWrite func(int64)) int64 {
	buf := make([]byte, 32*1024)
	rr := r.(io.Reader)
	var total int64
	for {
		n, err := rr.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				if onWrite != nil {
					onWrite(int64(n))
				}
				return total + int64(n)
			}
			total += int64(n)
			if onWrite != nil {
				onWrite(int64(n))
			}
		}
		if err != nil {
			return total
		}
	}
}

// pumpDatagrams 客户端入向数据报:clientSid → agentSid。
func (sess *clientSession) pumpDatagrams(ctx context.Context) {
	for {
		b, err := sess.conn.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		sid, payload, err := proto.DecodeDatagram(b)
		if err != nil {
			continue
		}
		sess.mu.Lock()
		r := sess.udp[sid]
		sess.mu.Unlock()
		if r == nil {
			continue
		}
		if frame := proto.EncodeDatagram(nil, r.agentSid, payload); frame != nil {
			if err := r.tunnel.conn.SendDatagram(frame); err != nil {
				return
			}
		}
	}
}
