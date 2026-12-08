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

# 控制台浏览器级 E2E(S1–S11 + W1–W5):真实 server + Playwright Chromium
make test-ui-console
# 控制台 E2E + GUI 离屏测试
make test-ui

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
- 已闭环：装机改为**镜像分发**（2026-11-26）——物料解压即 compose 项目（无 install.sh），镜像由 `make build-agent-image` 构建；e2e agent 容器把物料 `etc/zz` 复制到 `/etc/zz` 后执行镜像内标准入口 `/usr/local/bin/zz-agent-entrypoint`（漂移消除）；SSH 远程装机已随本改造移除（控制台不经 SSH 接触目标机）。

## 5. 员工端 GUI / 应用自动化

### 5.1 进程内：Fyne test driver（已有，日常跑）

`internal/gui` 用可注入的 `clientAPI` 假实现 + Fyne test driver 离屏驱动真实控件树：

```bash
make test-gui
# = go test ./internal/gui -race -count=1
```

覆盖：登录校验、主窗状态/通道卡、通道详情、设置、诊断、强制下线回登录、托盘三态。
优点：无需显示器、稳定、快。缺点：不验证打包产物、签名、安装器、真实网络。

登录页(C1)专项，对应 `internal/gui/login.go` 与 `gui_ui_test.go` 的五条用例：

| 用例 | 断言要点 |
| --- | --- |
| `TestUILoginValidateAndEnterMain` | 空密码/坏指纹时**不弹窗**，右侧内容区出现内联横幅（「服务器、指纹、账号、密码都要填」「指纹格式不对」）；已配置指纹折叠为「指纹已配置」、点「更换」可编辑；登录成功后进主窗口，`client.yaml` 不含密码 |
| `TestUILoginFailureKeepsLoginScreen` | 失败后停留登录页、无 overlay，横幅含错误码（如 E1003），不生成状态栏 |
| `TestUILoginPresetCollapsesFingerprint` | 预置指纹时摘要行含「指纹已预置」、指纹框默认禁用；点「更换」后展开且指纹框可编辑 |
| `TestUILoginPresetMismatchCanAdopt` | 预置与本机保存值不一致时默认展开并提示，点「使用安装包预置」后指纹变回预置值 |
| `TestUILoginSetupWithoutPreset` | 无预置且 `client.yaml` 为空时先显示「配置服务器」页、无「登录」按钮；缺项/坏地址/坏指纹有内联提示；保存后回登录页、折叠为「指纹已配置」，`server_addr`/`server_pin` 已落盘 |

配置层另有 `TestConfigPresetFollowsUpgrade`（未手改的预置值随新包自动更新、手改值不被覆盖）与 `TestConfigLegacyNoMarkerStaysPut`（无来源标记的老配置保守保留，不静默覆盖）。

真机核对项（打包/离屏测试覆盖不到）：窗口固定 660×560 且蓝栏贴边；**无预置首次启动展示「配置服务器」页，保存后进登录页并折叠**；预置包首启折叠为「指纹已预置」；忙碌态表单禁用、蓝色「正在连接 ZZ 服务器…」条 + 进度条；失败态密码框红边 + 红底横幅；暗色主题下左栏蓝底白字与右栏对比度正常。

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
| 卸载重装 | 卸载后保留/删除 state 两种 | 保留可直接登录；删除后可重新登记（注意每账号证书配额，默认 3、可配） |
| 单实例 | 连续启动两次 | 只出现一个窗口；第二次打印“已在运行”并退出 |
| 自启 | 开关后重启 | macOS LaunchAgent；Linux XDG autostart；Windows HKCU Run |
| 版本 | `--version` / 关于页 | 打印/显示 `buildinfo.Version`（已修 `--version`） |
| 错误提示 | E1001/E1002/E1003/E1004 | 界面有明确原因，不崩溃 |
| 断线 | 停 server | 显示重连倒计时；恢复后继续转发 |
| 强制下线 | 控制台禁用账号/吊销设备 | 停监听、回登录页、显示原因（依赖服务端推送，当前缺口） |

### 5.4 打包命令与产物

