//go:build !agent && !client

package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"zz/internal/authn"
	"zz/internal/buildinfo"
	"zz/internal/notify"
	"zz/internal/server"
	"zz/internal/signer"
	"zz/internal/store"
	"zz/internal/transport"
)

// ServerConfig 是 /etc/zz/server.yaml。
type ServerConfig struct {
	Listen          string `yaml:"listen"`
	KeysDir         string `yaml:"keys_dir"`
	DataDir         string `yaml:"data_dir"`
	ClientCertQuota int    `yaml:"client_cert_quota"` // 每账号设备证书上限;0 = 默认 3(win/mac GUI + Linux CLI)
	Log             struct {
		Level string `yaml:"level"`
		File  string `yaml:"file"`
	} `yaml:"log"`
	Console struct {
		Listen            string `yaml:"listen"`              // 如 127.0.0.1:7001;空 = 不启控制台
		PackageDir        string `yaml:"package_dir"`         // 安装物料生成目录
		AgentImage        string `yaml:"agent_image"`         // agent 镜像仓库,如 registry.example/zz/zz-agent;空 = registry.example 占位
		AgentBuild        bool   `yaml:"agent_build"`         // 出源码自建物料(包内带 Dockerfile 与源码子集,无需镜像仓库)
		AgentSource       string `yaml:"agent_source"`        // 源码归档路径;空 = /usr/share/zz/agent-src.tgz 或可执行文件同目录
		ClientAddr        string `yaml:"client_addr"`         // 员工端 ZZ 接入地址(如 10.0.0.8:7000),用于接入配置;空 = 由请求主机 + 网关端口推导
		ClientDownloadURL string `yaml:"client_download_url"` // 员工端安装包下载地址(如 GitHub Release 页);空 = 用控制台 /download
		ClientReleaseDir  string `yaml:"client_release_dir"`  // 员工端安装包发布目录;空 = 数据目录下 client-releases
	} `yaml:"console"`
	Notify struct {
		Webhook string `yaml:"webhook"` // 企业微信机器人 webhook;空 = 不告警
	} `yaml:"notify"`
}

const serverUsage = `用法: zz server <子命令> [参数]

子命令:
  init                 初始化密钥与配置(--config 默认 /etc/zz/server.yaml)
  run                  前台运行服务端
  pin                  打印 ZZ 隧道证书指纹(64 位 hex 与带冒号两种形态)
  admin <子命令>       数据面引导(控制台上线前的最小运维面):
    add-user <name> [--password pw]          建用户(不传密码则生成并打印)
    passwd <name> [--password pw]            改密
    add-cloud <id> <display> [--cap 10.0.0.0/8,172.16.0.0/12]
                                             登记云(cap=本云 VPC 网段,出包预填)
    del-cloud <id>                          清理云(软删;须先删该云全部通道,agent 随云清理)
    add-agent <cloud> <name> <endpoint> <cert_fp>
    add-channel <cloud> <channel_id> <name> <tcp|udp> <target> [--max n] [--idle s]
    del-channel <channel_id>                 软删(通道名永久禁复用)
    enable-channel / disable-channel <channel_id>
    add-group <name>                         建组
    user-group <user> <group>                用户入组
    grant <group> <channel_id>               组授权
    set-policy <cloud> --cidrs a,b --ports 1,2   云级 allowed 白名单
    rebuild <cloud>                          构建+保存签名配置(running server 会推)
    package <cloud> [--endpoint 1.2.3.4:443] [--tag v] [--out DIR] [--build]
                                             生成 agent 安装物料(一次性 token 只显示一次;
                                             镜像 tag 空 = 当前 agent 版本;--build 出源码
                                             自建物料,目标机 up -d --build)
`

func cmdServer(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, serverUsage)
		os.Exit(2)
	}
	var err error
	switch args[0] {
	case "init":
		err = serverInit(args[1:])
	case "run":
		err = serverRun(args[1:])
	case "pin":
		err = serverPin(args[1:])
	case "admin":
		err = serverAdmin(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "zz server: 未知子命令 %q\n\n", args[0])
		fmt.Fprint(os.Stderr, serverUsage)
		os.Exit(2)
	}
	return err
}

