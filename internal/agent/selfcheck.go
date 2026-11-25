package agent

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"zz/internal/config"
	"zz/internal/transport"
)

// CheckResult 是 selfcheck 单项结果。
type CheckResult struct {
	Name   string
	OK     bool
	Detail string
}

// SelfCheck 逐项体检:策略文件、证书、cap、签名公钥、状态目录、磁盘上
// 的已生效配置、监听端口可绑定性。返回全部结果,任一失败即返回 error。
func SelfCheck(cfg *Policy, configPath string) ([]CheckResult, error) {
	var results []CheckResult
	add := func(name string, ok bool, detail string) {
		results = append(results, CheckResult{Name: name, OK: ok, Detail: detail})
	}

	// 策略文件本身
	if _, err := LoadPolicy(configPath); err != nil {
		add("policy", false, err.Error())
		return results, err
	}
	add("policy", true, configPath)

	// 证书:可加载 + 30 天内过期告警
	cert, err := transport.LoadCert(cfg.Tunnel.Cert, cfg.Tunnel.Key)
	if err != nil {
		add("cert", false, err.Error())
	} else if time.Until(cert.Leaf.NotAfter) < 30*24*time.Hour {
		add("cert", true, fmt.Sprintf("可加载,但 %s 过期(%.0f 天后)", cert.Leaf.NotAfter.Format("2006-01-02"), time.Until(cert.Leaf.NotAfter).Hours()/24))
	} else {
		add("cert", true, "可加载,有效期充足")
	}

	// cap:权限 0600 + 可解析
	if _, err := cfg.LoadCapSet(); err != nil {
		add("cap", false, err.Error())
	} else {
		add("cap", true, cfg.CapPath())
	}

	// 签名公钥
	if _, err := cfg.SignPub(); err != nil {
		add("sign-pubkey", false, err.Error())
	} else {
		add("sign-pubkey", true, "Ed25519 公钥可解析")
	}

	// ZZ 指纹
	if _, err := cfg.ZZPin(); err != nil {
		add("zz-pin", false, err.Error())
	} else {
		add("zz-pin", true, "指纹可解析")
	}

	// 状态目录可写
	if err := os.MkdirAll(cfg.State.Dir, 0o700); err != nil {
		add("state-dir", false, err.Error())
	} else if probe := filepath.Join(cfg.State.Dir, ".selfcheck"); func() error {
		return os.WriteFile(probe, []byte("ok"), 0o600)
	}() != nil {
		add("state-dir", false, "不可写")
	} else {
		_ = os.Remove(probe)
		add("state-dir", true, cfg.State.Dir)
	}

	// 磁盘上的已生效配置:能验签通过
	store := config.NewStore(cfg.State.Dir)
	blob, sig, version, err := store.LoadLatest()
	if err == config.ErrNoConfig {
		add("stored-config", true, "尚无配置(等待首个验签下发,业务流将回 E2010)")
	} else if err != nil {
		add("stored-config", false, err.Error())
	} else {
		signPub, _ := cfg.SignPub()
		capSet, _ := cfg.LoadCapSet()
		if version == 0 {
			version = 1
		}
		if _, err := config.VerifyBlob(blob, sig, signPub, version-1, capSet); err != nil {
			add("stored-config", false, "验签失败: "+err.Error())
		} else {
			add("stored-config", true, fmt.Sprintf("版本 %d 验签通过", version))
		}
	}

	// 监听端口可绑定(UDP + TCP 同端口)
	{
		udpOK, tcpOK, detail := probeListen(cfg.Tunnel.Listen)
		if udpOK && tcpOK {
			add("listen", true, detail)
		} else {
			add("listen", false, detail)
		}
	}

	var failed []string
	for _, r := range results {
		if !r.OK {
			failed = append(failed, r.Name)
		}
	}
	if len(failed) > 0 {
		return results, fmt.Errorf("selfcheck failed: %v", failed)
	}
	return results, nil
}

// probeListen 试绑 UDP 与 TCP(各绑即释放)。agent 未运行时应双双成功;
// agent 正在运行时端口被占属预期,selfcheck 应在停机状态运行。
func probeListen(listen string) (udpOK, tcpOK bool, detail string) {
	udpOK, tcpOK = true, true
	if lc, err := net.ListenPacket("udp", listen); err != nil {
		udpOK = false
	} else {
		lc.Close()
	}
	if ln, err := net.Listen("tcp", listen); err != nil {
		tcpOK = false
	} else {
		ln.Close()
	}
	switch {
	case udpOK && tcpOK:
		detail = listen + " (udp+tcp 可绑定)"
	case udpOK:
		detail = listen + " TCP 端口被占用(agent 正在运行?selfcheck 需停机运行)"
	case tcpOK:
		detail = listen + " UDP 端口被占用(agent 正在运行?selfcheck 需停机运行)"
	default:
		detail = listen + " UDP/TCP 均被占用(agent 正在运行?selfcheck 需停机运行)"
	}
	return udpOK, tcpOK, detail
}