```bash
make fyne-tool
make build-gui                 # 当前平台
# macOS: dist/zz.app；Windows: dist/zz-gui.exe（转交 build.ps1 -ExeOnly）；Linux: dist/zz-gui + dist/zz.tar.gz（Fyne 产物）

make package-linux             # 仅 Linux：deb + rpm + tar.gz
make package-windows           # 仅 Windows：dist/zz-setup-<ver>.exe（Inno Setup 6）
make package-macos             # 仅 macOS：dist/zz-<ver>-<arch>.dmg + dist/zz-<ver>-<arch>.pkg（arch=arm64/amd64）
```

Linux 安装包内容：`/usr/bin/zz-gui`、`/usr/share/applications/io.zz.desktop.desktop`、`/usr/share/icons/hicolor/512x512/apps/io.zz.desktop.png`；deb 依赖 `libc6 libgl1 libx11-6 libxrandr2 libxinerama1 libxcursor1 libxi6 libxkbcommon0 libxxf86vm1 libxkbcommon-x11-0`。构建脚本：`scripts/packaging/linux/build-deb.sh`、`build-rpm.sh`。

Windows 安装包由 `scripts/packaging/windows/build.ps1` 调用 Inno Setup 6 生成，安装 `zz-gui.exe`、开始菜单/可选桌面快捷方式，卸载项带应用图标。构建脚本：`scripts/packaging/windows/zz-gui.iss`。注意 fyne 打包 Windows 时会自己重新 `go build`（把图标/清单编进 `fyne.syso`，产物写回源码目录），所以脚本把 `-X` 版本注入放在 `GOFLAGS` 里传递，而不是 `--executable`；仓库根按 `$PSScriptRoot/../../..` 识别，`.iss` 里的相对路径同理。CI 在有 `WINDOWS_CERT_PFX_BASE64` / `WINDOWS_CERT_PASSWORD` secrets 时对 exe 和 setup 做 Authenticode 签名。

macOS 由 `scripts/packaging/macos/build-dmg.sh <版本> <架构>` 生成 DMG（含 Applications 快捷方式）与 PKG（安装到 `/Applications`），文件名带架构（`-arm64`/`-amd64`）；尚未接入 Developer ID 签名与公证。

产物边界：

- macOS 已有 `.app`、DMG、PKG；Developer ID 签名/公证仍需证书与 Apple 账号。
- Windows 已有 Inno Setup 安装器；Authenticode 签名是可选 CI 步骤，没有证书时 SmartScreen 仍可能提示。
- Linux 已有 `.deb`、`.rpm` 与 tar.gz。`.desktop` 使用 `StartupWMClass=zz-gui`。

已补：`cmd/zz-gui/FyneApp.toml`（Name/ID/Version/Build）、`Icon.png`/`Icon.ico`、`--version` 输出、Makefile/CI 改用 `fyne.io/tools/cmd/fyne@latest`、Go 版本跟随 `go.mod`。

## 6. CI 接入

- `test` job：`CGO_ENABLED=0 go test ./...` + `go vet`（只测无 GUI 内核，不产出 zz/agent 二进制）。
- `gui-macos`：矩阵 job，Apple Silicon（`macos-15`/arm64）与 Intel（`macos-15-intel`/amd64）各原生构建一次；每次 `go test ./internal/gui -race`；`make build-gui GUI_OS=darwin` + `build-dmg.sh <版本> <架构>`；按 `zz-gui-macos-<arch>` 上传 `.dmg`/`.pkg`。
- ~~`gui-linux`~~：已移除（Linux 打包在 GitHub runner 上不稳定）。如确需 Linux 包，用 `make package-linux` 在 Linux 原生环境自行构建。
- `gui-windows`：运行 GUI 测试；安装 MinGW 与 Inno Setup 6；用 `pwsh` 执行 `build.ps1` 产出 setup/exe（脚本以 UTF-8 BOM 保存，避免 Windows PowerShell 5.1 按 GBK 读取中文导致语法错乱）；有签名 secrets 时执行 Authenticode；静默安装两次（覆盖）→ `--version` → 静默卸载并检查残留；上传两者。
- **版本与发布**：版本唯一来源是 git 标签 `vX.Y.Z`。push/PR 不触发本流水线；在 GitHub「Create a new release」发布该标签的 Release（`release: published`）或手动 `workflow_dispatch` 时触发。发布 Release 后 `release` job 汇总 macOS/Windows 产物并生成 `SHA256SUMS` 附加到该 Release（发布入口是 Release 页面，而非 `git push` 标签）；手动构建用 `0.0.<run_number>` 占位、不发布。zz 服务端与 agent 不在本流水线构建/发布。
- Docker 联合测试可放独立 job（Linux runner 原生支持 Compose；macOS runner 的 Docker Desktop UDP 行为不作为门槛）。

