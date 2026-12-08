# ZZ 服务端部署指南

> 适用：办公室 KVM 上的 ZZ 服务端（`cmd/zz`，服务端构建，非 agent / 非 client），部署形态 = docker compose。
> 仓库：本指南基于 commit `cd97b04`（2026-11-25）。权威设计文档见 `PROJECT.md`。

## 1. 架构与端口

```
员工电脑(zz-gui) ──┐
                   ├─→ ZZ 服务端 :7000（客户端接入网关，UDP QUIC + TCP TLS 双栈同端口）
                   │      │  每云一条出站隧道（QUIC 优先，TCP 回退）
                   │      ↓
                  各云 zz agent :443（默认端口;监听口 = endpoint 端口;agent 不出站，ZZ 主动连入）
管理员浏览器 ────→ ZZ 服务端 :7001（Web 控制台，仅办公室内网可达）
```

- **:7000 客户端接入**：办公室 KVM 公网/内网口。安全组入方向只需放行各云 agent 出口 IP 的 `UDP:<端口> + TCP:<端口>`（默认 443；端口与出物料时的 endpoint 一致，ZZ 与 agent 同端口双栈）。
- **:7001 控制台**：只绑内网（建议 `127.0.0.1:7001` + SSH 隧道，或内网 IP + 反向代理加 TLS）。空值 = 不启动控制台。
- **一云一 agent，不做 HA**；agent 崩了该云中断，接受此代价。

## 2. 构建镜像

```bash
# 在线机（可拉 golang / alpine 基础镜像）
docker compose -f deploy/compose.server.yaml build

# 离线机（Docker Hub 不可达）：先在开发机交叉编译，再本地构建
make docker-local-bin DOCKER_GOARCH=amd64    # → dist/docker/{zz,zz-agent,zzselftest,zz-testbackend}
ZZ_DOCKERFILE=Dockerfile.local docker compose -f deploy/compose.server.yaml build
```

- 镜像 `zz-server:local` 含签名/存储/控制台能力（服务端构建，不带 `-tags agent`），且**已带 `/usr/local/bin/zz-agent`**（控制台出包用）。
- 交叉编译不需要 CGO；compose 文件为 `deploy/compose.server.yaml`（build context = 仓库根）。
- 需要裸二进制时仍可用 `make build-server`（`dist/zz-<version>-linux-amd64` + `.sha256`）。

## 3. 首次初始化

```bash
sudo mkdir -p /etc/zz /var/lib/zz /etc/zz/keys /var/log/zz
sudo docker compose -f deploy/compose.server.yaml run --rm zz-server \
    server init \
    --config /etc/zz/server.yaml \
    --keys-dir /etc/zz/keys \
    --data-dir /var/lib/zz \
    --listen 0.0.0.0:7000 \
    --admin-user admin \
    --admin-password '<强密码>'
```

（compose 已把宿主 `/etc/zz`、`/var/lib/zz` 挂进容器，init 产物直接落宿主目录。）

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
client_cert_quota: 3           # 每账号设备证书上限(win/mac GUI + Linux CLI);空/0 = 默认 3
log:
    level: info
    file: /var/log/zz/server.log
console:
    listen: 127.0.0.1:7001     # 空 = 不启动控制台
    package_dir: /var/lib/zz/packages   # 建议显式填绝对路径
    client_addr: 10.0.0.8:7000 # 员工端接入地址(写进接入配置);留空 = 按访问控制台的主机名 + 网关端口推导
    client_download_url: https://github.com/<owner>/<repo>/releases/latest  # 员工端安装包下载页;空 = 控制台 /download
    client_release_dir: /var/lib/zz/client-releases  # 控制台托管的安装包目录;空 = <data_dir>/client-releases
    agent_image: registry.example/zz/zz-agent  # agent 镜像仓库;写进物料 compose.yaml;空 = registry.example 占位
    agent_build: false         # true = 出源码自建物料(Dockerfile + src/,无需镜像仓库)
    agent_source: ""           # 源码归档路径;空 = /usr/share/zz/agent-src.tgz 或可执行文件同目录
notify:
    webhook: ""                # 企业微信机器人 webhook（告警外推）
