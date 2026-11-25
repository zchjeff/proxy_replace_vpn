# ZZ 服务端部署指南

> 适用：办公室 KVM 上的 ZZ 服务端（`cmd/zz`，服务端构建，非 agent / 非 client）。
> 仓库：本指南基于 commit `cd97b04`（2026-11-25）。权威设计文档见 `PROJECT.md`。

## 1. 架构与端口

```
员工电脑(zz-gui) ──┐
                   ├─→ ZZ 服务端 :7000（客户端接入网关，UDP QUIC + TCP TLS 双栈同端口）
                   │      │  每云一条出站隧道（QUIC 优先，TCP 回退）
                   │      ↓
                  各云 zz agent :443（agent 不出站，ZZ 主动连入）
管理员浏览器 ────→ ZZ 服务端 :7001（Web 控制台，仅办公室内网可达）
```

- **:7000 客户端接入**：办公室 KVM 公网/内网口。安全组入方向只需放行各云 agent 出口 IP 的 `UDP:443 + TCP:443`（ZZ 与 agent 同端口双栈）。
- **:7001 控制台**：只绑内网（建议 `127.0.0.1:7001` + SSH 隧道，或内网 IP + 反向代理加 TLS）。空值 = 不启动控制台。
- **一云一 agent，不做 HA**；agent 崩了该云中断，接受此代价。

## 2. 构建

```bash
make build-server        # GOOS=linux GOARCH=amd64 → dist/zz-<version>-linux-amd64 (+ .sha256)
```

- 产物含签名/存储/控制台能力（`build-server` 不带 `-tags agent`）。
- 交叉编译不需要 CGO；本机验证可 `go build -o zz ./cmd/zz`（本报告测试即用此法，go1.27.4）。
- 传输后校验：`sha256sum -c dist/zz-*-linux-amd64.sha256`。

## 3. 首次初始化

```bash
sudo mkdir -p /etc/zz /var/lib/zz /etc/zz/keys
sudo ./zz-<ver>-linux-amd64 server init \
    --config /etc/zz/server.yaml \
    --keys-dir /etc/zz/keys \
    --data-dir /var/lib/zz \
    --listen 0.0.0.0:7000 \
    --admin-user admin \
    --admin-password '<强密码>'
```

init 做四件事，**输出只此一次，立即抄存进密码管理器**：

1. 生成 signer 密钥对（`/etc/zz/keys/`，权限 0600，用于配置签名与隧道证书）；
2. 建 admin 用户；
3. 打印 **ZZ 隧道证书指纹（TunnelPin）**——agent 侧 `policy.yaml` 的 `zz.sha256`；
4. 打印 **配置签名公钥（ConfigPubHex）** + 初始密码（若用 `--admin-password` 则为该值）。

## 4. 配置文件 `/etc/zz/server.yaml`

```yaml
listen: 0.0.0.0:7000          # 客户端接入网关
keys_dir: /etc/zz/keys         # init 生成的密钥
data_dir: /var/lib/zz          # SQLite 数据库与备份
log:
    level: info
    file: /var/log/zz/server.log
console:
    listen: 127.0.0.1:7001     # 空 = 不启动控制台
    package_dir: /var/lib/zz/packages   # 建议显式填绝对路径
    agent_binary: /usr/local/bin/zz-agent  # 出包时打进安装包;空 = 找 zz 同目录/ PATH
notify:
    webhook: ""                # 企业微信机器人 webhook（告警外推）
```

**四个坑（实测踩过）：**

- `init` 生成的 yaml **默认没有 `console` 段**，直接 `run` 控制台不会启动，必须手工补 `console.listen`；
- `console.package_dir` 为空时安装包曾写到**进程工作目录**（实测污染当前目录）——**已修复**：留空默认 `<data_dir>/packages`；仍建议显式配置；
- `console.agent_binary` 为空时按「zz 同目录的 zz-agent → PATH → ./zz-agent」查找；生产环境请把 `zz-agent` 一并放到 `/usr/local/bin/zz-agent` 或显式配置该项，否则生成安装包会报“找不到 zz-agent”；
- `listen` 默认 `0.0.0.0:7000`，7000 端口在部分网络环境可能被占（无关紧要，但测试机上注意）。

## 5. systemd 部署

```bash
sudo cp dist/zz-<ver>-linux-amd64 /usr/local/bin/zz && sudo chmod 0755 /usr/local/bin/zz
sudo cp deploy/zz-server.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now zz-server
systemctl status zz-server && journalctl -u zz-server -f
```

`deploy/zz-server.service` 要点：`ExecStart=/usr/local/bin/zz server run --config /etc/zz/server.yaml`，`ReadWritePaths=/var/lib/zz`（**只放行数据目录**，勿给 `/`），`Restart=on-failure`。

## 6. 首登与开通一朵云（控制台流程）