## 7. 环境坑与处理

| 现象 | 原因/处理 |
| --- | --- |
| `docker compose build` 卡在拉 `golang:1.27-alpine` | 网络/镜像不存在；确认 Docker Hub 有对应 tag，或改用本机 Go 构建产物做运行时镜像 |
| 宿主机 7000 被占 | Compose 已映射到 17000，内部仍用 7000 |
| 客户端连不上 | 先 `docker compose ps` 看 server healthy；再确认 `test.env` 的 `ZZ_PIN` |
| 重复跑客户端后设备证书满 | 客户端 state 已用命名卷持久化；不要每次 `down -v` 后又用同一账号反复登记；测试账号每账号上限默认 3 张（可配） |
| agent 监听端口绑定失败 | 端口 <1024 时容器内需 root 或 `CAP_NET_BIND_SERVICE`；出物料时 endpoint 端口即监听口，换端口须重出物料并同步安全组 |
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

## 9. 具体测试用例目录

标记说明：

- **A**：已有自动化覆盖；
- **M**：手工/脚本可执行，当前未纳入一键目标；
- **R**：预计红，属于实现缺口，修复后转 A/M；
- **P0/P1/P2**：发布门槛优先级。

### 9.1 基础链路

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| E2E-001 | P0 | `make docker-test-local` 后看 `docker compose logs server agent-a agent-b` | 两条隧道 `transport=quic`；配置版本 ACK；无 E 码 | A |
| E2E-002 | P0 | `docker compose run --rm client-a` | `PASS login`、`PASS tcp echo via local port`、`SELFTEST-CLIENT-OK` | A |
| E2E-003 | P0 | 同上，检查 `ch-a-02` | UDP 回声一致，`SELFTEST-CLIENT-OK` | A |
| E2E-004 | P0 | `docker compose run --rm client-b` | `ch-b-01/02` TCP/UDP 回声均通过 | A |
| E2E-005 | P1 | 同时启动 `client-a`、`client-b` | 两云互不影响，均通过；server 两条隧道同时在线 | M |
| E2E-006 | P1 | 同一客户端连续 `ConnectChannel` 两个通道 | 两个本地端口都在 `13000–13999` 或自动顺延；互不覆盖 | A |
| E2E-007 | P1 | `docker compose restart server` 后客户端继续收发 | 客户端进入重连倒计时，恢复后本地端口仍可转发 | M |
| E2E-008 | P1 | `docker compose restart agent-a` | 隧道自动恢复；新配置重新 ACK；存量连接按设计断开 | M |
| E2E-009 | P1 | 阻断 17000/UDP（或宿主机关 UDP），只留 TCP | QUIC 失败后回退 TCP/TLS，业务仍可通 | M |
| E2E-010 | P1 | `zz probe 127.0.0.1:18443` | 输出“可达但被拒（认证层拦截，预期）”，指纹与 manifest 一致 | M |

### 9.2 认证与授权

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| AUTH-001 | P0 | `zzselftest ... alice wrong-pw ch-a-01 ch-a-02` | 登录失败，错误码 **E1001**，不进入主界面 | A（e2e-negative.sh） |
| AUTH-002 | P1 | 对同一账号连续错误密码（超过阈值） | **E1002** 限速/锁定；正确密码在锁定期内也拒绝 | A（e2e-negative.sh） |
| AUTH-003 | P1 | token 过期后继续开通道（缩短 TTL 或等待） | **E1003**；客户端提示重新登录 | M |
| AUTH-004 | P1 | 把客户端 `device.crt` 替换为损坏内容 | **E1004**；提示设备证书无效，可重新登记 | M |
| AUTH-005 | P0 | 新建 `carol`，不入组；`carol` 连 `ch-a-01` | 登录成功；开通道 **E2001**，本地不监听 | A（e2e-negative.sh） |
| AUTH-006 | P0 | 客户端 `ConnectChannel("ch-a-x")` 未知通道 | **E2001**，不发起隧道请求 | A（e2e-negative.sh） |
| AUTH-007 | P0 | 停用 `ch-a-01` 后连接；保持连接再停用 | 新连接 **E2002**；存量连接被控制台踢断（CLI `disable-channel` 不踢） | A（控制台路径）/M（CLI 缺口） |
| AUTH-008 | P1 | `del-channel ch-a-01` 后连接 | **E2002**；通道名永久占用，不能复用 | M |
| AUTH-009 | P0 | `ch-a-01` max2，保持 2 条连接后再开第 3 条 | 第 3 条 **E2003**；前两条不中断 | A（`-mode max`） |
| AUTH-010 | P1 | 给通道设置时间段，在窗口外连接 | **E2004**；窗口内恢复 | A（e2e-negative.sh，控制台编辑窗口） |
| AUTH-011 | P1 | 控制台撤销 alice 对 `ch-a-01` 的授权 | 数据会话断开；客户端不再显示可用；再次连接 **E2001** | R（服务端不发强制刷新） |
| AUTH-012 | P1 | 控制台禁用 alice | 数据会话断开；客户端回登录页/提示禁用 | R（服务端不发 FORCE_LOGOUT） |
| AUTH-013 | P1 | 控制台吊销 alice 的设备证书 | 当前设备连接断开；重新连接 **E1004** | R（同上） |

