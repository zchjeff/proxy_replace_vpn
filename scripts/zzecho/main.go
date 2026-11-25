//go:build ignore

// 自测用回声后端:TCP 端口回显,UDP 端口回显。
// 用法: go run scripts/zzecho/main.go <tcpPort> <udpPort>
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"sync"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: zzecho <tcpPort> <udpPort>")
		os.Exit(2)
	}
	tcpPort, udpPort := os.Args[1], os.Args[2]
	var wg sync.WaitGroup

	ln, err := net.Listen("tcp", "127.0.0.1:"+tcpPort)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tcp listen:", err)
		os.Exit(1)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()

	pc, err := net.ListenPacket("udp", "127.0.0.1:"+udpPort)
	if err != nil {
		fmt.Fprintln(os.Stderr, "udp listen:", err)
		os.Exit(1)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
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

	fmt.Printf("zzecho listening tcp=%s udp=%s\n", tcpPort, udpPort)
	wg.Wait()
}