func serverConfigPath(fs *flag.FlagSet) *string {
	return fs.String("config", "/etc/zz/server.yaml", "server.yaml 路径")
}

func loadServerConfig(path string) (*ServerConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c ServerConfig
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = "0.0.0.0:7000"
	}
	if c.KeysDir == "" {
		c.KeysDir = "/etc/zz/keys"
	}
	if c.DataDir == "" {
		c.DataDir = "/var/lib/zz"
	}
	return &c, nil
}

func serverInit(args []string) error {
	fs := flag.NewFlagSet("server init", flag.ContinueOnError)
	cfgPath := serverConfigPath(fs)
	adminUser := fs.String("admin-user", "admin", "初始管理员用户名")
	adminPass := fs.String("admin-password", "", "初始密码(不传则生成并打印一次)")
	keysDir := fs.String("keys-dir", "/etc/zz/keys", "密钥目录(测试可指向临时目录)")
	dataDir := fs.String("data-dir", "/var/lib/zz", "数据目录(测试可指向临时目录)")
	listen := fs.String("listen", "0.0.0.0:7000", "客户端接入监听地址")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, err := os.Stat(*cfgPath); err == nil {
		return fmt.Errorf("server 配置已存在: %s", *cfgPath)
	}
	cfg := &ServerConfig{Listen: *listen, KeysDir: *keysDir, DataDir: *dataDir}
	cfg.Log.Level = "info"
	b, _ := yaml.Marshal(cfg)
	if err := os.WriteFile(*cfgPath, b, 0o600); err != nil {
		return err
	}
	sg, err := signer.Init(cfg.KeysDir)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	pw := *adminPass
	if pw == "" {
		tok, _, err := authn.NewToken()
		if err != nil {
			return err
		}
		pw = tok
	}
	hash, err := authn.HashPassword(pw)
	if err != nil {
		return err
	}
	if _, err := st.UpsertUser(ctx, *adminUser, hash); err != nil {
		return err
	}
	if uid, err := st.UserByName(ctx, *adminUser); err == nil && uid != nil {
		_ = st.SetAdmin(ctx, uid.ID, true)
	}
	fmt.Printf("已初始化: 配置 %s\n           密钥 %s\n           数据 %s\n", *cfgPath, cfg.KeysDir, cfg.DataDir)
	fmt.Printf("ZZ 隧道证书指纹(装到各 agent 的 zz.sha256):\n  %s\n", sg.TunnelPin().Colons())
	fmt.Printf("配置签名公钥(agent policy.yaml 的 zz.sign_pubkey):\n  %s\n", sg.ConfigPubHex())
	fmt.Printf("可选:在 %s 顶层补 client_cert_quota(每账号设备证书上限,默认 3)\n", *cfgPath)
	fmt.Printf("控制台默认未启用:在 %s 补 console 段,例如\n", *cfgPath)
	fmt.Print("  console:\n    listen: <内网 IP>:7001            # 空 = 不启控制台\n    client_addr: <内网 IP>:7000        # 员工端接入地址;留空 = 按访问控制台的主机名 + 网关端口推导\n    client_download_url: <安装包下载页> # 如 GitHub Release;留空 = 用控制台 /download\n")
	fmt.Printf("初始管理员: %s / %s(只显示这一次,请立即保存)\n", *adminUser, pw)
	return nil
}

