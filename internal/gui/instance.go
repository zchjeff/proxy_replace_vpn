//go:build cgo

package gui

import "errors"

// ErrAlreadyRunning 表示同一用户已有 ZZ 客户端实例在运行。
var ErrAlreadyRunning = errors.New("ZZ 客户端已在运行")