### 9.3 配置、白名单与签名

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| CFG-001 | P0 | agent 有 policy，但 server 未给该云 `rebuild` | agent 监听正常；业务流 **E2010** | M |
| CFG-002 | P0 | 新增通道 target `localhost:9001`（allowed 只有 `172.31.11.0/24`） | 配置可下发；连接时解析到 `127.0.0.1` 越界，**E3002**，agent 告警 | A（e2e-negative.sh） |
| CFG-003 | P0 | target 用 IP 字面量且不在 allowed | 配置验签/应用阶段整包拒绝；agent 保留旧配置 | A（config/policy 单测） |
| CFG-004 | P0 | 停 backend 后连接（等价无监听） | **E3003**；恢复后端后可用 | A（停 backend 模拟） |
| CFG-005 | P1 | target 端口不在 `allowed_ports` | 配置构建/应用拒绝；或预检提示提升端口 | A（policy/console 单测） |
| CFG-006 | P1 | `allowed_cidrs` 超出 `cap_cidrs` | agent 整包拒绝并告警 | A（config 单测） |
| CFG-007 | P1 | 签名配置加未知字段 | 严格解码失败，整包拒绝 | A（config 单测） |
| CFG-008 | P1 | 签名配置注入 `cap_cidrs` | 整包拒绝 | A（config 单测） |
| CFG-009 | P1 | 重放旧 `version` | 拒绝（version 必须严格递增） | A（config 单测） |
| CFG-010 | P1 | 篡改签名/换错私钥 | 验签失败，保留旧配置 | A（config 单测） |
| CFG-011 | P1 | 保持一条长连接，同时启用/改端口并下发新配置 | 存量流不迁移；新流使用新配置 | M（需 hold 客户端） |
| CFG-012 | P1 | 删除通道后保持存量连接 | agent 关闭该通道存量会话；新连接 **E2002** | M（需 hold 客户端） |
| CFG-013 | P1 | 重新出包并安装新证书 | server 登记新指纹；旧指纹隧道被拒；重启 server 后生效 | M |

### 9.4 故障注入、限额与 UDP

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| FLT-001 | P0 | `docker compose stop agent-a`，等 `tunnel down` 后开通道 | **E3001**（隧道断开）；恢复后可用 | A（e2e-negative.sh，3 次重试应对首连竞态） |
| FLT-002 | P1 | `docker compose kill -s KILL agent-a` | 同上；容器重启策略/手动 start 后恢复 | M |
| FLT-003 | P1 | `docker compose pause backend-a` 后连接 | 超时/连接失败 → **E3003**；unpause 恢复 | M |
| FLT-004 | P1 | 用错 pin 连接（客户端/`zz probe`） | 指纹不匹配，连接被拒 | A（e2e-negative.sh，错误 pin） |
| FLT-005 | P1 | UDP 发送 1B、1200B、64KB 边界报文 | 报文边界保留；超限有明确错误，不崩溃 | M |
| FLT-006 | P1 | UDP 会话空闲超过 60s 再发 | 旧会话回收；新报文建新会话，不串包 | M |
| FLT-007 | P2 | UDP 会话数超过 `max_sessions` | **E3004**；已有会话不受影响 | M |
| FLT-008 | P0 | TCP 并发超过 max（配合 hold 客户端） | **E2003**；计数随连接关闭回落 | M |
| FLT-009 | P2 | 本地 `13000–13999` 全被占 | 自动顺延；全占则退回 `127.0.0.1:0`；E4001 仅极端 listen 失败 | M/R |

