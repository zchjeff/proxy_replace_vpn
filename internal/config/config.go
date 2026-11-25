// Package config 实现签名配置包:编码、Ed25519 签名、验签链与原子落盘。
//
// 验签链(顺序固定,失败即整包拒绝):
//  1. Ed25519 验签(对精确字节 blob,不重编码)
//  2. version 严格递增(回滚即拒绝)
//  3. JSON 严格解码,未知字段即拒绝(cap_cidrs 注入在这步暴露)
//  4. cloud 非空
//  5. allowed ⊆ cap
//  6. 每通道 target:端口必查 allowed_ports,IP 字面量必查 allowed_cidrs
//
// 落盘:v<N>.json + v<N>.sig + current 指针,tmp+fsync+rename 原子替换。
package config

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"zz/internal/policy"
)

// Channel 是一条通道的登记信息。a/b/c 是数据不是枚举,channel_id 形如
// ch-a-01。Proto 只认 "tcp" / "udp"。
type Channel struct {
	ChannelID    string `json:"channel_id"`
	Proto        string `json:"proto"`
	Target       string `json:"target"`
	MaxSessions  int    `json:"max_sessions"`
	IdleTimeoutS int    `json:"idle_timeout_s"`
	// 附加约束:S4 的时间段与单会话限速(0/空 = 不限)。
	TimeFrom      string `json:"time_from,omitempty"`
	TimeTo        string `json:"time_to,omitempty"`
	BandwidthKBps int    `json:"bandwidth_kbps,omitempty"`
}

// Package 是下发给一个云 agent 的配置包。
type Package struct {
	Cloud        string    `json:"cloud"`
	Version      uint64    `json:"version"`
	IssuedAt     time.Time `json:"issued_at"`
	Channels     []Channel `json:"channels"`
	AllowedCIDRs []string  `json:"allowed_cidrs"`
	AllowedPorts []uint16  `json:"allowed_ports"`
}

// Encode 序列化为待签名字节(验签对的是这份精确字节)。
func Encode(p *Package) []byte {
	b, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	return b
}

// Sign 用 Ed25519 对 blob 精确字节签名。
func Sign(priv ed25519.PrivateKey, blob []byte) []byte {
	return ed25519.Sign(priv, blob)
}

// SumHex 返回 blob 的 SHA-256 hex(小写,配置指纹)。
func SumHex(blob []byte) string {
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:])
}

// VerifyError 标记验签链在哪一步失败。
type VerifyError struct {
	Step   string
	Detail string
}

func (e *VerifyError) Error() string {
	return fmt.Sprintf("config: verify failed at %s: %s", e.Step, e.Detail)
}

// ErrNoConfig 表示本地没有任何已生效配置(agent 自举期)。
var ErrNoConfig = errors.New("config: no verified config on disk")

