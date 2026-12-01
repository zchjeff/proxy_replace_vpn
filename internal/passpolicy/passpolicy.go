// Package passpolicy 定义 ZZ 用户密码的强度策略。
//
// 该包不带任何 build tag,以便服务端(签发/控制台)、客户端(GUI 预校验)与 CLI
// 共用同一套规则,避免各处口径漂移。服务端仍是权威校验方,GUI 只做体验层预校验。
package passpolicy

import (
	"errors"
	"unicode"
	"unicode/utf8"
)

// MinLen 是密码的最小字符数(按 rune 计,而非字节)。
const MinLen = 8

// Validate 校验密码强度:至少 MinLen 个字符,且同时包含字母和数字。
// 返回的 error 文案面向终端用户,可直接展示。
func Validate(pw string) error {
	if utf8.RuneCountInString(pw) < MinLen {
		return errors.New("密码至少需要 8 个字符")
	}
	var hasLetter, hasDigit bool
	for _, r := range pw {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
			hasDigit = true
		}
	}
	if !hasLetter || !hasDigit {
		return errors.New("密码必须同时包含字母和数字")
	}
	return nil
}
