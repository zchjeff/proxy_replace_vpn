//go:build agent

package main

// cmdClient 在 agent 产物中不存在。
func cmdClient(args []string) error { return notBuilt("client") }
