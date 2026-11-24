//go:build agent || client

package main

// cmdServer 在 agent/client 产物中不存在(物理剔除签名/存储/服务端代码)。
func cmdServer(args []string) error { return notBuilt("server") }
