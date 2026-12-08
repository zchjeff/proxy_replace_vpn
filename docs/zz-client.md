# ZZ 员工客户端(C1–C8)

客户端是普通员工唯一的入口,不暴露 agent/后端地址,只在本机开监听端口。

## 登录

- 服务器填 ZZ 内网地址,指纹填 ZZ 控制面证书 SHA-256。
- **无预置且本机未配置时,首次启动先进入「配置服务器」页**(CI/GitHub Actions 构建没有安装包预置):填服务器地址与指纹,校验通过并写入 `client.yaml` 后才进入登录页;之后启动直接登录。
- 首次登录自动生成 Ed25519 设备密钥并向 ZZ 申请设备证书;每账号证书上限由服务端配置(`server.yaml` 的 `client_cert_quota`,默认 3 张,覆盖 win/mac GUI + Linux CLI 各一台),超限后换机需管理员在控制台吊销旧证书。
- 记住账号只保存账号,不保存密码。

## 预置与分发

- 发布安装包时用 `make build-gui ZZ_DEFAULT_SERVER=10.0.0.8:7000 ZZ_DEFAULT_PIN=<64位hex>` 把服务器地址与指纹编进 `zz-gui`(-ldflags `-X`)。
- 登录页读取优先级:**本机 `client.yaml` > 安装包预置 > 空**。指纹已配置时折叠为摘要行(服务器地址 + 「✓ 指纹已配置 / ✓ 指纹已预置」),点「更换」展开后才可改服务器与指纹;自填值永不被预置覆盖。
- 预置来源会写进 `client.yaml`(`server_addr_from_preset` / `server_pin_from_preset`):员工没手改过的预置值,升级到新预置包时自动跟随;手改过的值保持优先。老配置没有这两个标记时按手填处理,预置不一致会默认展开,并提供「使用安装包预置」一键切换。
- 预置只影响默认值,不改变校验:握手仍严格比对指纹。换证后把新指纹告知员工,在登录页点「更换」手填,或重发安装包。
- 安装包不含任何用户专属内容;员工账号在首次登录时自动签发设备证书。控制台「用户 → 编辑 → 下载接入配置」可生成该员工的纯文本接入说明(服务器地址、两种指纹形态、安装包下载地址、三步操作);配置了 `console.client_download_url` 时下载地址就是该外链(如 GitHub Release 页),未配置则指向控制台 `/download` 并附带发布目录里各安装包的文件名与 sha256。
- 多端安装包在各自平台原生构建(Fyne/cgo 不能交叉编译):macOS `make package-macos`、Windows `make package-windows`、Linux `make package-linux`;产物连同 `SHA256SUMS` 上传到 `server.yaml` 的 `console.client_release_dir`,控制台 `/download` 列出并下载;或只发布到 GitHub Release,把 `console.client_download_url` 指向该页面。
- Linux 无头 CLI 走独立打包:纯 Go 可交叉编译(不受 Fyne/cgo 限制),`make build-client-linux` 交叉出 amd64/arm64 二进制,`make package-client-linux` 在 Linux 上产出 deb 与 RPM(内含用户级 systemd 单元);预置注入与 GUI 同源(`PRESET_LDFLAGS`,同一组 `ZZ_DEFAULT_*` 变量)。自更新清单 `latest.json` 的 `linux/amd64`、`linux/arm64` 键指向 zz-client 包,与 GUI 共用同一发布流程与 `SHA256SUMS`。

## 主窗口

- 状态栏:在线状态、可用通道数/监听数、RTT;断线时显示第几次重连、倒计时和原因。
- 通道按云分组,支持搜索;每张卡显示本地 `127.0.0.1:端口`、协议、会话数和实时速率。
- 高危通道(名称或 channel_id 含 `ssh`/`jump`)默认不自动启用。
- 「全部启用」跳过高危通道;「全部停止」关闭全部本地监听;「立即重试」跳过重连退避。

## 通道详情

点通道卡片「详情」:

- 显示本地映射地址 `127.0.0.1:端口` 并一键复制;不猜测后端服务,不生成 MySQL/JDBC 等
  连接串模板(后端具体是什么服务由该通道自身协议决定)。
- 「测试本地端口」只检查本地监听端口是否可连;不接触真实后端。
- 「端口冲突?换一个」按设置里的端口范围重新分配,并提示把客户端连接改到新端口。

