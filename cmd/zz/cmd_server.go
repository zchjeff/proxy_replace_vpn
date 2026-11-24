//go:build !agent && !client

package main

// cmdServer:M2 里程碑实现(接入网关/隧道管理器/中继/配置签发)。
func cmdServer(args []string) error {
	return notBuilt("server")
}