// VerifyBlob 对内存中的 blob+sig 跑完整验签链。prevVersion 传当前已
// 生效版本号(无配置传 0)。cap 传本地 cap 快照(cap_cidrs)。
func VerifyBlob(blob, sig []byte, pub ed25519.PublicKey, prevVersion uint64, cap *policy.Set) (*Package, error) {
	if len(blob) == 0 {
		return nil, &VerifyError{Step: "signature", Detail: "empty blob"}
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, blob, sig) {
		return nil, &VerifyError{Step: "signature", Detail: "bad signature"}
	}
	var p Package
	dec := json.NewDecoder(bytes.NewReader(blob))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, &VerifyError{Step: "decode", Detail: err.Error()}
	}
	if prevVersion == 0 {
		// 首包无前置版本要求
	} else if p.Version <= prevVersion {
		return nil, &VerifyError{Step: "version", Detail: fmt.Sprintf("version %d not greater than current %d (rollback rejected)", p.Version, prevVersion)}
	}
	if p.Cloud == "" {
		return nil, &VerifyError{Step: "cloud", Detail: "cloud is empty"}
	}
	allowed, err := policy.New(p.AllowedCIDRs, p.AllowedPorts)
	if err != nil {
		return nil, &VerifyError{Step: "allowed-parse", Detail: err.Error()}
	}
	if cap == nil {
		return nil, &VerifyError{Step: "allowed-subset-cap", Detail: "no local cap loaded"}
	}
	if !policy.CIDRSubset(allowed, cap) {
		return nil, &VerifyError{Step: "allowed-subset-cap",
			Detail: fmt.Sprintf("allowed %v not subset of cap %v", p.AllowedCIDRs, cap.CIDRs())}
	}
	seen := make(map[string]bool, len(p.Channels))
	for _, ch := range p.Channels {
		if ch.ChannelID == "" {
			return nil, &VerifyError{Step: "channel", Detail: "empty channel_id"}
		}
		if seen[ch.ChannelID] {
			return nil, &VerifyError{Step: "channel", Detail: "duplicate channel_id " + ch.ChannelID}
		}
		seen[ch.ChannelID] = true
		if ch.Proto != "tcp" && ch.Proto != "udp" {
			return nil, &VerifyError{Step: "channel", Detail: fmt.Sprintf("channel %s: proto must be tcp/udp, got %q", ch.ChannelID, ch.Proto)}
		}
		host, port, err := policy.ParseTarget(ch.Target)
		if err != nil {
			return nil, &VerifyError{Step: "channel", Detail: fmt.Sprintf("channel %s: %v", ch.ChannelID, err)}
		}
		if err := allowed.CheckTarget(host, port); err != nil {
			return nil, &VerifyError{Step: "channel", Detail: fmt.Sprintf("channel %s: %v", ch.ChannelID, err)}
		}
		if ch.MaxSessions < 0 {
			return nil, &VerifyError{Step: "channel", Detail: fmt.Sprintf("channel %s: negative max_sessions", ch.ChannelID)}
		}
		if ch.BandwidthKBps < 0 {
			return nil, &VerifyError{Step: "channel", Detail: fmt.Sprintf("channel %s: negative bandwidth_kbps", ch.ChannelID)}
		}
		if _, _, err := ParseWindow(ch.TimeFrom, ch.TimeTo); err != nil {
			return nil, &VerifyError{Step: "channel", Detail: fmt.Sprintf("channel %s: %v", ch.ChannelID, err)}
		}
	}
	return &p, nil
}

// ParseWindow 校验并返回时间段的起止分钟(0-1439)。两端都空表示不限制。
// 支持跨零点(如 22:00–06:00);from==to 视为非法。
func ParseWindow(from, to string) (start, end int, err error) {
	if from == "" && to == "" {
		return 0, 0, nil
	}
	if from == "" || to == "" {
		return 0, 0, fmt.Errorf("time_from/time_to 必须同时填写或同时留空")
	}
	parse := func(s string) (int, error) {
		if len(s) != 5 || s[2] != ':' || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' ||
			s[3] < '0' || s[3] > '9' || s[4] < '0' || s[4] > '9' {
			return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
		}
		t, e := time.Parse("15:04", s)
		if e != nil {
			return 0, fmt.Errorf("时间格式应为 HH:MM: %q", s)
		}
		return t.Hour()*60 + t.Minute(), nil
	}
	if start, err = parse(from); err != nil {
		return 0, 0, err
	}
	if end, err = parse(to); err != nil {
		return 0, 0, err
	}
	if start == end {
		return 0, 0, fmt.Errorf("time_from 与 time_to 不能相同")
	}
	return start, end, nil
}

// WithinWindow 判断 t 是否落在 [from,to) 内。from>to 表示跨零点。
func WithinWindow(from, to string, t time.Time) bool {
	start, end, err := ParseWindow(from, to)
	if err != nil {
		return false
	}
	if from == "" && to == "" {
		return true
	}
	m := t.Hour()*60 + t.Minute()
	if start < end {
		return m >= start && m < end
	}
	return m >= start || m < end
}