```

**常见坑（实测踩过）：**

- `init` 生成的 yaml **默认没有 `console` 段**，直接 `run` 控制台不会启动，必须手工补 `console.listen`（init 结束时会把该段的示例打印出来）；
- `console.package_dir` 为空时安装物料曾写到**进程工作目录**（实测污染当前目录）——**已修复**：留空默认 `<data_dir>/packages`；仍建议显式配置；
- `console.agent_image` 是 agent 镜像仓库地址（如 `registry.example/zz/zz-agent`），写进安装物料的 `compose.yaml` 与 agent 页展示；留空 = `registry.example` 占位。镜像先 `make build-agent-image VERSION=<tag> && make push-agent-image` 发布；
- 私有 registry 不可达时开 `console.agent_build: true`：物料额外带 `Dockerfile`/`.dockerignore`/`src/`（`make agent-src` 生成的源码子集，`build-server` 已自动生成；容器镜像内置 `/usr/share/zz/agent-src.tgz`），目标机 `docker compose up -d --build` 现场构建。归档不在约定位置时用 `console.agent_source` 指定；首次构建需能拉 golang/alpine 基础镜像（`build.args` 可覆盖）；
- `listen` 默认 `0.0.0.0:7000`，7000 端口在部分网络环境可能被占（无关紧要，但测试机上注意）。
- 控制台「用户 → 编辑 → 下载接入配置」里的**服务器地址**取自 `console.client_addr`；留空时按"访问控制台的主机名 + 网关端口"推导（从 `192.168.5.40:7001` 打开 → `192.168.5.40:7000`）。控制台与网关不同机、或控制台挂在反代/域名后时必须显式配置，否则员工拿到的是控制台地址。安装包下载地址取 `console.client_download_url`，留空才回落到控制台 `/download`。
- `client_cert_quota`（顶层，默认 3）是每账号设备证书上限：超出后 enroll 返回 E1004（文案带实际值），换机需管理员先吊销旧证书；控制台下载页与接入配置说明里的数字随该配置动态生成。

## 5. docker compose 部署

```bash
docker compose -f deploy/compose.server.yaml up -d
docker compose -f deploy/compose.server.yaml ps
docker compose -f deploy/compose.server.yaml logs -f zz-server
```

`deploy/compose.server.yaml` 要点：`network_mode: host`（直通宿主 7000 tcp+udp 与 7001，免 NAT/端口映射）、挂载 `/etc/zz`、`/var/lib/zz`、`/var/log/zz`、`restart: unless-stopped`、`command: server run --config /etc/zz/server.yaml`。升级 = 重新 `build` 后 `up -d --build`（compose 先停旧容器再启新）。

## 6. 首登与开通一朵云（控制台流程）

1. 浏览器打开 `http://<内网IP>:7001`，admin 登录；失败 5 次锁 10 分钟，限速按用户名隔离，15 分钟无操作自动退出。
2. 「云登记」登记第一朵云：标识（小写字母开头、2-8 位字母数字，如 `clouda`）+ 显示名 + **cap 网段**（本云 VPC 网段上限，如 `10.0.0.0/16`，可逗号分隔多个）+ 阿里云账号（可选）+ agent 公网 endpoint（可选，出包时补）。
3. 「云登记 → 该云 agent 页」生成安装物料(镜像分发)：填镜像 tag（默认 = 当前 agent 版本）、endpoint（公网 `IP:端口`，agent 监听同一端口，常用 443）、接收人。物料解压即 compose 项目，共 6 件：`zz-agent-<云>/{compose.yaml, manifest.json, etc/zz/{certs/agent.crt, certs/agent.key, policy.yaml, cap.yaml}}`，不含二进制与 install.sh——compose.yaml 写死完整镜像引用 `<registry>/zz-agent:<tag>`；**物料不含 allowed 白名单**：初始白名单在向导步3 落库、后续在「白名单」tab（唯一编辑处）维护，agent 上线后由 ZZ 推送签名配置下发，出物料不改 policy；**下载链接一次性、24h 有效、用后即焚**，重新出物料会立即作废旧链接、删旧归档（私钥随包销毁）。
4. 把物料送到云上 ECS 并手动装机（三段命令，agent 页生成后直接展示）：管理机 `curl -fL <链接> -o zz-agent-a.tar.gz && scp … root@A_IP:/opt/`；目标机 `tar xzf /opt/zz-agent-a.tar.gz -C /opt/ && cd /opt/zz-agent-a && docker compose up -d`；验证 `docker compose ps && docker compose logs -f zz-agent`（容器 running = 入口 selfcheck 全绿）。cap 已由登记表预填进物料 `etc/zz/cap.yaml`；目标机首次需 `docker login <registry>`、安全组放行 endpoint 端口（默认 443）/tcp+udp。
5. agent 上线由 ZZ 每 15s 拨号命中自动变「已连接」，**不需要人点确认**；控制台看到隧道状态从 pending → online。重装/换物料在运行期即可生效（服务端会读取新 endpoint/指纹重新拨号），无需重启 server。
6. 建通道（名称须 `<云>-` 前缀；channel_id 留空自动分配 `ch-<云>-NN`）、建用户组、授权、`rebuild + 推送` 下发签名配置。

## 7. 日常运维