## 设置

- 主/备服务器、服务器指纹、账号、记住账号;主服务器不可达时自动尝试备用地址。
- 开机自启:macOS 写入 `~/Library/LaunchAgents/io.zz.desktop.plist`;其它平台暂只保存设置。
- 启动时恢复上次启用的通道(新通道默认不启用,首次需手动开启)、界面刷新间隔(1–10 秒)、本地端口范围(默认 13000–13999)。
- 显示设备证书序列号/有效期、设备指纹、版本、日志目录。

## 诊断与权限变更

- 诊断面板保存最近 500 条时间线(登录、连接、断开、重连、错误、强制下线),可复制或导出到日志目录。
- 账号禁用/设备证书吊销/授权撤销时,ZZ 推送强制下线:客户端立即停止全部监听、断开存量、回到登录页并显示原因。
- 普通断线不会退出:客户端保留本地监听端口,按 3s→10s→30s→60s 退避重连,恢复后继续转发。

## Linux 无头 CLI(zz client)

Linux 员工端不依赖桌面环境,用 `zz client` 子命令(安装包名 `zz-client`);与桌面 GUI 共享
`clientcore` 内核与 `clientconfig` 配置语义,但 **state 目录独立**(CLI 用 `~/.config/zz-cli`,
GUI 用 `~/.config/zz`),两种形态在同一台机器可并存、互不干扰。`--state-dir` 参数与
`ZZ_STATE_DIR` 环境变量可覆盖目录位置(内含 `client.yaml`、`state.json`、`device.crt/key`
与 IPC socket)。

安装与常驻(deb/RPM 包内已带用户级 systemd 单元):

```bash
sudo dpkg -i zz-client_<版本>_<架构>.deb        # RPM 同理:rpm -Uvh zz-client-<版本>.<架构>.rpm
systemctl --user enable --now zz-client         # 用户级服务,随登录启动
loginctl enable-linger $USER                    # 未登录会话也保持常驻(按需)
```

子命令(用法详见 `zz client` 无参输出):

| 子命令 | 说明 |
| --- | --- |
| `setup` | 写入服务器地址/指纹(`--server`、`--pin`,可选 `--alt-server`、端口范围等) |
| `login` | 交互式输入密码(x/term 免回显;管道读一行);首登注册设备证书,登录态落 `state.json` |
| `run` | 前台守护:恢复上次启用的通道并转发;`SIGTERM` 优雅退出 |
| `status` / `channels` | 查看连接状态与通道表(`--json` 供脚本消费) |
| `enable` / `disable <通道ID…>` | 启停通道;daemon 运行时经 IPC 实时生效,否则改配置下次 `run` 生效 |
| `logout` | 退出登录并清除本机登录态(设备证书保留,重签可复用) |
| `update check` / `download` | 自更新:检查提示;下载经 sha256 校验后**只打印** `dpkg -i` 等安装命令,不自动执行 |

- 与 GUI 同语义的部分:启动时恢复「上次启用 ∩ 当前有权限」的通道(新通道默认不启用)、
  恢复不过滤高危(高危=名称或 channel_id 含 `ssh`/`jump`)、断线退避重连 3s→10s→30s→60s、
  端口范围默认 13000–13999。
- IPC:daemon 在 state 目录的 `zz-cli.sock` 上监听(0600),`status`/`channels`/`enable`/
  `disable`/`logout` 对运行中的 daemon 实时生效;高危通道 enable 时会打 ⚠ 提示但仍执行
  (CLI 不提供「全部启用」,避免一键放开高危面)。
- 退出码契约(`run`):`0` 正常停止;`1` 暂时性错误(网络抖动等,可自动重启);
  `78` 需人工干预(未配置/未登录/认证失效/已登出)——systemd 单元据此
  `RestartPreventExitStatus=78`,其余非零按 `Restart=on-failure` 自动拉起。
- 自更新与 GUI 共用更新源(`update_url` / `update_github_repo` / `update_mirror`,配置在
  CLI 自己的 `client.yaml`);CLI 的 `download` 不调起安装器,只下载校验并打印安装命令。

## 自动化 UI 测试

