//go:build cgo && !windows

package gui

import (
	"os"
	"path/filepath"
	"syscall"
)

// acquireInstance 用文件锁保证同一用户只跑一个 GUI。
// 返回释放函数；ok=false 表示已有实例持锁。
func acquireInstance() (release func(), ok bool, err error) {
	path := filepath.Join(stateRoot(), "zz-gui.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		_ = os.Remove(path)
	}, true, nil
}
