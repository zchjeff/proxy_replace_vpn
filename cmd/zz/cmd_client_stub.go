//go:build agent

package main

// cmdClient 在 agent 产物中不存在。
func cmdClient(args []string) error { return notBuilt("client") }

// clientExitCode 在 agent 产物中无 clientcli 依赖,恒返回 1。
func clientExitCode(err error) int { return 1 }
