package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"zz/internal/transport"
)

// cmdProbe 探测 agent 端点(或任意 ZZ 端点)的双栈可达性:
// UDP/QUIC 与 TCP/TLS 各探一次,抓取对端证书指纹。
func cmdProbe(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	alpn := fs.String("alpn", "zz-agent/1", "期望的 ALPN")
	timeout := fs.Duration("timeout", 5*time.Second, "每栈探测超时")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("用法: zz probe <host:port>")
	}
	addr := fs.Arg(0)
	res := transport.Probe(context.Background(), addr, *alpn, *timeout)
	fmt.Printf("探测 %s\n\n%s\n", addr, res)
	if !res.UDP.Reachable && !res.TCP.Reachable {
		os.Exit(1)
	}
	return nil
}
