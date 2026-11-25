# ZZ 联合测试与应用自动化测试方案

> 目标：把「员工端 GUI、ZZ 服务端、云侧 agent」放在同一套可重复的测试环境里；
> 既能随时跑冒烟/回归，也能作为 UI/安装包自动化的固定基线。
> 配套全局方案：`/Users/zhangchanghong/.opencode/plan/zz-platform-implementation.md` §13。

## 1. 测试分层

| 层 | 环境 | 入口 | 主要验证 |
| --- | --- | --- | --- |
| L0 单元/包内集成 | 本机 Go | `make test` | proto/policy/config/store/authn/transport/console |
| L1 单机基线 | 本机二进制 | `scripts/selftest.sh` | 单云 a、127.0.0.1、控制台、真 clientcore |
| L2 Docker 联合 | Compose | `make docker-test` | 双云、双 agent、TCP/UDP、出包/解包/自检 |
| L3 打包后 GUI | 干净 macOS/Windows/Linux | 本文 §5 | 安装、登录、设备登记、升级、自启 |
| L4 预发 | 真实 Linux + 安全组 | 手工/CI 部署 | 真实 VPC、QUIC/UDP、源 IP 白名单 |

L2 是日常回归的主入口；L3 只发版前跑；L4 上线前跑。

## 2. 一键命令

```bash
# 无 GUI 的内核测试
make test

# Fyne 控件树离屏测试(需 cgo,在 macOS/Windows 原生跑)
make test-gui

# Docker 联合测试:构建 + 起 server/两 agent/两后端 + 跑双云 TCP/UDP 客户端
make docker-test

# Docker Hub 不可达(Dockerfile 的 golang 基础镜像拉不下来)时:
# 本机交叉编译 linux 二进制,用 alpine:3.20 直接装进镜像
make docker-test-local

# 只起环境/看日志/销毁
make docker-up
make docker-logs
make docker-down

# 员工端打包
make fyne-tool          # 安装 fyne.io/tools/cmd/fyne
make build-gui          # 产物在 dist/
```

`make docker-test` 成功时两个客户端各打印一次：

```text
... SELFTEST-CLIENT-OK
```

失败排查：

```bash
docker compose ps
docker compose logs bootstrap server agent-a agent-b
docker compose logs client-a client-b
```

如果 `docker pull golang:1.27-alpine` 因网络失败，用本地回退链路：

```bash
make docker-test-local
# 等价于:
#   make docker-local-bin
#   ZZ_DOCKERFILE=Dockerfile.local docker compose up -d --build --wait
#   docker compose run --rm client-a && docker compose run --rm client-b
```

`Dockerfile.local` 只把 `dist/docker/` 下的 linux 二进制塞进 `alpine:3.20`，不依赖 Docker Hub 的 Go 镜像；生产/CI 仍用 `Dockerfile`。

## 3. Docker 拓扑与固定测试数据

```text
                    ctrl 网络
员工端 GUI/客户端 ──▶ server:7000 ──QUIC/TCP──▶ agent-a:443 ──▶ backend-a:9001/9002
   (宿主机 17000)         │                  agent-b:443 ──▶ backend-b:9001/9002
                          └─ 控制台 :7001(宿主机 127.0.0.1:17001)
```

| 项 | 值 |
| --- | --- |
| 云 a | cap/allowed `172.31.11.0/24`，后端 `backend-a` |
| 云 b | cap/allowed `172.31.20.0/24`，后端 `backend-b` |
| 通道 a | `ch-a-01` tcp `backend-a:9001` max2 idle60；`ch-a-02` udp `backend-a:9002` max4 idle60 |
| 通道 b | `ch-b-01` tcp `backend-b:9001`；`ch-b-02` udp `backend-b:9002` |
| 用户 | `alice` / `alice-pw-000`（云 a 客户端）；`bob` / `bob-pw-000`（云 b） |
| 组/授权 | `dev`，两个用户均在组内，四个通道全授权 |
| 宿主机端口 | `17000/tcp+udp` 网关，`17001` 控制台，`18443/18444` agent probe |
| 服务端指纹 | `/var/lib/zz/test.env` 的 `ZZ_PIN`（从 manifest `zz_tunnel_sha256` 提取） |

宿主机 GUI 连接：

- 服务器：`127.0.0.1:17000`
- 指纹：`docker compose exec server cat /var/lib/zz/test.env` 里的 `ZZ_PIN`
- 账号：`alice` / `alice-pw-000`

