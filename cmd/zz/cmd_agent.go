//go:build !client

package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"zz/internal/agent"
	"zz/internal/buildinfo"
	"zz/internal/config"
	"zz/internal/policy"
)

const agentUsage = `用法: zz agent <子命令> [参数]

子命令:
  run                 前台运行 agent
  selfcheck           停机体检(策略/证书/cap/状态目录/端口)
  show-config         显示当前生效配置(验签后)
  show-cap            显示本地 cap
  cap set <cidrs,...> 修改本地 cap(逗号分隔 CIDR 列表)
`

func cmdAgent(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, agentUsage)
		os.Exit(2)
	}
	var err error
	switch args[0] {
	case "run":
		err = agentRun(args[1:])
	case "selfcheck":
		err = agentSelfcheck(args[1:])
	case "show-config":
		err = agentShowConfig(args[1:])
	case "show-cap":
		err = agentShowCap(args[1:])
	case "cap":
		if len(args) >= 2 && args[1] == "set" {
			err = agentCapSet(args[2:])
		} else {
			fmt.Fprintln(os.Stderr, "用法: zz agent cap set <cidr,cidr,...> [--config path]")
			os.Exit(2)
		}
	default:
		fmt.Fprintf(os.Stderr, "zz agent: 未知子命令 %q\n\n", args[0])
		fmt.Fprint(os.Stderr, agentUsage)
		os.Exit(2)
	}
	return err
}

func agentConfigPath(fs *flag.FlagSet) *string {
	return fs.String("config", "/etc/zz/policy.yaml", "policy.yaml 路径")
}

func agentRun(args []string) error {
	fs := flag.NewFlagSet("agent run", flag.ContinueOnError)
	cfgPath := agentConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := agent.LoadPolicy(*cfgPath)
	if err != nil {
		return err
	}
	logger, err := setupLogger(cfg)
	if err != nil {
		return err
	}
	logger.Info("zz-agent starting", "version", buildinfo.Version, "config", *cfgPath)

	a, err := agent.New(cfg, logger)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return a.Run(ctx)
}

func setupLogger(cfg *agent.Policy) (*slog.Logger, error) {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Log.File == "" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts)), nil
	}
	f, err := os.OpenFile(cfg.Log.File, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("agent: open log file: %w", err)
	}
	return slog.New(slog.NewTextHandler(f, opts)), nil
}

func agentSelfcheck(args []string) error {
	fs := flag.NewFlagSet("agent selfcheck", flag.ContinueOnError)
	cfgPath := agentConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := agent.LoadPolicy(*cfgPath)
	if err != nil {
		return err
	}
	results, err := agent.SelfCheck(cfg, *cfgPath)
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	for _, r := range results {
		mark := "✓"
		if !r.OK {
			mark = "✗"
		}
		fmt.Fprintf(w, "%s %-14s %s\n", mark, r.Name, r.Detail)
	}
	w.Flush()
	return err
}

func agentShowConfig(args []string) error {
	fs := flag.NewFlagSet("agent show-config", flag.ContinueOnError)
	cfgPath := agentConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := agent.LoadPolicy(*cfgPath)
	if err != nil {
		return err
	}
	store := config.NewStore(cfg.State.Dir)
	blob, sig, version, err := store.LoadLatest()
	if err == config.ErrNoConfig {
		fmt.Println("尚无已生效配置(等待首个验签下发)")
		return nil
	}
	if err != nil {
		return err
	}
	if version == 0 {
		version = 1
	}
	signPub, err := cfg.SignPub()
	if err != nil {
		return err
	}
	capSet, err := cfg.LoadCapSet()
	if err != nil {
		return err
	}
	pkg, err := config.VerifyBlob(blob, sig, signPub, version-1, capSet)
	if err != nil {
		return fmt.Errorf("磁盘上的配置验签失败: %w", err)
	}
	fmt.Printf("版本 %d  sha256 %s\n", pkg.Version, config.SumHex(blob))
	fmt.Printf("云 %s  签发 %s\n", pkg.Cloud, pkg.IssuedAt.Format("2006-01-02 15:04:05"))
	fmt.Println("通道:")
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	for _, ch := range pkg.Channels {
		fmt.Fprintf(w, "  %-16s %-4s %s\n", ch.ChannelID, ch.Proto, ch.Target)
	}
	w.Flush()
	fmt.Printf("allowed_cidrs:  %s\n", strings.Join(pkg.AllowedCIDRs, ", "))
	fmt.Printf("allowed_ports:  %v\n", pkg.AllowedPorts)
	fmt.Printf("签名: %s\n", hex.EncodeToString(sig))
	return nil
}

func agentShowCap(args []string) error {
	fs := flag.NewFlagSet("agent show-cap", flag.ContinueOnError)
	cfgPath := agentConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := agent.LoadPolicy(*cfgPath)
	if err != nil {
		return err
	}
	set, err := policy.LoadCap(cfg.CapPath())
	if err != nil {
		return err
	}
	fmt.Printf("cap 文件: %s\n", cfg.CapPath())
	for _, c := range set.CIDRs() {
		fmt.Printf("  %s\n", c)
	}
	return nil
}

func agentCapSet(args []string) error {
	fs := flag.NewFlagSet("agent cap set", flag.ContinueOnError)
	cfgPath := agentConfigPath(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("用法: zz agent cap set <cidr,cidr,...>")
	}
	cfg, err := agent.LoadPolicy(*cfgPath)
	if err != nil {
		return err
	}
	cidrs := strings.Split(fs.Arg(0), ",")
	for i := range cidrs {
		cidrs[i] = strings.TrimSpace(cidrs[i])
	}
	if _, err := policy.New(cidrs, nil); err != nil {
		return err
	}
	if err := policy.WriteCap(cfg.CapPath(), cidrs); err != nil {
		return err
	}
	fmt.Printf("已写入 %s(0600):\n", cfg.CapPath())
	for _, c := range cidrs {
		fmt.Printf("  %s\n", c)
	}
	return nil
}
