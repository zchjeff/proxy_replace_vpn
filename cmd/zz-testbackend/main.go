// Command zz-testbackend 是 Docker/集成测试用的回声后端。
//
// 与 scripts/zzecho 不同，它默认绑定 0.0.0.0，能被同网段的 agent
// 容器访问；TCP 与 UDP 可分别指定地址，传空字符串则关闭对应协议。
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

func main() {
	tcpAddr := flag.String("tcp", "0.0.0.0:9001", "TCP 回声监听地址，空=关闭")
	udpAddr := flag.String("udp", "0.0.0.0:9002", "UDP 回声监听地址，空=关闭")
	flag.Parse()

	var wg sync.WaitGroup
	var closers []io.Closer

	if *tcpAddr != "" {
		ln, err := net.Listen("tcp", *tcpAddr)
		if err != nil {
			log.Fatalf("tcp listen %s: %v", *tcpAddr, err)
		}
		closers = append(closers, ln)
		wg.Add(1)
		go func() {
			defer wg.Done()
			log.Printf("testbackend tcp listening %s", ln.Addr())
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					_, _ = io.Copy(c, c)
				}()
			}
		}()
	}

	if *udpAddr != "" {
		pc, err := net.ListenPacket("udp", *udpAddr)
		if err != nil {
			log.Fatalf("udp listen %s: %v", *udpAddr, err)
		}
		closers = append(closers, pc)
		wg.Add(1)
		go func() {
			defer wg.Done()
			log.Printf("testbackend udp listening %s", pc.LocalAddr())
			buf := make([]byte, 65535)
			for {
				n, addr, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}
				if _, err := pc.WriteTo(buf[:n], addr); err != nil {
					return
				}
			}
		}()
	}

	if len(closers) == 0 {
		fmt.Fprintln(os.Stderr, "zz-testbackend: 至少开启 tcp 或 udp 之一")
		os.Exit(2)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	for _, c := range closers {
		_ = c.Close()
	}
	wg.Wait()
}