// serverPin 打印 ZZ 隧道证书指纹。init 只在首次打印一次;之后证书就在
// keys_dir 里,随时可重算(指纹是公开值,不是密钥)。控制台没开、或想核对
// 客户端登录页/agent policy.yaml 的 zz.sha256 时用本命令。
func serverPin(args []string) error {
	fs := flag.NewFlagSet("server pin", flag.ContinueOnError)
	cfgPath := serverConfigPath(fs)
	keysDir := fs.String("keys-dir", "", "密钥目录(默认取配置里的 keys_dir)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadServerConfig(*cfgPath)
	if err != nil {
		return err
	}
	dir := cfg.KeysDir
	if *keysDir != "" {
		dir = *keysDir
	}
	crtPath := filepath.Join(dir, "tunnel.crt")
	b, err := os.ReadFile(crtPath)
	if err != nil {
		return fmt.Errorf("读取隧道证书失败(先运行 zz server init): %w", err)
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return fmt.Errorf("%s 不是 PEM 证书", crtPath)
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return err
	}
	pin := transport.Fingerprint(cert.Raw)
	fmt.Printf("ZZ 隧道证书指纹(客户端登录「指纹」字段 / agent policy.yaml 的 zz.sha256):\n%s\n%s\n", pin, pin.Colons())
	return nil
}

func serverRun(args []string) error {
	fs := flag.NewFlagSet("server run", flag.ContinueOnError)
	cfgPath := serverConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadServerConfig(*cfgPath)
	if err != nil {
		return err
	}
	logger, err := serverLogger(cfg)
	if err != nil {
		return err
	}
	sg, err := signer.Init(cfg.KeysDir)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	// 每日备份
	go func() {
		for {
			_ = st.Backup()
			time.Sleep(12 * time.Hour)
		}
	}()
	// package_dir 留空会让安装包写到进程 CWD(手工跑会污染仓库,
	// systemd 下 CWD=/ 直接失败):默认放数据目录下,须在 server.New 之前定好。
	if cfg.Console.PackageDir == "" {
		cfg.Console.PackageDir = filepath.Join(cfg.DataDir, "packages")
	}
	_ = os.MkdirAll(cfg.Console.PackageDir, 0o700)
	// 员工端安装包发布目录:发布流程把各平台包 + SHA256SUMS 放这里,
	// 控制台 /download 列出并下载。空 = 数据目录下 client-releases。
	if cfg.Console.ClientReleaseDir == "" {
		cfg.Console.ClientReleaseDir = filepath.Join(cfg.DataDir, "client-releases")
	}
	_ = os.MkdirAll(cfg.Console.ClientReleaseDir, 0o755)
	srv, err := server.New(server.Config{
		Listen:     cfg.Listen,
		TunnelCert: sg.TunnelCert,
		DeviceCA:   sg.CACert,
		Store:      st,
		Signer:     sg,
		Logger:     logger,
		StateDir:   cfg.DataDir,
		Notify:     notify.New(cfg.Notify.Webhook),
		Console: server.ConsoleConfig{
			Listen:            cfg.Console.Listen,
			PackageDir:        cfg.Console.PackageDir,
			ClientAddr:        cfg.Console.ClientAddr,
			ClientDownloadURL: cfg.Console.ClientDownloadURL,
			ClientReleaseDir:  cfg.Console.ClientReleaseDir,
		},
		AgentImage:  cfg.Console.AgentImage,
		AgentBuild:  cfg.Console.AgentBuild,
		AgentSource: cfg.Console.AgentSource,

		ClientCertQuota: cfg.ClientCertQuota,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger.Info("zz-server starting", "listen", cfg.Listen,
		"console", cfg.Console.Listen, "notify", cfg.Notify.Webhook != "")
	return srv.Run(ctx)
}

func serverLogger(cfg *ServerConfig) (*slog.Logger, error) {
	var level slog.Level
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Log.File == "" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts)), nil
	}
	f, err := os.OpenFile(cfg.Log.File, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return slog.New(slog.NewTextHandler(f, opts)), nil
}

func serverAdmin(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, serverUsage)
		os.Exit(2)
	}
	fs := flag.NewFlagSet("server admin", flag.ContinueOnError)
	cfgPath := serverConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadServerConfig(*cfgPath)
	if err != nil {
		return err
	}
	sg, err := signer.Init(cfg.KeysDir)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	// fs.Args() 已剥离 --config 等全局旗标;子命令自身旗标由
	// flagString/argAt 在 rest 里手工扫描,顺序不限。
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprint(os.Stderr, serverUsage)
		os.Exit(2)
	}
	cmd, rest := rest[0], rest[1:]

	switch cmd {
	case "add-user", "passwd":
		name := argAt(rest, 0)
		if name == "" {
			return fmt.Errorf("用法: zz server admin %s <name> [--password pw]", cmd)
		}
		pw := flagString(rest, "--password", "")
		if pw == "" {
			tok, _, err := authn.NewToken()
			if err != nil {
				return err
			}
			pw = tok
		}
		hash, err := authn.HashPassword(pw)
		if err != nil {
			return err
		}
		if _, err := st.UpsertUser(ctx, name, hash); err != nil {
			return err
		}
		fmt.Printf("用户 %s 已写入,密码(只显示一次): %s\n", name, pw)
	case "add-cloud":
		id, display := argAt(rest, 0), argAt(rest, 1)
		if id == "" || display == "" {
			return fmt.Errorf("用法: add-cloud <id> <display> [--cap cidrs]")
		}
		capStr := flagString(rest, "--cap", "")
		var capCIDRs []string
		for _, c := range strings.Split(capStr, ",") {
			if c = strings.TrimSpace(c); c != "" {
				if _, _, err := net.ParseCIDR(c); err != nil {
					return fmt.Errorf("cap 网段 %q 不是合法 CIDR(如 10.0.0.0/8)", c)
				}
				capCIDRs = append(capCIDRs, c)
			}
		}
		if err := st.UpsertCloud(ctx, id, display); err != nil {
			return err
		}
		if len(capCIDRs) > 0 {
			if err := st.SetCloudCap(ctx, id, capCIDRs); err != nil {
				return err
			}
		}
		fmt.Printf("云 %s(%s) 已登记 cap=%v\n", id, display, capCIDRs)
	case "del-cloud":
		id := argAt(rest, 0)
		if id == "" {
			return fmt.Errorf("用法: del-cloud <id>")
		}
		hadAgent, err := st.SoftDeleteCloud(ctx, id)
		if err != nil {
			return err
		}
		if hadAgent {
			fmt.Printf("云 %s 已清理(软删,标识永久占用);该云 agent 登记一并清理(运行中进程的隧道重启后停;控制台清理则立即停)\n", id)
		} else {
			fmt.Printf("云 %s 已清理(软删,标识永久占用)\n", id)
		}
	case "add-agent":
		cloud, name, endpoint, fp := argAt(rest, 0), argAt(rest, 1), argAt(rest, 2), argAt(rest, 3)
		if cloud == "" || name == "" || endpoint == "" || fp == "" {
			return fmt.Errorf("用法: add-agent <cloud> <name> <endpoint> <cert_fp>")
		}
		if _, _, err := net.SplitHostPort(endpoint); err != nil {
			return fmt.Errorf("endpoint 应为 host:port: %w", err)
		}
		pin, err := transport.ParsePin(fp)
		if err != nil {
			return err
		}
		if _, err := st.UpsertAgent(ctx, cloud, name, endpoint, string(pin)); err != nil {
			return err
		}
		fmt.Printf("agent %s(%s) 已登记,endpoint=%s\n", name, cloud, endpoint)
	case "add-channel":
		cloud, cid, name, proto, target := argAt(rest, 0), argAt(rest, 1), argAt(rest, 2), argAt(rest, 3), argAt(rest, 4)
		if cloud == "" || cid == "" || name == "" || proto == "" || target == "" {
			return fmt.Errorf("用法: add-channel <cloud> <channel_id> <name> <tcp|udp> <target> [--max n] [--idle s]")
		}
		if proto != "tcp" && proto != "udp" {
			return fmt.Errorf("proto 必须是 tcp 或 udp")
		}
		// 与控制台同规:channel_id 须 ch-<cloud>- 前缀,通道名须 <cloud>- 前缀
		if !strings.HasPrefix(cid, "ch-"+cloud+"-") {
			return fmt.Errorf("channel_id 须以 ch-%s- 开头(如 ch-%s-01)", cloud, cloud)
		}
		if !strings.HasPrefix(name, cloud+"-") {
			return fmt.Errorf("通道名须以 %s- 开头(如 %s-rds)", cloud, cloud)
		}
		maxS := flagInt(rest, "--max", 4)
		idle := flagInt(rest, "--idle", 1800)
		ch := &store.Channel{ChannelID: cid, CloudID: cloud, Name: name, Proto: proto,
			Target: target, MaxSessions: maxS, IdleTimeoutS: idle, Enabled: true}
		if err := st.UpsertChannel(ctx, ch); err != nil {
			return err
		}
		fmt.Printf("通道 %s(%s %s) 已登记\n", cid, proto, target)
	case "del-channel":
		cid := argAt(rest, 0)
		if err := st.SoftDeleteChannel(ctx, cid); err != nil {
			return err
		}
		fmt.Printf("通道 %s 已软删(名称永久占用)\n", cid)
	case "disable-channel", "enable-channel":
		cid := argAt(rest, 0)
		ch, err := st.GetChannel(ctx, cid)
		if err != nil {
			return err
		}
		if ch == nil {
			return fmt.Errorf("通道不存在: %s", cid)
		}
		ch.Enabled = cmd == "enable-channel"
		if err := st.UpsertChannel(ctx, ch); err != nil {
			return err
		}
		fmt.Printf("通道 %s enabled=%v\n", cid, ch.Enabled)
	case "add-group":
		name := argAt(rest, 0)
		if _, err := st.UpsertGroup(ctx, name); err != nil {
			return err
		}
		fmt.Printf("组 %s 已建\n", name)
	case "user-group":
		user, group := argAt(rest, 0), argAt(rest, 1)
		u, err := st.UserByName(ctx, user)
		if err != nil || u == nil {
			return fmt.Errorf("用户不存在: %s", user)
		}
		gid, err := st.UpsertGroup(ctx, group)
		if err != nil {
			return err
		}
		if err := st.AddUserToGroup(ctx, u.ID, gid); err != nil {
			return err
		}
		fmt.Printf("用户 %s 已入组 %s\n", user, group)
	case "grant":
		group, cid := argAt(rest, 0), argAt(rest, 1)
		gid, err := st.UpsertGroup(ctx, group)
		if err != nil {
			return err
		}
		ch, err := st.GetChannel(ctx, cid)
		if err != nil {
			return err
		}
		if ch == nil {
			return fmt.Errorf("通道不存在: %s", cid)
		}
		if err := st.Grant(ctx, gid, ch.ID); err != nil {
			return err
		}
		fmt.Printf("组 %s 已授权通道 %s\n", group, cid)
	case "set-policy":
		cloud := argAt(rest, 0)
		cidrs := strings.Split(flagString(rest, "--cidrs", ""), ",")
		var cidrList []string
		for _, c := range cidrs {
			c = strings.TrimSpace(c)
			if c != "" {
				cidrList = append(cidrList, c)
			}
		}
		var ports []uint16
		for _, p := range strings.Split(flagString(rest, "--ports", ""), ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil {
				return fmt.Errorf("端口 %q: %w", p, err)
			}
			ports = append(ports, uint16(n))
		}
		if err := st.SetCloudPolicy(ctx, cloud, store.CloudPolicy{AllowedCIDRs: cidrList, AllowedPorts: ports}); err != nil {
			return err
		}
		fmt.Printf("云 %s allowed 白名单已写(cidrs=%d ports=%d)\n", cloud, len(cidrList), len(ports))
	case "rebuild":
		cloud := argAt(rest, 0)
		version, err := server.BuildConfig(ctx, st, sg, cloud)
		if err != nil {
			return err
		}
		fmt.Printf("云 %s 配置版本 %d 已构建(running server 将在下次推送/重连时下发)\n", cloud, version)
	case "package":
		cloud := argAt(rest, 0)
		tag := flagString(rest, "--tag", "")
		out := flagString(rest, "--out", "")
		endpoint := flagString(rest, "--endpoint", "")
		build := flagBool(rest, "--build", cfg.Console.AgentBuild)
		if out == "" {
			out = cfg.DataDir + "/packages/" + time.Now().Format("20060102-150405") + "-" + cloud
		}
		if tag == "" {
			tag = buildinfo.Version
		}
		var sourceTar []byte
		if build {
			sourceTar, _, err = signer.LoadAgentSource(cfg.Console.AgentSource)
			if err != nil {
				return fmt.Errorf("源码自建物料需要 agent 源码归档(先 make agent-src): %w", err)
			}
		}
		// cap 取自云登记表(ListClouds),预填进物料 cap.yaml
		var capCIDRs []string
		account := ""
		clouds, _ := st.ListClouds(ctx)
		for i := range clouds {
			if clouds[i].ID == cloud {
				capCIDRs = clouds[i].CapCIDRs
				account = clouds[i].Account
				break
			}
		}
		if endpoint == "" {
			agents, _ := st.ListAgents(ctx)
			for _, a := range agents {
				if a.CloudID == cloud && a.Endpoint != "" && a.Endpoint != "0.0.0.0:0" {
					endpoint = a.Endpoint
				}
			}
		}
		if endpoint == "" {
			return fmt.Errorf("缺少 --endpoint:agent 的公网 IP:端口(如 --endpoint 1.2.3.4:443)")
		}
		host, portStr, e := net.SplitHostPort(endpoint)
		if e != nil || host == "" {
			return fmt.Errorf("--endpoint 格式应为 公网IP:端口: %q", endpoint)
		}
		listenPort, e := strconv.ParseUint(portStr, 10, 16)
		if e != nil || listenPort == 0 {
			return fmt.Errorf("--endpoint 端口应为 1-65535: %q", endpoint)
		}
		// 同一云重新出物料即作废旧一次性链接,并删除旧归档(私钥随包销毁)。
		if olds, e := st.DeletePackagesForCloud(ctx, cloud); e == nil {
			for _, p := range olds {
				_ = os.Remove(p)
			}
		}
		pkg, err := sg.BuildAgentPackage(out, signer.AgentPackageOptions{
			CloudID:    cloud,
			CapCIDRs:   capCIDRs,
			Image:      cfg.Console.AgentImage,
			Tag:        tag,
			SourceTar:  sourceTar,
			ListenPort: uint16(listenPort),
		})
		if err != nil {
			return err
		}
		token, tokenHash, err := authn.NewToken()
		if err != nil {
			return err
		}
		agentID, err := st.UpsertAgent(ctx, cloud, "zz-"+cloud+"-01", endpoint, string(pkg.AgentCertFP))
		if err != nil {
			return err
		}
		_ = st.SetCloudMeta(ctx, cloud, account, endpoint)
		if err := st.SavePackage(ctx, agentID, tokenHash, pkg.ArchivePath, pkg.ManifestSHA, time.Now().Add(24*time.Hour).Unix()); err != nil {
			return err
		}
		modeText := "镜像 " + pkg.ImageRef
		if pkg.Mode == "source" {
			modeText = "源码自建(目标机 docker compose up -d --build;本地镜像 " + pkg.ImageRef + ")"
		}
		fmt.Printf("安装物料: %s\n形态: %s\nagent_id: %s\nagent 证书指纹:\n  %s\n一次性下载 token(只显示一次,24h 内有效):\n  %s\n",
			pkg.ArchivePath, modeText, pkg.AgentID, pkg.AgentCertFP.Colons(), token)
		fmt.Println("注意: 运行中的 server 不会自动加载本命令修改的 endpoint/指纹;请重启 server,或改用控制台出物料。")
	default:
		fmt.Fprintf(os.Stderr, "zz server admin: 未知子命令 %q\n\n", cmd)
		fmt.Fprint(os.Stderr, serverUsage)
		os.Exit(2)
	}
	return nil
}

func argAt(args []string, i int) string {
	var positional []string
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			continue
		}
		positional = append(positional, a)
	}
	if i < len(positional) {
		return positional[i]
	}
	return ""
}

func flagString(args []string, name, def string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, name+"=") {
			return strings.TrimPrefix(a, name+"=")
		}
	}
	return def
}

func flagBool(args []string, name string, def bool) bool {
	for i, a := range args {
		if a == name {
			// --build=false 形式
			if i+1 < len(args) && (args[i+1] == "false" || args[i+1] == "0") {
				return false
			}
			return true
		}
		if strings.HasPrefix(a, name+"=") {
			v := strings.TrimPrefix(a, name+"=")
			return v != "false" && v != "0"
		}
	}
	return def
}

func flagInt(args []string, name string, def int) int {
	s := flagString(args, name, "")
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
