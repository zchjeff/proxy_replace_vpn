package passpolicy

import "testing"

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		pw   string
		ok   bool
	}{
		{"过短", "a1b2c3", false},
		{"只有字母", "abcdefgh", false},
		{"只有数字", "12345678", false},
		{"恰好满足", "abcd1234", true},
		{"更长且混排", "Str0ngPass!", true},
		{"空串", "", false},
		{"中文加数字长度按 rune", "密码密码密码12", true},
		{"中文不足且无数字", "密码密码", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(c.pw)
			if c.ok && err != nil {
				t.Fatalf("Validate(%q) 期望通过,得到错误: %v", c.pw, err)
			}
			if !c.ok && err == nil {
				t.Fatalf("Validate(%q) 期望失败,却通过了", c.pw)
			}
		})
	}
}
