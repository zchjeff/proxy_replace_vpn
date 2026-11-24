// Package buildinfo 携带构建期注入的版本信息,三端产物共用。
package buildinfo

// Version 通过 -ldflags "-X zz/internal/buildinfo.Version=..." 注入。
var Version = "dev"

// IsRelease 报告是否为正式构建产物。
func IsRelease() bool { return Version != "dev" }
