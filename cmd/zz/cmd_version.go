package main

import (
	"fmt"

	"zz/internal/buildinfo"
)

func cmdVersion(args []string) error {
	fmt.Printf("zz %s (%s)\n", buildinfo.Version, buildinfo.Flavor)
	return nil
}
