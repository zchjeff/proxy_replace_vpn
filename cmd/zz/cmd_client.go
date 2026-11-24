//go:build !agent

package main

// cmdClient:M4 里程碑实现(clientcore + GUI 由 zz-gui 承载)。
func cmdClient(args []string) error {
	return notBuilt("client")
}
