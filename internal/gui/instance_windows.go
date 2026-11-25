//go:build cgo && windows

package gui

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// acquireInstance 用 LockFileEx 保证同一用户只跑一个 GUI。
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
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol,
	)
	if err != nil {
		_ = f.Close()
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
		_ = f.Close()
		_ = os.Remove(path)
	}, true, nil
}
