package policy

import (
	"net"
	"testing"
)

func mustSet(t *testing.T, cidrs []string, ports []uint16) *Set {
	t.Helper()
	s, err := New(cidrs, ports)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestContains(t *testing.T) {
	s := mustSet(t, []string{"10.0.0.0/8", "192.168.0.0/16"}, []uint16{3306, 6379})
	if !s.ContainsIP(net.ParseIP("10.1.2.3")) {
		t.Error("10.1.2.3 should be in 10.0.0.0/8")
	}
	if s.ContainsIP(net.ParseIP("172.16.0.1")) {
		t.Error("172.16.0.1 should not match")
	}
	if !s.ContainsPort(3306) || s.ContainsPort(22) {
		t.Error("port check wrong")
	}
	var nilSet *Set
	if nilSet.ContainsIP(net.ParseIP("10.0.0.1")) || nilSet.ContainsPort(80) {
		t.Error("nil set must deny everything")
	}
}

func TestCIDRSubset(t *testing.T) {
	cap := mustSet(t, []string{"10.0.0.0/8"}, nil)
	in := mustSet(t, []string{"10.1.0.0/16", "10.2.0.0/16"}, nil)
	out1 := mustSet(t, []string{"10.1.0.0/16", "192.168.0.0/16"}, nil)
	out2 := mustSet(t, []string{"10.0.0.0/7"}, nil) // 比 cap 更大
	if !CIDRSubset(in, cap) {
		t.Error("sub should be subset")
	}
	if CIDRSubset(out1, cap) {
		t.Error("out1 should not be subset")
	}
	if CIDRSubset(out2, cap) {
		t.Error("supernet should not be subset")
	}
	if !CIDRSubset(nil, cap) {
		t.Error("nil sub should be subset")
	}
	if CIDRSubset(in, nil) {
		t.Error("nil sup should not contain anything")
	}
}

func TestParseTarget(t *testing.T) {
	for _, c := range []struct {
		in        string
		host      string
		port      uint16
		shouldErr bool
	}{
		{"10.0.0.5:3306", "10.0.0.5", 3306, false},
		{"rds1.internal:3306", "rds1.internal", 3306, false},
		{"[::1]:53", "::1", 53, false},
		{"10.0.0.5", "", 0, true},
		{"10.0.0.5:0", "", 0, true},
		{"10.0.0.5:99999", "", 0, true},
		{":3306", "", 0, true},
	} {
		h, p, err := ParseTarget(c.in)
		if c.shouldErr {
			if err == nil {
				t.Errorf("ParseTarget(%q) should fail", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseTarget(%q): %v", c.in, err)
			continue
		}
		if h != c.host || p != c.port {
			t.Errorf("ParseTarget(%q) = %q,%d want %q,%d", c.in, h, p, c.host, c.port)
		}
	}
}

func TestCheckTarget(t *testing.T) {
	s := mustSet(t, []string{"10.0.0.0/8"}, []uint16{3306})
	if err := s.CheckTarget("10.0.0.5", 3306); err != nil {
		t.Errorf("in-range target: %v", err)
	}
	if err := s.CheckTarget("10.0.0.5", 22); err == nil {
		t.Error("port 22 should be denied")
	}
	if err := s.CheckTarget("192.168.1.1", 3306); err == nil {
		t.Error("ip out of cidr should be denied")
	}
	// 主机名静态通过,运行时再查解析 IP。
	if err := s.CheckTarget("rds1.internal", 3306); err != nil {
		t.Errorf("hostname target should pass static check: %v", err)
	}
}