### 9.5 控制台与审计

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| OPS-001 | P0 | `/login` 密码登录 | 登录成功；15 分钟空闲失效 | A（console 单测 + `e2e/console/01-auth`；空闲失效仍为 console 单测） |
| OPS-002 | P0 | 新建/编辑通道，目标三路径；停用/启用走确认页 | ① target 在白名单内直接保存；② 越白名单但 ⊆cap → 表单顶部确认卡「提升白名单并保存」，字段报错、表单不清空；③ 超 cap → 字段报错 + 上机扩 cap 指引卡；停用前列出将断开的会话数 | A（console 单测 + `e2e/console/03/04/05`；提升确认流与「失败不清空」已入 04） |
| OPS-003 | P1 | 接入向导五步（云身份/网络/初始白名单/出物料/等待上线）、云详情四标签、agent 探测 | 每步独立保存可中断续接；重复登记/非法 cap 字段级报错；15s 内显示在线/版本/指纹；离线有原因 | A/M（向导与详情页 A：`08/09`；真实 agent 自动上线仍 M） |
| OPS-004 | P1 | 控制台出包并下载 `/package/{token}` | 24h 一次性 token；第二次访问失败；包内 8 件齐全 | A（`e2e/console/09-agent-package` 验证一次性与 gzip；包内 8 件仍由 selftest 覆盖） |
| OPS-005 | P1 | 连接/审计页 | 每次 ConnStart/ConnEnd 有记录；按用户/通道/结果可查 | A/M（页面/筛选/CSV/留痕 A：`10-logs`；真实 ConnStart/End 记录仍由 Docker 自测产生） |
| OPS-006 | P1 | 控制台踢会话/踢通道 | 存量连接立即断开；新连接按规则拒绝 | M/R（客户端推送缺口） |

浏览器级自动化入口（真实 `zz` 二进制 + 临时 SQLite + Chromium，100 个用例）：

```bash
make test-ui-console
```

测试代码在 `e2e/console/`，每轮自动 `init`、CLI 播种、管理员密码登录；截图/HTML 报告/失败 trace/服务端日志写入 `test-results/<date>/ui-console/`。它发现并修复了两个只在浏览器表单路径出现的缺陷：

- 授权矩阵复选框 `value` 用了 `{{$.ID}}`（根数据而非当前组），浏览器一次勾选会误改所有组；
- 用户组/个人授权表单字段名是 `group`/`channel`，后端只读 `groups`/`channels`，点击保存只闪成功但不落库。

两处均补了 Go 断言/兼容读取，防止回归。

2026-11-28 控制台交互重构后，E2E 契约同步如下（全部按新交互断言，100/100 通过）：

- flash 分三级（成功绿/失败红/中性蓝，cookie `zzflash` + `zzflashkind`），`.flash` class 保留；
- 通道表单失败路径：服务端 200 回渲染回填 + 字段级红字（不再 redirect 清空表单），断言 URL 停留在 action 路径 + `.fielderr` 文案 + 输入保留；
- 提升白名单从「预勾 checkbox」改为就地确认卡（`#elevatecard` → 按钮 `name=elevate`）；超 cap 走指引卡（`#capdeny`，含上机 `zz-agent agent cap set` 命令）；
- 白名单（allowed）编辑收编至云详情「白名单」标签（`/agent/{cloud}?tab=whitelist`）：chips、diff、影响面、确认清空卡、保存即下发；通道页底部不再有 policy 卡；
- 停用/启用走独立确认页（`GET /channel/{cid}/toggle`）；清理云走输名确认页（`GET /clouds/del/{cloud}`，有通道时列阻断项）；
- 云登记改为接入向导多步（`/clouds/new` 五步，`POST /clouds/wizard/identity|network|policy`）；出物料结果用结果卡承载（不再 flash 长句），一次性链接在 `#package .notice`；
- 状态词人话化：已生效 / 等待 agent 确认 / 配置漂移 / 已停用（版本对进 `title` 悬停）；
- 12-gaps（known-red）只同步了选择器（探测可达按钮移至 `?tab=package`），语义未动，未强改绿。

