//go:build cgo

package gui

import "testing"

func TestAcquireInstance(t *testing.T) {
	t.Setenv("ZZ_STATE_DIR", t.TempDir())

	release, ok, err := acquireInstance()
	if err != nil {
		t.Fatalf("首次加锁失败: %v", err)
	}
	if !ok {
		t.Fatal("首次加锁应成功")
	}
	defer release()

	if _, ok, err := acquireInstance(); err != nil {
		t.Fatalf("第二次加锁返回错误: %v", err)
	} else if ok {
		t.Fatal("同一进程第二次加锁不应成功")
	}
}

func TestAcquireInstanceAfterRelease(t *testing.T) {
	t.Setenv("ZZ_STATE_DIR", t.TempDir())

	release, ok, err := acquireInstance()
	if err != nil || !ok {
		t.Fatalf("首次加锁失败: ok=%v err=%v", ok, err)
	}
	release()

	release2, ok, err := acquireInstance()
	if err != nil || !ok {
		t.Fatalf("释放后应能重新加锁: ok=%v err=%v", ok, err)
	}
	release2()
}