- **备份**：服务端每 12h 自动 `Backup()`（SQLite `VACUUM INTO` 到 data_dir）；`deploy/backup.sh` 可挂 cron 做异地备份。
- **日志**：容器部署建议 `log.file` 留空走 stdout（`docker compose -f deploy/compose.server.yaml logs -f zz-server`）；审计（谁改了什么）在控制台「操作留痕」，连接记录在「连接日志」。
- **升级**：重新构建镜像 → `docker compose -f deploy/compose.server.yaml up -d --build`。SQLite 数据兼容；先备份再升级。
- **改 cap 网段**：cap 只能在物料/装机时写进 `etc/zz/cap.yaml`，超 cap 的目标机器上机改（编辑 `etc/zz/cap.yaml` 或 `docker compose exec zz-agent zz-agent agent cap set …` 后 `docker compose restart`；allowed ⊆ cap 由 ZZ 侧强制）。
- **agent 升级**：管理机 `make build-agent-image VERSION=<新> && make push-agent-image` → agent 页换 tag 出新物料 → 目标机覆盖解压 + `docker compose pull && docker compose up -d`（滚动替换，挑低峰；上机改过 cap 先备份 `etc/zz/cap.yaml`）。
- **CLI 备用通道**：`zz server admin -config /etc/zz/server.yaml <子命令>`（`add-cloud / add-agent / add-channel / add-group / add-user / user-group / grant / set-policy / rebuild / package` 等）。
  ⚠ flag 必须放在子命令**前面**；已知易用性问题：子命令把 `-h` 当位置参数（`add-group -h` 会真建一个叫 `-h` 的组），且无 `del-group/del-user/del-cloud`，误建只能改库——能走控制台就别走 CLI。

## 8. 验证清单

- [ ] `docker compose -f deploy/compose.server.yaml ps` 显示 running，`:7000`（UDP+TCP）与 `:7001` 监听
- [ ] 浏览器打开控制台登录成功，首页「接入信息」卡显示隧道证书指纹与签名公钥（与 init 输出一致）
- [ ] 云登记 → 生成安装物料 → 下载得到 tar.gz（解压出 `zz-agent-<云>/` compose 项目）→ 链接二次访问 404（用后即焚生效）；目标机手动 `docker compose up -d` 后 15s 内自动上线
- [ ] agent 容器入口自检全绿（容器保持 running；日志 `docker compose logs zz-agent`）；总览隧道状态 online、配置版本 ACK
- [ ] 通道 rebuild 后，通道详情「期望版本 vs 实际版本」一致
- [ ] `scripts/selftest.sh`（如需端到端自测，另配 `scripts/zzselftest / zzecho` 模拟三端）

## 9. 安全口径（四层防护）

1. 云侧安全组**入方向**：仅放 ZZ 出口 IP 的 endpoint 端口 `UDP + TCP`（默认 443；监听口与 endpoint 一致）；
2. QUIC 隧道证书指纹固定（TunnelPin，装机写死）；
3. agent 侧白名单 = allowed（ZZ 签名下发，每次连接推送，**allowed ⊆ cap**）；
4. 云侧安全组**出方向**：按 `allowed_cidrs:ports` 逐条收紧（控制台「一键提升白名单」后，仍须在安全组出方向补放行——界面与审计均会提示）。

控制台会话 12h TTL，cookie `zzsess`（HttpOnly + SameSite=Strict）；登录失败 5 次锁 15 分钟。

## 10. 客户端自更新发布

- 发布流水线（`.github/workflows/build.yml` 的 release job）在 Release 里除安装包外还生成
  `latest.json`：含 `version`、`notes`、以及 `platforms` 下每个 `goos/goarch` 的
  `{name,sha256,size,kind}`。
  macOS 现按架构分别构建：Apple Silicon 与 Intel 各出一个包（文件名带 `-arm64` / `-amd64`），
  清单用精确平台键 `darwin/arm64`、`darwin/amd64`，避免 Intel 机器拿到 arm64 包。
  Linux 键 `linux/amd64`、`linux/arm64` 指向 **zz-client**（无头 CLI）的 deb 包（`cli-linux`
  job 交叉编译 + 打包，kind 为 deb，RPM 同名键下不发——清单一平台一键）；GUI 桌面包与 CLI 包
  共用同一发布流程与 `SHA256SUMS`。
- 服务端把 `<client_release_dir>`（默认 `DataDir/client-releases`，可配 `client_release_dir`）
  作为公开只读目录对外提供：`GET /updates/latest.json`、`GET /updates/file/<name>`（无需登录）。
- 部署时把 Release 里的安装包与 `latest.json` 一起放到该目录；员工端按清单里的 sha256 校验后
  再调用系统安装器。
- 在 GitHub 仓库变量 `ZZ_UPDATE_URL` 填控制台对外基址，构建安装包时经 `-X` 编入
  `defaultUpdateURL`，员工端开箱即用；否则用户需在设置里手填 `update_url`。
- 只把安装包发布到 GitHub Release 也可以：安装说明里的下载地址由 `console.client_download_url`
  指定（如 `https://github.com/<owner>/<repo>/releases/latest`）；留空才用控制台 `/download`。
- 也可直接让客户端从 GitHub Release 取更新：在 `client.yaml` 配 `update_github_repo: <owner>/<repo>`
  （公开仓库），或打包时用 `-X zz/internal/clientconfig.DefaultUpdateGitHubRepo=<owner>/<repo>` 预置
  （`make build-gui ZZ_DEFAULT_UPDATE_GITHUB_REPO=<owner>/<repo>`）。它优先于 `update_url`，
  仅取最新正式版；要求该 Release 已含 `latest.json` 与各平台安装包。
