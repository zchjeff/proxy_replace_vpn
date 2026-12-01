package proto

// 控制流消息类型。
const (
	// 客户端 ↔ ZZ
	TypeAuthPassword       = "auth_password"
	TypeAuthToken          = "auth_token"
	TypeAuthResp           = "auth_resp"
	TypeCertEnroll         = "cert_enroll"
	TypeCertResp           = "cert_resp"
	TypeListChannels       = "list_channels"
	TypeChannelsResp       = "channels_resp"
	TypePing               = "ping"
	TypePong               = "pong"
	TypeChannelsChanged    = "channels_changed"     // 服务端推送
	TypeForceLogout        = "force_logout"         // 服务端推送
	TypeListenAck          = "listen_ack"           // 客户端确认本地端口监听结果
	TypeChangePassword     = "change_password"      // 客户端自助改密
	TypeChangePasswordResp = "change_password_resp" // 改密结果

	// ZZ ↔ agent
	TypeConfigPush     = "config_push"
	TypeConfigAck      = "config_ack"
	TypeStatsReq       = "stats_req"
	TypeStats          = "stats"
	TypeUDPOpen        = "udp_open"
	TypeUDPOpenResp    = "udp_open_resp"
	TypeUDPClose       = "udp_close"
	TypeTestTarget     = "test_target"      // 控制台连接测试:让 agent 对通道目标做一次真实校验/拨号
	TypeTestTargetResp = "test_target_resp" // 连接测试结果
	TypeAlarm          = "alarm"
)

// ---- 客户端 ↔ ZZ 载荷 ----

// AuthPasswordReq 密码登录。
type AuthPasswordReq struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// AuthResp 登录结果;成功时带 token 与通道/云视图。
type AuthResp struct {
	OK           bool          `json:"ok"`
	Code         uint16        `json:"code,omitempty"`
	Msg          string        `json:"msg,omitempty"`
	AccessToken  string        `json:"access_token,omitempty"`
	RefreshToken string        `json:"refresh_token,omitempty"`
	ExpiresInS   int           `json:"expires_in_s,omitempty"`
	Channels     []ChannelView `json:"channels,omitempty"`
	Clouds       []CloudView   `json:"clouds,omitempty"`
	CertCount    int           `json:"cert_count,omitempty"`
	CertQuota    int           `json:"cert_quota,omitempty"`
}

// CertEnrollReq 设备证书注册(密码认证通过后)。Password 非空表示重签:
// 验密后吊销该账号全部旧证书再签发新证书。
type CertEnrollReq struct {
	PublicKeyPEM string `json:"public_key_pem"`
	Password     string `json:"password,omitempty"`
}

// CertResp 证书签发结果。
type CertResp struct {
	OK      bool   `json:"ok"`
	Code    uint16 `json:"code,omitempty"`
	Msg     string `json:"msg,omitempty"`
	CertPEM string `json:"cert_pem,omitempty"`
	Count   int    `json:"count,omitempty"`
	Quota   int    `json:"quota,omitempty"`
}

// ChangePasswordReq 客户端自助改密:需提供旧密码校验。
type ChangePasswordReq struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

// ChangePasswordResp 改密结果。
type ChangePasswordResp struct {
	OK   bool   `json:"ok"`
	Code uint16 `json:"code,omitempty"`
	Msg  string `json:"msg,omitempty"`
}

// ChannelView 客户端通道卡视图:只暴露本地端口 + 通道名 + 所属云,
// 不含 agent IP 与后端 target。
type ChannelView struct {
	Name         string `json:"name"`
	ChannelID    string `json:"channel_id"`
	Cloud        string `json:"cloud"`
	CloudDisplay string `json:"cloud_display"`
	Proto        string `json:"proto"`
	LocalPort    int    `json:"local_port,omitempty"`
	MaxSessions  int    `json:"max_sessions,omitempty"`
}

// CloudView 云标签(登记表驱动,客户端不得硬编码)。
type CloudView struct {
	ID      string `json:"id"`
	Display string `json:"display"`
}

// ListenAck 客户端确认某通道本地监听结果。
type ListenAck struct {
	ChannelID string `json:"channel_id"`
	OK        bool   `json:"ok"`
	Port      int    `json:"port,omitempty"`
	Code      uint16 `json:"code,omitempty"`
	Msg       string `json:"msg,omitempty"`
}

