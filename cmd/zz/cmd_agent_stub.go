//go:build client

package main

// cmdAgent 在客户端产物中不存在。
func cmdAgent(args []string) error { return notBuilt("agent") }