### 9.6 员工端 GUI

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| GUI-001 | P0 | Fyne test driver 登录成功 | 进入主窗，用户/状态/通道卡正确 | A |
| GUI-002 | P0 | 错误密码/错误服务器/错误 pin | 登录窗内明确错误；不崩溃、不卡死 | A |
| GUI-003 | P0 | 通道卡启用/停止/全部启用/全部停止 | 本地端口开关正确；状态与字节计数刷新 | A |
| GUI-004 | P1 | 端口冲突 | 自动顺延；设置页显示实际端口 | A |
| GUI-005 | P1 | 停 server/恢复 | 显示重连倒计时；恢复后转发恢复；断链时本地端口立即 RST | A/M |
| GUI-006 | P1 | 强制下线事件 | 停监听、回登录页、显示原因 | R（服务端不发 FORCE_LOGOUT） |
| GUI-007 | P1 | 服务端通道列表变化 | 卡片自动增删/状态更新 | R（无 CHANNELS_CHANGED/周期刷新） |
| GUI-008 | P1 | 诊断导出 | 生成包含版本/服务器/通道/最近日志的包，脱敏 | A |
| GUI-009 | P1 | 关闭窗口/托盘 | 关闭隐藏到托盘；托盘退出真正退出 | A（托盘状态图标）/M（关闭隐藏、托盘退出仍靠 L3 手工验证） |
| GUI-010 | P1 | 设置持久化 | 服务器/pin/用户名/端口范围/刷新间隔重启后保留 | A |
| GUI-011 | P0 | 打包后启动 `.app`/`.exe` | 应用启动、登录、设备登记、通道连接 | M（L3） |
| GUI-012 | P1 | 打包后升级/重启 | 保留 state，不重复登记设备 | M（L3） |

### 9.7 安装、升级、卸载

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| INS-001 | P0 | 干净 macOS/Windows/Linux 安装 | 首次启动、登录、设备登记、通道连接成功 | A（CI 安装/启动冒烟；业务登录待真机） |
| INS-002 | P0 | 同路径覆盖升级 | `client.yaml`、`device.crt/key` 保留；设备证书数不增加 | A（CI 覆盖安装冒烟；业务 state 保留待真机） |
| INS-003 | P1 | 卸载保留 state 后重装 | 直接登录，无需重新登记 | M |
| INS-004 | P1 | 卸载删除 state 后重装 | 重新登记；受每账号证书配额限制（默认 3、可配） | M |
| INS-005 | P1 | 连续启动两次 | 只出现一个窗口；第二次提示“已在运行”并退出 | A（文件锁 + 单测） |
| INS-006 | P1 | 开关自启后重启系统 | macOS LaunchAgent；Linux XDG autostart；Windows HKCU Run | A（实现 + Linux 单测；Windows CI 编译） |
| INS-007 | P0 | `--version` / 关于页 | 输出/显示 `buildinfo.Version`，与安装包版本一致 | A |
| INS-008 | P0 | 未签名/已签名分发 | 未签名 Gatekeeper/SmartScreen 有提示；签名+公证后无警告 | M（Windows CI 已留 Authenticode 入口；macOS 签名/公证待证书） |
| INS-009 | P1 | 同一账号在两台设备登记 | 第 3 台被拒；重签/吊销流程可用 | M |
| INS-010 | P2 | 首次运行防火墙提示 | 允许后 7000 可连；拒绝时有明确提示 | M |

### 9.8 性能与浸泡

| ID | 级别 | 构造/步骤 | 期望 | 状态 |
| --- | --- | --- | --- | --- |
| PERF-001 | P2 | 30 个客户端 × 1–3 通道，持续 30 分钟 | 无崩溃/泄漏；连接成功率 ≥99%；断线可恢复 | M |
| PERF-002 | P2 | 单通道 10MB/100MB 传输 | 吞吐/RTT 在基线范围；UDP 不串包 | M |
| PERF-003 | P2 | 观察 server/agent fd、goroutine、RSS | 浸泡后回落到基线附近；无持续增长 | M |

### 9.9 执行顺序与门槛

1. **每次提交**：`make test`、`go vet ./...`。
2. **每次合并/PR**：`make test-gui` + `make docker-test-local`，作为 P0 冒烟。
3. **发版前**：在干净栈上跑 9.2–9.5 的 P0/P1；每轮记录 `test-results/<date>/`。
4. **安装包发版前**：跑 9.7 的 INS-001/002/007/008；Windows/Linux 在对应原生 runner 或 VM 跑。
5. **上线前**：L4 真实 Linux + 安全组 + 真实 VPC；至少验证 QUIC、TCP fallback、时间窗和源 IP 白名单。