> 注意：Compose 里 agent 由 server 主动拨 `agent-a:443` / `agent-b:443`；
> 宿主机 `18443/18444` 只用于 `zz probe`，不是 server 的 endpoint。

## 4. Docker 环境能测什么

### 4.1 链路与配置

- server 启动后自动连两个 agent，配置版本 ACK；
- `ch-a-01/02`、`ch-b-01/02` 的 TCP/UDP 回声；
- 删除/停用通道后，agent 热加载只影响新流，存量按设计断开；
- 重新出包后 agent 证书指纹更新（注意运行中的 server 不会自动加载 CLI 出包结果，需重启/控制台）。

### 4.2 故障注入

```bash
docker compose stop agent-a                 # 隧道断
docker compose start agent-a                # 重连 + 重推配置
docker compose restart server               # 客户端重连/退避
docker compose kill -s KILL agent-a         # 模拟崩溃
docker compose pause backend-a              # 后端超时 → E3003
```

### 4.3 负向用例（建议后续补成脚本）

| 场景 | 构造 | 期望 |
| --- | --- | --- |
| 无配置 | agent 有 policy 但 server 未 `rebuild` | 业务流 E2010 |
| 无授权 | 新建 `carol` 不入组，直接连 `ch-a-01` | E2001 |
| 停用通道 | `disable-channel` 后连接 | E2002 |
| 并发超限 | 对 `ch-a-01` 开 3 条（max2） | 第 3 条 E2003 |
| 时间窗 | 控制台/夹具设置时间段 | E2004 |
| target 越 allowed | agent 接一个 allowed 之外的网络，target 指向该网络 | E3002 |
| 后端无监听 | target 指 `backend-a:9003` | E3003 |
| UDP 会话超限 | 对 `ch-a-02` 开超过 max4 的会话 | E3004 |
| 错密码 | `zzselftest` 用错密码 | E1001 |

### 4.4 已知跑红的点

这些不是环境问题，是当前实现缺口；UI 自动化里应标为 expected failure，修完再转绿：

- server 不发 `CHANNELS_CHANGED` / `FORCE_LOGOUT`；
- GUI 刷新只重绘本地状态，没有周期拉通道；
- `RefreshChannels` 与服务端读取存在竞态；
- E4001 因本地端口自动顺延，几乎不会触发；
- `deploy/install.sh.tmpl` 与安装包内权威 `install.sh` 不一致（旧模板不建 `zz` 软链）。

## 5. 员工端 GUI / 应用自动化

### 5.1 进程内：Fyne test driver（已有，日常跑）

`internal/gui` 用可注入的 `clientAPI` 假实现 + Fyne test driver 离屏驱动真实控件树：

```bash
make test-gui
# = go test ./internal/gui -race -count=1
```

覆盖：登录校验、主窗状态/通道卡、连接串、设置、诊断、强制下线回登录、托盘三态。
优点：无需显示器、稳定、快。缺点：不验证打包产物、签名、安装器、真实网络。

### 5.2 打包后：按平台做 UI 自动化

| 平台 | 工具 | 建议用例 |
| --- | --- | --- |
| macOS | AppleScript / Accessibility(`osascript`)、可选 XCTest | 启动 `.app`、登录、设备登记、通道启停、退出/重开、Gatekeeper 首次放行 |
| Windows | WinAppDriver + Appium，或 AutoIt | 安装 `.exe`、首次启动、登录、托盘、卸载、SmartScreen |
| Linux | `Xvfb` + `xdotool`/`dogtail` | `.deb`/tar.gz 启动、登录、窗口关闭到托盘、XDG 自启 |

macOS 冒烟脚本骨架：

```bash
open -a "/Applications/ZZ 客户端.app"
osascript <<'EOF'
tell application "System Events"
  tell process "ZZ"
    set frontmost to true
    -- 用辅助功能树定位输入框/按钮；首次运行需在“辅助功能”里授权终端
  end tell
end tell
EOF
```

Windows 建议用 WinAppDriver 的 `FindElementByAccessibilityId`，给关键控件补 `AccessibilityID`；
Fyne 默认可访问名不一定稳定，必要时在 GUI 里给登录/通道卡/设置按钮加显式 ID（后续小改）。

Linux 无头：

```bash
Xvfb :99 -screen 0 1280x800x24 &
DISPLAY=:99 ./zz
DISPLAY=:99 xdotool search --name "ZZ 客户端" windowactivate
```

### 5.3 安装/升级/卸载矩阵

