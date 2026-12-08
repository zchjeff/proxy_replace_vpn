//go:build !agent

package main

import "testing"

func TestClientSplitArgs(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		valueFlags map[string]bool
		wantFlags  []string
		wantRest   []string
	}{
		{
			name:       "选项在位置参数之后",
			args:       []string{"ch-a-01", "--state-dir", "/tmp/x"},
			valueFlags: map[string]bool{"state-dir": true},
			wantFlags:  []string{"--state-dir", "/tmp/x"},
			wantRest:   []string{"ch-a-01"},
		},
		{
			name:       "等号形式不吞下一个参数",
			args:       []string{"--state-dir=/tmp/x", "ch-a-01"},
			valueFlags: map[string]bool{"state-dir": true},
			wantFlags:  []string{"--state-dir=/tmp/x"},
			wantRest:   []string{"ch-a-01"},
		},
		{
			name:       "布尔选项混排",
			args:       []string{"--json", "check", "--json=false"},
			valueFlags: nil,
			wantFlags:  []string{"--json", "--json=false"},
			wantRest:   []string{"check"},
		},
		{
			name:       "双横线之后全部视为位置参数",
			args:       []string{"--state-dir", "/tmp/x", "--", "ch-a-01", "--not-a-flag"},
			valueFlags: map[string]bool{"state-dir": true},
			wantFlags:  []string{"--state-dir", "/tmp/x"},
			wantRest:   []string{"ch-a-01", "--not-a-flag"},
		},
		{
			name:       "取值选项在末尾缺值不越界",
			args:       []string{"ch-a-01", "--state-dir"},
			valueFlags: map[string]bool{"state-dir": true},
			wantFlags:  []string{"--state-dir"},
			wantRest:   []string{"ch-a-01"},
		},
		{
			name:       "未知选项留在选项组由 flag 包报错",
			args:       []string{"ch-a-01", "--typo", "x"},
			valueFlags: map[string]bool{},
			wantFlags:  []string{"--typo"},
			wantRest:   []string{"ch-a-01", "x"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			flags, rest := clientSplitArgs(c.args, c.valueFlags)
			if len(flags) != len(c.wantFlags) {
				t.Fatalf("flags = %v, want %v", flags, c.wantFlags)
			}
			for i := range flags {
				if flags[i] != c.wantFlags[i] {
					t.Fatalf("flags = %v, want %v", flags, c.wantFlags)
				}
			}
			if len(rest) != len(c.wantRest) {
				t.Fatalf("rest = %v, want %v", rest, c.wantRest)
			}
			for i := range rest {
				if rest[i] != c.wantRest[i] {
					t.Fatalf("rest = %v, want %v", rest, c.wantRest)
				}
			}
		})
	}
}