通过标准：

- 所有 P0 通过；
- P1 未通过项必须有 issue、负责人和规避方案；
- R 项单独列“已知缺口”，不能当作环境失败；
- 不出现明文私钥/密码进入日志或截图。

## 10. 本机实测记录（2026-11-25）

环境：macOS arm64，Go 1.27.4，Docker 29.8.2，Compose v5.5.0。由于 Docker Hub 不可达，Docker 联合环境使用 `Dockerfile.local` + 本机交叉编译的 linux/arm64 二进制。

| 项 | 命令 | 结果 |
| --- | --- | --- |
| 内核测试 | `make test` | 通过 |
| GUI 进程内 | `make test-gui` | 通过（Fyne test driver + fake client） |
| 静态检查 | `go vet ./...` | 通过 |
| Linux 构建 | `make build-server build-agent build-client` | 通过 |
| GUI 打包 | `FYNE=/Users/zhangchanghong/go/bin/fyne make build-gui` | 通过；`dist/zz.app/Contents/MacOS/zz-gui --version` 输出 `zz-gui e4a34c7-dirty` |
| 双云正向 | `make docker-test-local` | 通过；client-a/b 均 TCP/UDP `SELFTEST-CLIENT-OK` |
| AUTH-001 错密码 | `docker compose run --rm --entrypoint sh -e TMPDIR=/tmp/wrong client-a -c 'mkdir -p /tmp/wrong; . /run/zz/test.env; zzselftest server:7000 "$ZZ_PIN" alice wrong-pw ch-a-01 ch-a-02'` | 预期失败：`login: E1001:` |
| AUTH-005 无授权 | 先建 carol，再用其连接 `ch-a-01` | 预期失败：`connect tcp channel: E2001:`；登录本身成功 |
| 负向脚本 | `scripts/e2e-negative.sh` | **12 passed, 0 failed**；AUTH-001/002/005/006/007(控制台)/009/010、CFG-002/004、FLT-001、FLT-004 全部复现预期结果 |
| 存量断流 | AUTH-007 hold 路径 | 控制台停用通道后客户端立即 `HOLD_CLOSED ... connection reset`；CLI `disable-channel` 不踢存量（已知缺口） |

当前运行栈：server `127.0.0.1:17000`（TCP+UDP）、控制台 `127.0.0.1:17001`、agent-a `18443`、agent-b `18444`；两条隧道均 QUIC，配置版本 2 已 ACK。

负向脚本已覆盖：AUTH-001/002/005/006/007(控制台)/009/010、CFG-002/004、FLT-001、FLT-004。仍需脚本化的矩阵：AUTH-003/004/008/011~013、CFG-001/003/005~013、FLT-002/003/005~009。已知红项：GUI-006（强制下线）、GUI-007（通道列表推送/周期刷新）、FLT-009 的 E4001 分支；FLT-001 首连可能先得到本地 reset，脚本已用 3 次重试；AUTH-008 删除通道尚未脚本化。

> 2026-11-26 的 ZZ + agent 专项复测与原型逐屏对照见 [`docs/zz-agent-test-record-2026-11-26.md`](zz-agent-test-record-2026-11-26.md)。
>
> 2026-11-28 控制台交互重构复测：`make test` / `go vet ./...` 通过，`make test-ui-console` **100/100 通过**。重构内容：flash 分级（成功/失败/中性）、表单失败服务端回渲染回填 + 字段级错误（通道表单与向导各步）、目标三路径（直存/提升确认卡/超 cap 指引卡）、状态徽标人话化（已生效/等待 agent 确认/配置漂移/已停用，版本对进悬停）、云详情改四标签（概览/白名单/安装与升级/命名与清理）且白名单为全平台唯一编辑处（chips + diff + 影响面 + 保存即下发 + 确认清空卡）、云登记改接入向导五步（每步独立落库、中断续接、出物料结果卡、等待上线轮询）、停用/启用与清理云改输名确认页、出物料与轮换身份结果不再走 flash 横幅。`ui/prototype.html` 已同步（S3/S4/S5/S6/S10/S11 重写，新增 W1–W5 向导屏）。已知红项清单（§4.4）未新增。
