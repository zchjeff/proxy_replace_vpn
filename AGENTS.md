# AGENTS.md

ZZ 内网服务安全接入平台:员工客户端本机端口 → QUIC/TCP 隧道 → ZZ 服务端 → 各云 zz agent → 云内后端。Go 单模块单仓(`module zz`),一套源码三种角色,靠构建 tag 区分。

权威文档(改代码前先读):`PROJECT.md`(架构与口径,最权威)、`ui/prototype.html`(S1–S11 / C1–C8 线框,控制台与 GUI 实现不得偏离)、`docs/zz-test-automation.md`(测试矩阵与已知红项)、`docs/zz-server-deploy.md`(服务端部署)、`docs/zz-client.md`(客户端行为)。

## 语言与提交约定

- 文档、代码注释、UI 文案、commit message 全部用中文;commit 用 conventional 格式 + 中文主题,如 `feat(gui): 添加单实例锁`。

## 构建产物与安全边界

| 产物 | 命令 | 说明 |
| --- | --- | --- |
| `zz`(全量,服务端) | `make build-server` | 含签发私钥加载、存储、控制台 |
| `zz`(`-tags agent`) | `make build-agent` | 云上 agent,物理剔除 signer/store/console 代码 |
| `zz`(`-tags client`) | `make build-client` | 无 GUI 客户端 CLI |
| `zz-gui` | `make build-gui` | Fyne 壳(`cmd/zz-gui` 与 `internal/gui` 均 `//go:build cgo`) |
| `zz-client` 安装包 | `make package-client-linux` | Linux 无头员工端 deb/RPM(含用户级 systemd 单元);二进制纯 Go 可交叉编译,打包需 Linux 上的 dpkg-deb/rpmbuild |

- **签名/存储/控制台代码绝不能进 agent 二进制**:这些包带 `//go:build !agent && !client`,动 build tag 前先想清楚信任边界(agent 不能是 ZZ 的傀儡)。
- GUI/Fyne 依赖 cgo + OpenGL,**不做交叉编译**;`make package-linux/windows/macos` 只能在对应平台原生跑。无头 CLI(`-tags client`)是纯 Go,可交叉编译,不受此限。
- 无头 CLI 的 systemd 退出码契约:`run` 退 78 = 需人工干预(未配置/未登录/认证失效/登出),单元用 `RestartPreventExitStatus=78`;其余非零视为暂时性错误可自动重启。
- fyne 打包工具装 `fyne.io/tools/cmd/fyne@latest`(`make fyne-tool`),不是旧的 `fyne.io/fyne/v2/cmd/fyne`。
- 版本注入 `-X zz/internal/buildinfo.Version=...`;`internal/buildinfo/flavor*.go` 按 tag 设 `Flavor`。

## 常用命令

```bash
make test               # CGO_ENABLED=0 go test ./...(无 GUI 内核;gui 包因 cgo tag 被跳过)
make build-gui ZZ_DEFAULT_SERVER=10.0.0.8:7000 ZZ_DEFAULT_PIN=<64hex>  # 安装包预置地址/指纹(不带参数=现状)
zz server pin           # 打印 ZZ 隧道证书指纹(64hex + 带冒号)
make lint               # go vet ./...
make test-gui           # Fyne test driver 离屏 GUI 测试(须在目标平台原生跑,Linux CI 用 xvfb-run)
make test-ui-console    # 控制台 Playwright E2E(真实 zz 二进制 + 临时 SQLite + Chromium)
make test-ui            # 控制台 E2E + GUI 离屏测试
make docker-test        # Docker 双云联合测试(server + 2 agent + 2 backend + client + 无头 CLI 客户端)
make docker-test-local  # Docker Hub 不可达时:本机交叉编译 linux 二进制塞 alpine
make docker-up / docker-logs / docker-down
```

单个 Go 用例:`go test ./internal/config -run TestName -count=1`。
控制台 E2E 单个用例:`node e2e/console/run.js tests/04-channels-crud.spec.js` 或 `--grep "S6"`。
本机全链路自测(端口可参数化):`bash scripts/selftest.sh`;负向用例(需 docker 栈已起):`scripts/e2e-negative.sh`。

