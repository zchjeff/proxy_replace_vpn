//go:build !agent && !client

// Package notify:企业微信群机器人 webhook 告警,同源事件 10 分钟内
// 合并(去重抑制)。webhook 未配置时为空操作。
package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// dedupWindow 是同源合并窗口。
const dedupWindow = 10 * time.Minute

// Notifier 发送告警。
type Notifier struct {
	url    string
	client *http.Client

	mu       sync.Mutex
	recent   map[string]time.Time
	suppressed map[string]int
}

// New 构造。url 为空则所有发送都是空操作。
func New(url string) *Notifier {
	return &Notifier{
		url:      strings.TrimSpace(url),
		client:   &http.Client{Timeout: 5 * time.Second},
		recent:   make(map[string]time.Time),
		suppressed: make(map[string]int),
	}
}

// Enabled 报告是否配置了 webhook。
func (n *Notifier) Enabled() bool { return n != nil && n.url != "" }

// Send 发送文本告警;同 key(source)在窗口内只发第一条,后续计数
// 抑制并在下一条附注累计条数。
func (n *Notifier) Send(source, text string) {
	if !n.Enabled() {
		return
	}
	n.mu.Lock()
	if last, ok := n.recent[source]; ok && time.Since(last) < dedupWindow {
		n.suppressed[source]++
		n.mu.Unlock()
		return
	}
	suppressed := n.suppressed[source]
	n.recent[source] = time.Now()
	delete(n.suppressed, source)
	n.mu.Unlock()

	body := fmt.Sprintf("**ZZ 告警** %s\n%s", source, text)
	if suppressed > 0 {
		body += fmt.Sprintf("\n(合并 %d 条同类事件)", suppressed+1)
	}
	go n.post(body)
}

// Info 低优先级通知(与告警共用通道,来源区分)。
func (n *Notifier) Info(source, text string) {
	if !n.Enabled() {
		return
	}
	n.mu.Lock()
	key := "info/" + source
	if last, ok := n.recent[key]; ok && time.Since(last) < dedupWindow {
		n.mu.Unlock()
		return
	}
	n.recent[key] = time.Now()
	n.mu.Unlock()
	go n.post(fmt.Sprintf("**ZZ 通知** %s\n%s", source, text))
}

func (n *Notifier) post(text string) {
	payload, _ := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":   map[string]string{"content": text},
	})
	resp, err := n.client.Post(n.url, "application/json", bytes.NewReader(payload))
	if err != nil {
		return
	}
	resp.Body.Close()
}
