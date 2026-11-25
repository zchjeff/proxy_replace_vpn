//go:build cgo

// Command zz-gui 是 zz 客户端桌面应用(Fyne 壳)。
package main

import (
	"errors"
	"fmt"
	"os"

	"zz/internal/buildinfo"
	"zz/internal/gui"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Printf("zz-gui %s\n", buildinfo.Version)
		return
	}
	if err := gui.Run(); err != nil {
		if errors.Is(err, gui.ErrAlreadyRunning) {
			fmt.Fprintln(os.Stderr, "zz-gui: 客户端已在运行")
			return
		}
		os.Stderr.WriteString("zz-gui: " + err.Error() + "\n")
		os.Exit(1)
	}
}
