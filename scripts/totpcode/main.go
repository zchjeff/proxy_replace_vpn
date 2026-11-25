// totpcode 按 RFC 6238 打印当前 6 位动态码,供自测脚本完成控制台 TOTP 绑定/登录。
// 用法: go run ./scripts/totpcode <base32-secret>
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/pquerna/otp/totp"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: totpcode <secret>")
		os.Exit(2)
	}
	code, err := totp.GenerateCode(os.Args[1], time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(code)
}