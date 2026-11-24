//go:build !agent && !client

package buildinfo

func init() { Flavor = "server+agent" }