GUI 用 Fyne 自带 test driver 离屏构建真实控件树,不需要显示器;客户端内核由假实现
(`clientAPI`)替身,不拨号、不写用户配置。`ZZ_STATE_DIR` 可把配置/状态目录指到临时目录。

```bash
make test-gui            # = go test ./internal/gui -race -count=1
```

覆盖 C1–C8:登录校验(缺字段/坏指纹/登录失败)、主窗口状态条与通道卡(分组/搜索/启停)、
连接详情(本地端口真连测试、不生成连接串模板、不泄露后端)、设置(端口范围校验、保存生效、重签)、
诊断(时间线/导出)、强制下线(停监听并回登录页)、托盘三态图标。CI 在 macOS 与
Windows 的 GUI job 里各跑一次;无头 Linux 上 Fyne 原生构建依赖 X11/GL,不作为门槛。

## 客户端自更新

员工端支持「提示后更新」:只提示、由用户确认,不静默安装、不提权。

- 更新地址来自配置 `update_url`(见 `ClientConfig.UpdateURL`);为空时回落安装包内置的
  `defaultUpdateURL`。打包时用 `make build-gui ZZ_DEFAULT_UPDATE_URL=<控制台对外基址>` 预置。
- 也可配置 `update_github_repo: <owner>/<repo>`(见 `ClientConfig.UpdateGitHubRepo`),直接从
  该公开 GitHub 仓库的**最新正式版**取更新:清单取
  `https://github.com/<owner>/<repo>/releases/latest/download/latest.json`,安装包取
  `.../releases/latest/download/<名字>`。非空时优先于 `update_url`,且只支持正式版(忽略 beta 通道)。
  要求该 Release 里已上传 `latest.json` 与各平台安装包(发布流水线已生成)。
- 可配置 `update_mirror: <前缀>`(见 `ClientConfig.UpdateMirror`)给 GitHub 安装包下载加速。
  它是一个**加速前缀**(类似 ghfast.top),拼在完整 GitHub 下载地址前面,而不是替换域名的镜像站:
  例如前缀 `https://ghfast.top/` 时,安装包地址变成
  `https://ghfast.top/https://github.com/<owner>/<repo>/releases/latest/download/<name>`。
  加速**只作用于安装包大文件下载,且失败自动回退直连**;`latest.json` 清单始终直连 GitHub 获取,
  两条下载路径都按清单里的 `sha256` 校验,前缀无法篡改校验基准。打包可用
  `make build-gui ZZ_DEFAULT_UPDATE_MIRROR=https://ghfast.top/` 预置默认值(员工可在设置里改或清空)。
- `update_url` 与 `update_github_repo` 都为空时,回落到源码内 `clientconfig.BuiltinUpdateGitHubRepo`
  (默认 `zchjeff/proxy_replace_vpn`),因此不带参数打包也开箱可检查更新;私有化部署可用
  `-ldflags -X zz/internal/clientconfig.BuiltinUpdateGitHubRepo=<owner/repo>` 覆盖,置空则关闭兜底。
- 「设置 → 软件更新」可直接编辑「更新地址 / GitHub 仓库 / 下载加速源」,保存后写入 `client.yaml`;
  「自动检查更新」(默认开)控制登录后是否静默检查一次。未配置更新源时「检查更新」置灰并提示。
- 「设置 → 软件更新」:选择稳定版/测试版,点「检查更新」。客户端向
  `<update_url>/updates/latest.json?channel=stable|beta` 取清单,按当前 `GOOS/GOARCH` 选包,
  版本比当前新才提示。
- 确认更新后,下载安装包(控制台源 `<update_url>/updates/file/<name>`;GitHub 源经下载加速源前缀优先、
  失败回退直连,见上文 `update_mirror`)到临时目录,按清单里的 `sha256`(和 size)
  校验通过才调用系统安装器(`open` / `start` / `xdg-open`)。有通道正在监听时先提示停止再装。
- 二进制走服务端公开只读端点,不需要登录;`latest.json` 由发布流水线生成,随安装包一起发布。
- 平台均未签名/公证:Windows 走 `setup.exe` 覆盖安装、macOS 走 `.pkg` 覆盖安装,均由用户在系统
  安装器里确认;覆盖安装不会动 `os.UserConfigDir()/zz` 与客户端状态目录,配置与登录态保留。