## 测试约定与坑

- **已知红项是实现缺口,不是环境问题,不要强行改绿**:服务端不发 `CHANNELS_CHANGED` / `FORCE_LOGOUT`、GUI 无周期拉取、E4001 几乎不触发。清单见 `docs/zz-test-automation.md` §4.4 与 `e2e/console/tests/12-gaps.spec.js`。
- 控制台 E2E 每轮重新 `zz server init` + CLI 播种 + admin 登录态复用;产物(截图/HTML 报告/server.log)在 `test-results/<日期>/ui-console/`;端口与产物目录可用 `ZZ_E2E_CONSOLE_PORT` / `ZZ_E2E_TUNNEL_PORT` / `ZZ_E2E_RESULTS` 覆盖(默认 17801/17802)。
- Docker 联合栈(根 `compose.yaml`,project `zz-e2e`):宿主 `17000` 网关(tcp+udp)、`17001` 控制台、`18443/18444` agent;账号 `alice/alice-pw-000`(云 a)、`bob/bob-pw-000`(云 b);连接指纹 `ZZ_PIN` 取自 `docker compose exec server cat /var/lib/zz/test.env`。客户端 `docker compose run --rm client-a`,成功打印 `SELFTEST-CLIENT-OK`;无头 CLI 客户端 `docker compose run --rm client-cli`(真实 zz client 子命令链路,成功打印 `SELFTEST-CLIENT-CLI-OK`)。
- **每账号设备证书上限可配**(server.yaml `client_cert_quota`,默认 3):客户端 state 在命名卷里,`down -v` 后用同一账号反复登记会撞配额。
- macOS Docker 的 UDP/QUIC 不稳,以 Linux 为准;本环境 Docker Hub 常不可达,联合测试走 `make docker-test-local`。

## 架构硬约束(改代码前必须知道)

- 通道身份是 `channel_id`,不是端口;云是**登记表数据**,不是代码枚举——控制台与客户端都不得硬编码 a/b。
- 方向:ZZ 主动连 agent(agent 监听 :443),agent 配置里没有 ZZ 地址。
- 白名单两层:登记侧 cap 在 agent 页云信息卡维护(扩 cap 后须上机同步 agent 本地 `cap.yaml`,否则下发被 agent 拒收);agent 本地 `cap_cidrs` 仍只能上机改(root),签名配置里出现该字段即整包拒绝;`allowed ⊆ cap`、`target ⊆ allowed`、配置 `version` 严格递增。
- 通道名全局唯一、删除后永久占用;前缀必须等于云标识;`channel_id` 由系统分配 `ch-<cloud>-NN`。
- 错误码(`internal/proto/errcode.go`:E1xxx 认证 / E2xxx 授权 / E3xxx 链路 / E4001 端口冲突)是跨端契约:客户端只透传码,文案由服务端下发。
- 控制台是 SSR(`internal/console`,html/template + embed.FS),仅管理员账号,会话 12h、空闲 15 分钟。

## 部署与 CLI gotcha

- 服务端部署用 `deploy/compose.server.yaml`(host 网络);`zz server init` 输出的 TunnelPin / ConfigPubHex 只打印一次;**init 生成的 yaml 没有 console 段**,须手工补 `console.listen`。
- agent 装机优先**镜像分发**：镜像 `docker/agent/{Dockerfile,docker-entrypoint.sh}` + `make build-agent-image / push-agent-image` 发布；安装物料 = 解压即 compose 项目（`etc/zz` + `compose.yaml` + `manifest.json`），无 install.sh；控制台不提供 SSH 到目标机的装机能力。私有 registry 不可达时可开 `console.agent_build: true`（或 CLI `--build`）出**源码自建**物料：额外带 `Dockerfile`/`.dockerignore`/`src/`（仅 `-tags agent` 依赖的源码子集，不含 signer/store/console），目标机 `docker compose up -d --build` 现场构建。
- CLI `zz server admin` 的 flag 必须放在子命令**前面**;没有 del-* 删除命令,误建只能走控制台——能走控制台就别走 CLI。