// ForceLogout 服务端要求登出(吊销/禁用/被踢)。
type ForceLogout struct {
	Code uint16 `json:"code,omitempty"`
	Msg  string `json:"msg,omitempty"`
}

// ---- ZZ ↔ agent 载荷 ----

// ConfigPush 配置下发(blob + 签名),[]byte 走 base64。
type ConfigPush struct {
	Version uint64 `json:"version"`
	Blob    []byte `json:"blob"`
	Sig     []byte `json:"sig"`
}

// ConfigAck 配置应答。config_sha256 用于漂移比对(agent 上报的
// 实际生效配置哈希 vs ZZ 期望版本)。cap_cidrs 是 agent 本机 cap,
// 回带给 ZZ 做“两端 cap 不一致”的诊断(旧 agent 不带该字段)。
type ConfigAck struct {
	Version      uint64   `json:"version"`
	OK           bool     `json:"ok"`
	Code         uint16   `json:"code,omitempty"`
	Msg          string   `json:"msg,omitempty"`
	ConfigSha256 string   `json:"config_sha256,omitempty"`
	CapCIDRs     []string `json:"cap_cidrs,omitempty"`
}

// StatsReq 拉取 agent 状态。
type StatsReq struct{}

// Stats agent 上报的状态(PROJECT.md「进程与运维」清单)。
type Stats struct {
	FD              int    `json:"fd"`
	MemKB           int64  `json:"mem_kb"`
	Streams         int    `json:"streams"`
	Backends        int    `json:"backends"`
	RTTms           int64  `json:"rtt_ms,omitempty"`
	ConfigVersion   uint64 `json:"config_version,omitempty"`
	ConfigSha256    string `json:"config_sha256,omitempty"`
	UptimeS         int64  `json:"uptime_s"`
	BackendAttempts int64  `json:"backend_attempts,omitempty"`
	BackendFailures int64  `json:"backend_failures,omitempty"`
	// CapCIDRs 是 agent 本机 cap(诊断两端 cap 不一致用;旧 agent 不带)。
	CapCIDRs []string `json:"cap_cidrs,omitempty"`
}

// UDPOpen 在 ZZ↔agent 控制流上建立 UDP 会话(sid 由 ZZ 分配,agent 侧
// 会话键)。鉴权在这一步完成,数据报按 sid 直接收发。
type UDPOpen struct {
	SID       uint32 `json:"sid"`
	ChannelID string `json:"channel_id"`
}

// UDPOpenResp UDP 会话建立结果。
type UDPOpenResp struct {
	SID  uint32 `json:"sid"`
	OK   bool   `json:"ok"`
	Code uint16 `json:"code,omitempty"`
	Msg  string `json:"msg,omitempty"`
}

// UDPClose 显式关闭 UDP 会话。
type UDPClose struct {
	SID uint32 `json:"sid"`
}

// TestTargetReq 连接测试请求(id 由 ZZ 分配,应答按 id 关联)。
type TestTargetReq struct {
	ID        uint64 `json:"id"`
	ChannelID string `json:"channel_id"`
}

// TestTargetResp 连接测试结果:agent 对通道目标做一次与业务链路一致的
// 校验/拨号(TCP 真实拨号并测 RTT;UDP 只校验白名单,无法验证监听)。
type TestTargetResp struct {
	ID        uint64 `json:"id"`
	ChannelID string `json:"channel_id"`
	OK        bool   `json:"ok"`
	Code      uint16 `json:"code,omitempty"`
	Msg       string `json:"msg,omitempty"`
	RTTms     int64  `json:"rtt_ms,omitempty"`
}

// Alarm agent 侧告警(如整包拒绝、目标越界),ZZ 转 notify。
type Alarm struct {
	Code   uint16 `json:"code"`
	Detail string `json:"detail"`
}

// Ping / Pong 心跳,sent_at 供 RTT 估算。
type Ping struct {
	SentAt int64 `json:"sent_at,omitempty"`
}

// Pong 是 Ping 的应答,原样带回 sent_at。
type Pong struct {
	SentAt int64 `json:"sent_at,omitempty"`
}