| 用例 | 步骤 | 通过标准 |
| --- | --- | --- |
| 干净安装 | 干净 VM/新用户目录安装 | 首次启动、登录、设备登记成功 |
| 升级安装 | 覆盖安装到同一路径 | 保留 `client.yaml`、`device.crt/key`；不新增设备证书 |
| 卸载重装 | 卸载后保留/删除 state 两种 | 保留可直接登录；删除后可重新登记（注意每账号 2 张配额） |
| 单实例 | 连续启动两次 | 只出现一个窗口，第二次聚焦已有实例（当前待实现） |
| 自启 | 开关后重启 | macOS LaunchAgent 生效；Windows/Linux 待实现 |
| 版本 | `--version` / 关于页 | 打印/显示 `buildinfo.Version`（已修 `--version`） |
| 错误提示 | E1001/E1002/E1003/E1004 | 界面有明确原因，不崩溃 |
| 断线 | 停 server | 显示重连倒计时；恢复后继续转发 |
| 强制下线 | 控制台禁用账号/吊销设备 | 停监听、回登录页、显示原因（依赖服务端推送，当前缺口） |

### 5.4 打包命令与产物

```bash
make fyne-tool
make build-gui                 # 当前平台
# macOS: dist/zz.app；Windows: dist/zz.zip；Linux: dist/zz.tar.gz
```

产物不是安装器：

- macOS：`.app` → 用 `hdiutil`/`create-dmg` 做 DMG，或 `pkgbuild` 做 PKG；分发前 `codesign --options runtime` + `notarytool` + `stapler`。
- Windows：`.exe` → Inno Setup / WiX MSIX；Authenticode 签名，避免 SmartScreen。
- Linux：tar.gz → `.deb`/`.rpm`（nfpm 或 dpkg-deb）；安装 `.desktop`、图标和运行库依赖（libgl1/libx11 等）。

已补：`cmd/zz-gui/FyneApp.toml`（Name/ID/Version/Build）、`--version` 输出、Makefile/CI 改用 `fyne.io/tools/cmd/fyne@latest`、Go 版本跟随 `go.mod`。

## 6. CI 接入

- `test` job：`CGO_ENABLED=0 go test ./...` + `go vet` + 三种构建标签；不依赖 X11/GL。
- `gui-macos` / `gui-windows`：`go test ./internal/gui -race` + `go run fyne.io/tools/cmd/fyne@latest package`，上传 `dist/ZZ.app` / `dist/ZZ.zip`。
- 后续可加 `gui-linux`（apt 安装 `libgl1-mesa-dev xorg-dev`，Fyne 打包 + Xvfb 冒烟）。
- Docker 联合测试可放独立 job（Linux runner 原生支持 Compose；macOS runner 的 Docker Desktop UDP 行为不作为门槛）。

## 7. 环境坑与处理

| 现象 | 原因/处理 |
| --- | --- |
| `docker compose build` 卡在拉 `golang:1.27-alpine` | 网络/镜像不存在；确认 Docker Hub 有对应 tag，或改用本机 Go 构建产物做运行时镜像 |
| 宿主机 7000 被占 | Compose 已映射到 17000，内部仍用 7000 |
| 客户端连不上 | 先 `docker compose ps` 看 server healthy；再确认 `test.env` 的 `ZZ_PIN` |
| 控制台登录要 TOTP | 首次 `/totp/setup` 取 secret；自动化测试可用 `scripts/totpcode` 生成 |
| 重复跑客户端后设备证书满 | 客户端 state 已用命名卷持久化；不要每次 `down -v` 后又用同一账号反复登记；测试账号每账号最多 2 张 |
| agent 443 绑定失败 | 容器内需 root 或 `CAP_NET_BIND_SERVICE`；非 root 改高端口并同步 endpoint |
| UDP/QUIC 在 macOS Docker 不稳 | 以 Linux CI/预发为准；本地可先用 TCP fallback 验证业务 |

## 8. 结果记录

建议每次跑完保存：

```bash
mkdir -p test-results/$(date +%F)
docker compose logs --no-color > test-results/$(date +%F)/compose.log
docker compose run --rm client-a 2>&1 | tee test-results/$(date +%F)/client-a.log
docker compose run --rm client-b 2>&1 | tee test-results/$(date +%F)/client-b.log
```

UI 自动化截图/视频放 `test-results/<date>/ui-<platform>/`，与 `docs/zz-console-ui-test/report.md` 的格式保持一致。