1. 浏览器打开 `http://<内网IP>:7001`，admin 登录。**首次登录强制绑定 TOTP**（未绑定只能停留在绑定页）；失败 5 次锁 10 分钟，限速按用户名隔离，15 分钟无操作自动退出。
2. 「云登记」登记第一朵云：标识（小写字母开头、2-8 位字母数字，如 `clouda`）+ 显示名 + **cap 网段**（本云 VPC 网段上限，如 `10.0.0.0/16`，可逗号分隔多个）+ 阿里云账号（可选）+ agent 公网 endpoint（可选，出包时补）。
3. 「云登记 → 该云」生成 agent 安装包：填 endpoint（公网 `IP:443`）、初始 allowed CIDR/端口、agent 名称与监听地址（默认 `agent-<云>` / `0.0.0.0:443`）。包内 8 件：`zz-agent / agent.crt / agent.key / cap.yaml / install.sh / manifest.json / policy.yaml / zz-agent.service`。install.sh 会用 manifest 里的 `binary_sha256` 校验二进制，并打印 `agent_id` 与证书指纹；**下载链接一次性、24h 有效、用后即焚**，重新出包会立即作废旧链接、删旧归档（私钥随包销毁）。
4. 把包安全送到云上 ECS，`sudo ./install.sh` 即可；cap 已由登记表预填，不再需要手工 `zz agent cap set`。安装脚本幂等，会保留已有的 `cap.yaml` 和（指纹未变的）`policy.yaml`。
5. 也可以走「agent 页面 → SSH 远程安装」：填 SSH 主机/端口/用户 + 密码或私钥（只用于本次请求，不落库、不写日志），提交时需 TOTP；控制台会生成该云专属安装包、上传、解压并执行 install.sh，然后校验 systemd 状态。装完后可立即关闭 22 端口——数据面只走 443，由 ZZ 主动拨入。建议填写 SSH 主机指纹（`SHA256:…`）防中间人；留空则首次信任并在结果里显示实际指纹。
5. agent 上线由 ZZ 每 15s 探测命中自动变「已连接」，**不需要人点确认**；控制台看到隧道状态从 pending → online。重装/换包在运行期即可生效（服务端会读取新 endpoint/指纹重新拨号），无需重启 server。
6. 建通道（名称须 `<云>-` 前缀；channel_id 留空自动分配 `ch-<云>-NN`）、建用户组、授权、`rebuild + 推送` 下发签名配置。

## 7. 日常运维

- **备份**：服务端每 12h 自动 `Backup()`（SQLite `VACUUM INTO` 到 data_dir）；`deploy/backup.sh` 可挂 cron 做异地备份。
- **日志**：`log.file` 留空则打 stdout（journalctl 接管）；审计（谁改了什么）在控制台「操作留痕」，连接记录在「连接日志」。
- **升级**：替换 `/usr/local/bin/zz` → `systemctl restart zz-server`。SQLite 数据兼容；先备份再升级。
- **改 cap 网段**：cap 只能在装机时写进包内 `cap.yaml`，超 cap 的目标机器上机改（allowed ⊆ cap 由 ZZ 侧强制）。
- **CLI 备用通道**：`zz server admin -config /etc/zz/server.yaml <子命令>`（`add-cloud / add-agent / add-channel / add-group / add-user / user-group / grant / set-policy / rebuild / package` 等）。
  ⚠ flag 必须放在子命令**前面**；已知易用性问题：子命令把 `-h` 当位置参数（`add-group -h` 会真建一个叫 `-h` 的组），且无 `del-group/del-user/del-cloud`，误建只能改库——能走控制台就别走 CLI。

## 8. 验证清单

- [ ] `systemctl status zz-server` active，`:7000`（UDP+TCP）与 `:7001` 监听
- [ ] 浏览器打开控制台登录成功，首页「接入信息」卡显示隧道证书指纹与签名公钥（与 init 输出一致）
- [ ] 云登记 → 生成安装包 → 下载得到 tar.gz（8 个文件）→ 链接二次访问 404（用后即焚生效）；SSH 远程安装成功后 22 可关闭
- [ ] agent 装机自检 `zz agent selfcheck` 全绿；总览隧道状态 online、配置版本 ACK
- [ ] 通道 rebuild 后，通道详情「期望版本 vs 实际版本」一致
- [ ] `scripts/selftest.sh`（如需端到端自测，另配 `scripts/zzselftest / zzecho` 模拟三端）

## 9. 安全口径（四层防护）

1. 云侧安全组**入方向**：仅放 ZZ 出口 IP 的 `UDP:443 + TCP:443`；
2. QUIC 隧道证书指纹固定（TunnelPin，装机写死）；
3. agent 侧白名单 = allowed（ZZ 签名下发，每次连接推送，**allowed ⊆ cap**）；
4. 云侧安全组**出方向**：按 `allowed_cidrs:ports` 逐条收紧（控制台「一键提升白名单」后，仍须在安全组出方向补放行——界面与审计均会提示）。

控制台会话 12h TTL，cookie `zzsess`（HttpOnly + SameSite=Strict）；登录失败 5 次锁 15 分钟。
