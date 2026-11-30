package agent

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestStreamIdleAcrossBothDirections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, stream := net.Pipe()
		backend, db := net.Pipe()
		defer client.Close()
		defer db.Close()
		ss := &streamSess{stream: stream, backend: backend, idle: time.Minute, closed: make(chan struct{})}
		done := make(chan struct{})
		go func() { splice(ss); close(done) }()
		// 数据库持续向客户端发送,反向完全静默。
		var b [1]byte
		for i := 0; i < 6; i++ {
			go db.Write([]byte{1})
			if _, err := io.ReadFull(client, b[:]); err != nil {
				t.Fatalf("持续传输时断开: %v", err)
			}
			synctest.Wait()
			time.Sleep(ss.idle / 3)
		}
		time.Sleep(ss.idle)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("双向空闲后仍未回收")
		}
	})
}

func TestConcurrentChannelSlots(t *testing.T) {
	a := &Agent{slots: make(map[string]int)}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 64; i++ {
		wg.Go(func() {
			<-start
			if a.reserveSlot("db", 3) {
				accepted.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := accepted.Load(); n != 3 {
		t.Fatalf("并发占用 %d 个名额,期望 3", n)
	}
	a.releaseSlot("db")
	if !a.reserveSlot("db", 3) || a.reserveSlot("db", 3) {
		t.Fatal("名额释放后没有正确复用")
	}
}
