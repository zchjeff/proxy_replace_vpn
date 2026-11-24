// Package policy 实现两级白名单的纯函数核心:
//
//	本地 cap(存 cap.yaml,root 0600,只在服务器本地改)
//	⊇ 签名下发的 allowed_cidrs / allowed_ports
//	⊇ 每个通道 target(host:port)。
//
// Set 是不可变快照,agent 热加载即原子替换整个 Set。
package policy

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Set 是一份 CIDR + 端口白名单快照。
type Set struct {
	cidrs []*net.IPNet
	ports map[uint16]struct{}
}

// New 解析并构建快照。cidrs / ports 可为空(空集 = 全拒绝)。
func New(cidrs []string, ports []uint16) (*Set, error) {
	s := &Set{ports: make(map[uint16]struct{}, len(ports))}
	for _, c := range cidrs {
		_, ipn, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			return nil, fmt.Errorf("policy: bad cidr %q: %w", c, err)
		}
		s.cidrs = append(s.cidrs, ipn)
	}
	for _, p := range ports {
		s.ports[p] = struct{}{}
	}
	return s, nil
}

// CIDRs 返回快照内的 CIDR 列表。
func (s *Set) CIDRs() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.cidrs))
	for i, c := range s.cidrs {
		out[i] = c.String()
	}
	return out
}

// Ports 返回快照内的端口列表(升序)。
func (s *Set) Ports() []uint16 {
	if s == nil {
		return nil
	}
	out := make([]uint16, 0, len(s.ports))
	for p := range s.ports {
		out = append(out, p)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// Empty 报告集合是否不含任何 CIDR 与端口。
func (s *Set) Empty() bool {
	return s == nil || (len(s.cidrs) == 0 && len(s.ports) == 0)
}

// ContainsIP 报告 ip 是否命中任一 CIDR。
func (s *Set) ContainsIP(ip net.IP) bool {
	if s == nil {
		return false
	}
	for _, c := range s.cidrs {
		if c.Contains(ip) {
			return true
		}
	}
	return false
}

// ContainsPort 报告端口是否命中白名单。
func (s *Set) ContainsPort(p uint16) bool {
	if s == nil {
		return false
	}
	_, ok := s.ports[p]
	return ok
}

// CIDRSubset 报告 sub 的每个 CIDR 都被 sup 中某个 CIDR 完全包含。
// 这是「allowed ⊆ cap」的判定。
func CIDRSubset(sub, sup *Set) bool {
	if sup == nil {
		return false
	}
	if sub == nil {
		return true
	}
	for _, a := range sub.cidrs {
		covered := false
		for _, b := range sup.cidrs {
			if cidrContainsCIDR(b, a) {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// cidrContainsCIDR 报告 outer 是否完整包含 inner(先对齐前缀再比较掩码)。
func cidrContainsCIDR(outer, inner *net.IPNet) bool {
	on, _ := outer.Mask.Size()
	in, _ := inner.Mask.Size()
	if on > in {
		return false // outer 前缀更长,不可能包含 inner
	}
	ip := inner.IP.Mask(outer.Mask)
	return outer.IP.Equal(ip)
}

// ParseTarget 解析 host:port。host 允许 IP 字面量或主机名(登记表里
// 可能写 rds1.internal:3306);端口必须是 1-65535 的纯数字。
func ParseTarget(s string) (host string, port uint16, err error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(s))
	if err != nil {
		return "", 0, fmt.Errorf("policy: bad target %q: %w", s, err)
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || p == 0 {
		return "", 0, fmt.Errorf("policy: bad port in target %q", s)
	}
	if host == "" {
		return "", 0, fmt.Errorf("policy: empty host in target %q", s)
	}
	return host, uint16(p), nil
}

// CheckTarget 对已解析的 target 做静态校验:
// 端口必须在集合内;host 是 IP 字面量时必须命中 CIDR。
// 主机名无法静态判定,由 agent 在拨号解析后按解析出的 IP 再查一次
// (防 DNS rebinding:解析结果换了,拨号前仍然要过 CIDR)。
func (s *Set) CheckTarget(host string, port uint16) error {
	if s == nil {
		return fmt.Errorf("policy: nil set")
	}
	if !s.ContainsPort(port) {
		return fmt.Errorf("policy: port %d not in allowed ports", port)
	}
	if ip := net.ParseIP(host); ip != nil {
		if !s.ContainsIP(ip) {
			return fmt.Errorf("policy: ip %s not in allowed cidrs", host)
		}
	}
	return nil
}

// CheckResolvedIP 在拨号前校验解析出的 IP(主机名通道的运行时二次校验)。
func (s *Set) CheckResolvedIP(ip netip.Addr) error {
	if s == nil {
		return fmt.Errorf("policy: nil set")
	}
	if !s.ContainsIP(net.IP(ip.AsSlice())) {
		return fmt.Errorf("policy: resolved ip %s not in allowed cidrs", ip)
	}
	return nil
}
