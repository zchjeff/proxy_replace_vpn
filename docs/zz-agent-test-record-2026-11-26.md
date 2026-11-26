# ZZ 与 Agent 专项测试记录（2026-11-26）

本轮目标：对 `zz`（服务端 + 控制台）与 `zz-agent` 做一轮完整测试，记录过程与证据，并逐屏对照 `ui/prototype.html`，标记 **已实现 / 打折 / 缺失**。

## 1. 结论摘要

核心链路是通的：双云隧道、TCP/UDP 转发、配置签名与版本校验、控制台 RBAC/TOTP、通道预检、授权矩阵、告警合并、云登记与清理、一次性安装包、掉线重连与自动探测，均通过实测。

但对照原型仍有明确折扣，按严重程度排序：

> 2026-11-26 当晚已修复 D1/D2/D3/D4/D11/D13 及 `pending` 文案，并完成回归；修复明细与证据见 §8。下表保留原始发现的严重度，另加“状态”列。

| 级别 | 问题 | 影响 | 状态 |
| --- | --- | --- | --- |
| P1 | agent 重启后服务端重推同版本配置，被 agent 以 “rollback rejected” 拒绝，并产生 `agent_alarm` 假告警、状态短暂 degraded | 每次 agent 重启都会制造一次可避免的告警噪声，运维会误判 | ✅ 已修复 |
| P1 | CLI 进程修改通道/云后不会通知运行中的 TunnelMgr，`rebuild` 也不实时下发；CLI 生成的安装包同样不会启动探测循环 | CLI 运维路径下配置长期陈旧，直到下一次重连或控制台触发下发 | ✅ 已修复 |
| P2 | S9「系统状态」没有全局页；缺 ZZ 本体、CPU/内存、后端失败率、证书到期/轮换、全局「全部重新下发 / 连通性自检」 | 原型的统一运维面板基本未落地，能力分散在每云 agent 页 | ✅ 已补齐（§10） |
| P2 | S8 连接日志没有来源内网 IP，目标列永久为 `-`；数据模型里根本没存 client IP / target | 审计与排障信息缺失，无法回答“谁从哪台内网机访问了哪里” | ✅ 已修复 |
| P2 | S6 删除没有逐步执行结果，也没有客户端确认数（如 24/28） | 删除过程只有最终结果，无法判断哪些客户端尚未收敛 | ✅ 已补齐（§10，实测 1/2） |
| P3 | S3 YAML 导入 + diff 预览完全缺失；通道筛选没有“组”维度 | 批量迁移只能逐条手工建 | ✅ 已补齐（§10） |
| P3 | S5 没有「查看配置包」；会话“来源”列误显示云 ID；验签/白名单/持久化没有独立行 | 配置排障能力弱于原型 | ✅ 已补齐（§10） |
| P3 | S7 授权矩阵仍有「应用矩阵变更」保存按钮，与页面文案“没有保存按钮”矛盾 | 交互与原型不一致，误操作面更大 | ✅ 已补齐（§10） |
| P3 | S10 缺「探测可达」、接收人、agent 版本、复制等价命令；等待上线状态显示英文 `pending` | 出包流程比原型少一环可达性验证，文案不统一 | ✅ 已补齐（§10；云下拉仍按每云页） |
| P4 | S2 KPI 不可点击钻取；S1 无失败次数倒计时；S11 云 ID 允许 1 位（原型要求 2–8） | 体验/规范偏差 | ◐ KPI 已修复；S1/S11 仍存 |

---

## 2. 环境与基线

| 项 | 值 |
| --- | --- |
| 主机 | macOS arm64 |
| Go | go1.27.4 |
| Docker / Compose | 29.8.2 / v5.5.0 |
| Node | v24.21.0 |
| 代码版本 | 初测 `a83f932-dirty`（HEAD：`test(e2e): 新增控制台浏览器级UI自动化测试套件`）；修复后工作区为 `a83f932-dirty` + 未提交修复 |
| 工作区改动 | `.gitignore`（忽略 `.DS_Store`）、`scripts/selftest.sh`（测试端口参数化）、`e2e/console/support/paths.js`、`internal/{agent,config,server,store,console}` 修复、`docs/zz-agent-test-record-2026-11-26.md` |
| Docker 栈 | `zz-e2e`：server、agent-a、agent-b、backend-a、backend-b；宿主端口 17000 网关、17001 控制台、18443/18444 agent |

Docker Hub 不可达的历史问题仍在，Docker 联合测试使用 `Dockerfile.local` + 本机交叉编译的 linux/arm64 二进制。

---

## 3. 测试执行明细

### 3.1 静态检查与单元/集成测试

| # | 项目 | 命令 | 结果 |
| --- | --- | --- | --- |
| 1 | 静态检查 | `go vet ./...` | 通过 |
| 2 | 单元 + 集成 | `make test` | 通过（clientcore、config、console、integration、policy、server、store、transport） |
| 3 | 控制台 E2E | `node e2e/console/run.js` | **90 passed / 0 failed**，30.7s |

E2E 覆盖：S1 登录/TOTP、S2 总览、S3 通道列表、S4 新建/编辑/预检、S5 详情、S6 删除、S7 用户/授权、S8 日志、S9 agent 页、S10 安装包、S11 云登记，以及导航、404、重新下发。

### 3.2 真实进程 / Docker 全链路

| # | 项目 | 命令 | 结果 |
| --- | --- | --- | --- |
| 4 | 本机一体化自测 | `GW_PORT=27000 CON_PORT=27001 AGENT_PORT=28443 ECHO_TCP=29001 ECHO_UDP=29002 bash scripts/selftest.sh` | **ALL PASS**（21 条 PASS） |
| 5 | Docker 双云正向 | `make docker-test-local` | 通过；client-a/b 均 TCP + UDP `SELFTEST-CLIENT-OK` |
| 6 | 负向矩阵 | `scripts/e2e-negative.sh` | **12 passed / 0 failed** |

本机自测覆盖：服务端初始化、云/用户/组/通道/授权、真实 tar.gz 安装包、agent selfcheck、probe（QUIC/TCP 均按预期在认证层被拒）、控制台登录 + TOTP、S11 云登记与清理保护、S5/S4 页面、`agent show-config`、真实客户端 TCP/UDP 回显、错密码 E1001。

负向矩阵覆盖：AUTH-001/002/005/006/007/009/010、CFG-002/004、FLT-001、FLT-004。

### 3.3 Agent 专项

| # | 场景 | 结果 | 证据 |
| --- | --- | --- | --- |
| 7 | 隧道指纹探测 | 服务端 `zz probe` 对 agent 的 QUIC/TCP 均返回“可达但被拒”，指纹一致 | `logs/agent-wait-online.log` 同批探测 |
| 8 | agent 本机自检 | policy/cert/cap/sign-pubkey/zz-pin/state-dir/stored-config/listen 全部 ✓ | `logs/selftest-local.log` |
| 9 | 控制台改配置热下发 | 新增通道后 agent 20s 内拿到 v104，**存量连接未被断开** | `logs/agent-hotreload-console.log` |
| 10 | CLI 改配置热下发 | 服务端版本已 bump，agent 20s 内**未拿到**新配置；连接仍存活 | `logs/agent-hotreload.log` |
| 11 | agent 正常重启 | 隧道恢复，但同版本配置被拒并产生 `agent_alarm`（见 D1） | `logs/agent-restart-repro.log` |
| 12 | agent 被 KILL 后恢复 | 隧道先 down 后 up，配置 v94 应用成功，客户端 TCP/UDP 正常 | `logs/agent-kill-restart.log` |
| 13 | 等待上线探测 | 注册云 + 出包（死 endpoint）后，服务端约每 18s 拨号一次，35s 内 2 次；删除云后探测取消 | `logs/agent-wait-online.log` |
| 14 | 端口参数化 | `selftest.sh` 默认端口可用环境变量覆盖，便于与 Docker 栈并行 | 同上 |

> 说明：D1 的旧日志 `agent-restart.log` 因时序原因没有抓到拒绝行，**以 `agent-restart-repro.log` 为准**。第 10/11 项记录的是修复前的现场；修复后的复测见 §8。

---

## 4. 缺陷与风险清单

### D1（P1）agent 重启触发“同版本回滚拒绝”假告警

- 现象：`docker compose restart agent-a` 后，隧道建立成功，但 agent 记录
  `config push rejected version=106 ... version 106 not greater than current 106 (rollback rejected)`；
  服务端记录 `agent alarm cloud=a code=0`、`initial config push ... agent rejected config v106`。
- 结果：控制台“握手与拒绝”出现 `agent_alarm`；agent 状态短暂 degraded，随后又显示 online + v106。客户端仍可用（使用已存配置）。
- 根因：`TunnelMgr.Manage` 在每次重连后无条件调用 `PushLatest`，而 `PushLatest` 不判断“agent 已持有该版本”；agent 侧 `handleConfigPush` 要求版本严格递增，同版本视为回滚并告警。
- 建议：`PushLatest` 在 `agent.AppliedVersion == Latest.Version` 时跳过推送；或 agent 对“完全相同版本 + 相同 sha”按幂等 ACK 处理，不告警。
- 证据：`test-results/2026-11-26/logs/agent-restart-repro.log`

### D2（P1）CLI 变更不热下发 / CLI 出包不启动探测

- 现象：服务端运行中执行 `zz server admin add-channel ...` + `rebuild a`，版本从 96 提升，但 agent 20s 内配置不变；CLI 自己也提示 “running server will push on next push/reconnect”。同理 CLI 生成的安装包不会启动该云的 `Manage` 探测循环，需重启服务端或从控制台触发。
- 影响：用 CLI 做应急变更时，客户端拿不到新通道；新 agent 可能一直不自动上线。
- 根因：CLI 是独立进程，直接写库，没有与运行中的 TunnelMgr 通信。
- 建议：控制台与 CLI 统一走一个“变更 → 通知 TunnelMgr”的入口；至少让 `rebuild` 通过本地控制接口触发推送。
- 证据：`test-results/2026-11-26/logs/agent-hotreload.log`

### D3（P2）连接日志缺来源内网 IP 与目标

- 现状：`conns` 表只有 时间/账号/通道/云/目标/时长/上行/下行/结束原因；**目标列硬编码 `-`**，**没有来源 IP 列**。
- 数据层：`store.ConnLog` 只有 `ID/UserName/ChannelID/CloudID/StartedAt/EndedAt/BytesIn/BytesOut/CloseReason`，client 源地址与 target 根本没落库。
- 影响：无法按“员工内网机 → 目标”审计，S8 的核心列缺失。
- 建议：会话建立时把 `remote_addr`、`target` 写入 conn_logs；控制台补两列并支持筛选。
- 证据：`internal/store/store.go`（ConnLog/ListConns）、`internal/console/templates/conns.html`

### D4（P2）通道详情的“来源”列显示成云 ID

- `channeldetail.html` 的实时会话列 `来源` 绑定的是 `.CloudID`，不是客户端源 IP；语义错误，容易误导排障。
- 与 D3 同源：数据模型没有源 IP 可显示。

### D5（P2）删除通道没有逐步结果与客户端确认数

- 现状：4 步 stepper 在**执行前**就全部渲染为 `on`；执行后只显示一段结果检查列表。
- 原型要求：每步执行后逐步点亮，第 2 步展示“已确认 24/28”及未确认客户端列表。
- 影响：删除过程中无法判断收敛进度；允许带会话删除这一点已实现。
- 证据：`internal/console/templates/channeldelete.html`

### D6（P2）S9 全局运维面板缺失较多

- 未实现：全局“系统状态”页（现为每云 `/agent/{cloud}`）、ZZ 本体卡片（版本/活跃流/在线客户端/CPU/内存/控制面证书/HA）、后端失败率、agent 证书到期时间与轮换（无双指纹共存/观察期）、全局「全部重新下发」「连通性自检」。
- 已实现：每云 agent 状态、endpoint、指纹、配置版本/sha、uptime、RTT、streams/backends、fd/mem、最后上报、白名单 cap/allowed/ports、重新下发、注册 agent 表、握手告警、探测循环（15s，实测约 18s 一次）。
- 说明：`proto.Stats` 无 CPU/失败率字段，`store.Agent` 只有 `CertFP` 没有证书到期时间，因此这些不是“页面没画”，而是数据源也没有。
- 证据：`internal/console/templates/agent.html`、`internal/proto`、`internal/store/store.go`

### D7（P3）S3 YAML 导入与 diff 预览缺失

- 代码中没有任何 YAML 解析/导入/预览逻辑（grep 只命中 Go 的 `import`）。
- 通道筛选支持 搜索/云/状态，缺“组”维度。
- 已实现：正常/下发中/配置漂移/停用四种状态、行内详情/编辑/启停/删除、白名单 TOTP 提升。

### D8（P3）S5 配置页折扣

- 缺「查看配置包」按钮与下载已签名配置的能力。
- “配置与验签”只保留 期望版本/实际版本/一致性/agent，原型要求的“签名验证、目标白名单、持久化”没有独立行（部分被“保存前校验”卡片替代）。
- 已有：四个 tab、断开单会话、重新下发、授权对象、变更历史 before→after。

### D9（P3）S7 矩阵仍是保存式提交

- 页面副标题写“改动即时生效并留痕（没有保存按钮）”，实际是勾选后点「应用矩阵变更」。
- 原型要求逐勾选即时应用 + 确认弹窗。其余（平铺组、无嵌套、个人授权追加、派生权限、最多 2 张证书、禁用即踢会话）均已实现。

### D10（P3）S10 安装包流程折扣

- 缺失：「探测可达」、接收人、agent 版本展示、`agent_id` 在表单中的展示、「复制等价命令」。
- 表单是“每云页面内”，不是原型说的“云下拉选择”；结构可接受，但与原型不同。
- 等待上线状态在注册 agent 表里显示英文 `pending`，不是「等待上线」。
- 已实现：一次性 24h 链接、下载后归档删除、agent_id/指纹/manifest/过期时间、私钥销毁说明、CLI 与控制台共用 `signer.BuildAgentPackage` 底层。

### D11（P4）S2 KPI 不可钻取

- KPI 是普通 `div`，不是链接；点击“在线客户端”不能进入会话/客户端列表，点击“今日告警”不能进入告警 tab。
- 其余：30s 自动刷新、期望/实际版本、四层防护、最近变更、全部通道、告警处理备注均已实现；告警同源 10 分钟合并在 `Store.AddAlert` 中确认。

### D12（P4）细节偏差

- S1 登录失败 5 次锁 10 分钟已实现，但没有“剩余次数/倒计时”提示。
- S11 云 ID 正则为 `^[a-z][a-z0-9]{0,7}$`，允许 1 位；原型要求 2–8 位。
- ~~原型 S9 明确“不提供 SSH 直连 agent”，实现额外提供了 SSH 远程安装~~（**已关闭**：2026-11-26 装机改为镜像分发，SSH 远程安装整体移除——控制台不经 SSH 接触目标机，装机命令由运维手动执行；见 `docs/zz-test-automation.md` §4.4）。

### D13（P4）测试工具小问题

- `e2e/console/run.js` 对自定义 `ZZ_E2E_RESULTS` 相对路径处理不稳：`paths.resolve` 在初始化前执行，且目录不存在时 `fs.mkdir` 不兜底；使用绝对路径且预建工作目录可绕过。
- 服务端日志偶发 `unknown client control type=listen_ack` 告警，属噪声，不影响功能。

---

## 5. 原型逐屏对照

| 屏 | 原型核心要求 | 实现情况 | 判定 |
| --- | --- | --- | --- |
| S1 登录 | 独立管理员、强制 TOTP、员工不可登录、5 次锁 10 分钟、15 分钟空闲锁、无记住我、限流倒计时 | 除“倒计时”外全部实现；空闲锁/锁定有单测与 E2E | ✅ 基本实现（打折：倒计时） |
| S2 总览 | KPI 可钻取、agent/隧道期望版本、最近变更、告警 10 分钟合并、四层防护、30s 刷新 | 全部实现；KPI 已补链接（在线/会话→当前页会话表，通道→列表，告警→告警 tab） | ✅ 已实现 |
| S3 通道 | YAML 导入 + diff + 校验、云/组/状态筛选、四状态、行点详情、仅 443 入站 | 全部实现;YAML 先预览校验再写入,组筛选已补 | ✅ 已实现 |
| S4 新建/编辑 | 目标同时校验 CIDR+端口（越界拒绝）、保存后四步进度、无草稿、编辑不可改名称/云/ID、提端口需 TOTP+留痕 | 预检、不可变字段、TOTP、审计均正确；四步仍是静态图(同步请求无法流式),保存后直接显示下发版本 | ✅ 基本实现（打折：实时进度） |
| S5 详情 | 四 tab、会话含来源内网 IP、配置期望/实际+验签/白名单/持久化、查看配置包、停用断存量 | 四 tab/断开/重新下发/历史/来源 IP;配置表含版本/验签/白名单/持久化与最近 ACK;查看配置包返回签名 blob | ✅ 已实现 |
| S6 删除 | 四步反向收敛、逐步结果、客户端确认数 24/28、允许带会话、名称永久、软删 | 四步结果表逐条展示;第 2 步推送 channels_changed 并统计“N/M 已确认”;执行前仅第 1 步点亮 | ✅ 已实现（同步执行,完成后一次性展示） |
| S7 用户/授权 | 矩阵为主、勾选即时生效+确认、无保存按钮、用户列表只做人/组、派生权限、平铺组、最多 2 证书、禁用即断 | 勾选/取消即时落库并留痕,取消先确认并断该组存量会话,已移除保存按钮 | ✅ 已实现 |
| S8 日志 | 会话含时间/账号/通道/云/来源 IP/目标/时长/流量/结束原因、审计前后值、告警备注、CSV、90 天 | 来源 IP/target 已落库并在列表、详情、筛选、CSV 中展示；审计/告警/合并/保留期已实现 | ✅ 已实现 |
| S9 系统状态 | 全局页、每云 agent 卡片、ZZ 本体、失败率、证书到期/轮换、全局重下发/自检、探测生命周期 | 全局 `/system`:ZZ 本体(版本/流/在线/CPU/内存/控制面证书)、每云卡片、后端失败率、双指纹轮换(24h)、全局重下发/自检;HA 显示单实例 | ✅ 基本实现（打折：HA/控制面轮换） |
| S10 安装包 | 云下拉、探测可达、CIDR/端口、agent 版本/ID、接收人、复制命令、一次性 24h、等待上线 | 探测可达/接收人/agent_id+版本/复制等价命令/等待上线生命周期已补;仍是每云页而非云下拉 | ✅ 基本实现（打折：云下拉） |
| S11 云登记 | 列 id/显示名/账号/cap+allowed/agent/通道、注册校验、命名规则、删除保护/永久占用 | 全部实现；仅 ID 长度 1–8 与原型 2–8 有偏差 | ✅ 基本实现（打折：长度） |

### 对照结论

- **完成度最高**：S1、S4、S7、S11；功能与原型基本一一对应，差异主要是交互细节。
- **需要补功能**：S3（YAML 导入）、S5（查看配置包 + 源 IP）、S6（客户端确认）、S8（源 IP/目标字段）、S9（全局运维页与证书生命周期）、S10（可达性探测与出包字段）。
- **不是“没画页面”，而是数据源缺失**：S8 的源 IP/target、S9 的 CPU/失败率/证书到期，都要先补 proto/store，再补 UI。

---

## 6. Agent 专项结论

已验证：

- 隧道：QUIC 优先、TCP/TLS 回退；服务端指纹固定；错指纹/错 pin 均在认证层拒绝。
- 配置：签名校验、版本单调递增、ACK；控制台变更可实时下发且不断存量连接。
- 数据面：TCP 与 UDP 回显均通过；双云并行正常。
- 韧性：agent 被 KILL 后能恢复；配置版本前进时能正常应用。
- 探测：未上线 agent 约 15s 探测一次（实测间隔约 18s），删除云后停止。
- 自检：策略/证书/cap/签名公钥/ZZ pin/状态目录/已存配置/监听地址全部覆盖。

已知设计缺口（此前文档已列，本轮复现/确认）：

1. 服务端不主动发 `CHANNELS_CHANGED` / `FORCE_LOGOUT`，客户端依赖重连或本地刷新。
2. GUI 只做本地刷新，无周期性通道拉取；`RefreshChannels` 存在竞态。
3. E4001 分支几乎不可达。
4. ~~`deploy/install.sh.tmpl` 与安装包内 `install.sh` 不一致~~（**已关闭**：2026-11-26 装机改为镜像分发，install.sh 不复存在；物料解压即 compose 项目，镜像由 `docker/agent/Dockerfile` 构建）。
5. ~~CLI 变更不热下发~~（已在 §8 修复：TunnelMgr 每 3s 轮询配置版本，WatchAgents 每 10s 补登记 agent）。

---

## 7. 未覆盖 / 建议下一轮

- AUTH-003/004/008/011~013、CFG-001/003/005~013、FLT-002/003/005~009 的脚本化。
- 证书轮换/到期（当前无实现，无法测）。
- 控制面 HA、ZZ 本体资源指标（当前无实现）。
- 大规模并发（数百会话）下的 fd/内存与推送风暴。
- 真实阿里云环境（当前为本机 Docker + 回环 endpoint）。

---

## 8. 缺陷修复与回归（2026-11-26 晚）

### 8.1 修复内容

| 缺陷 | 修复 | 关键文件 |
| --- | --- | --- |
| D1 重启同版本假告警 | `PushLatest` 在 `AppliedVersion >= 目标版本` 时跳过推送，并用 `pushMu` + 隧道身份校验避免并发重推；`VerifyBlob` 允许同版本；agent 对「同版本 + 同 sha」幂等 ACK，不再告警；仅同版本不同内容才拒绝 | `internal/server/tunnels.go`、`internal/config/config.go`、`internal/agent/agent.go` |
| D2 CLI 变更不热下发 / 出包不探测 | 每条隧道起 `watchConfig`，每 3s 对比最新配置版本并按需推送；新增 `WatchAgents`，每 10s 补登记 agent 并启动探测循环 | `internal/server/tunnels.go`、`internal/server/server.go` |
| D3 S8 缺来源 IP/目标 | `conn_logs` 迁移 v7 增加 `source_addr`、`target`；会话建立时写入客户端远端 IP 与 target；连接列表、通道详情、筛选、CSV 全部展示 | `internal/store/store.go`、`internal/server/session.go`、`internal/console/templates/{conns,channeldetail}.html`、`pages_access.go` |
| D4 会话「来源」显示云 ID | 实时会话增加 `Source`，改绑客户端 IP，空值显示 `-` | `internal/server/session.go`、`internal/console/pages_console.go` |
| D11 KPI 不可钻取 | KPI 增加 `Href`，改为 `<a>`；在线/会话→当前页 `#live`，通道→`/channels`，告警→`/conns?tab=alerts` | `pages_console.go`、`dashboard.html`、`layout.html` |
| D13 测试工具与日志噪声 | `paths.js` 支持相对结果目录（以仓库根为基准）并自动创建；补 `listen_ack` 解码，仅失败时告警；`statusText` 统一 online/degraded/pending 文案 | `e2e/console/support/paths.js`、`session.go`、`console.go`、`agent.html`/`dashboard.html`/`clouds.html` |
| 附带加固 | 一次性安装包归档与 90 天日志原仅启动时清理，改为启动 + 每 6h 周期清理，避免含私钥归档长期堆积 | `internal/server/server.go`（`maintenance`/`purgeOnce`） |

回归测试新增：`TestVerifySameVersionReplayAccepted`；集成测试覆盖「同版本重放 ACK、旧版本回滚拒绝」。

### 8.2 回归结果

| 项目 | 结果 | 证据 |
| --- | --- | --- |
| 单元/集成 | `CGO_ENABLED=0 go test ./...` → **65 passed / 18 packages** | 本地输出 |
| 静态检查 | `go vet ./...` → 通过 | 本地输出 |
| 控制台 E2E | **90 passed / 0 failed**，33.0s；相对 `ZZ_E2E_RESULTS` 路径可写且只落在仓库根 | `test-results/2026-11-26/ui-console-bugfix/results.json` |
| Docker 双云 | `make docker-test-local` EXIT=0，两端 `SELFTEST-CLIENT-OK` | `logs/docker-test-local-bugfix.log` |
| agent 正常重启 | 仅 `tunnel up`，**无重推、无 rollback、无 agent_alarm** | `logs/agent-restart-after-fix.log` |
| agent 状态被清空重启 | 卷删除后重启，首推 v109 并 `config applied`，无回滚拒绝 | `logs/agent-wiped-state-restart.log` |
| CLI 改通道热下发 | `add-channel` + `rebuild a` 后版本 110，agent 约 1s 内 `config applied` | `logs/agent-cli-hotpush.log` |
| CLI 新增 agent 探测 | `add-agent` 后首个拨号在 5.6s 内出现（满足 10s 轮询） | `logs/agent-cli-add-agent-probe.log` |
| 连接日志落库 | 运行客户端后 DB 记录 `source_addr=192.168.107.5`、`target=backend-a:9001`，结束原因正常 | 本轮 SQLite 查询 |

修复后仍未处理的功能缺口已在第二轮补齐，见 §10。

---

## 9. 证据索引

| 文件 | 内容 |
| --- | --- |
| `test-results/2026-11-26/ui-console-zzagent/results.json` | 修复前控制台 E2E 90/90，30.7s |
| `test-results/2026-11-26/ui-console-bugfix/results.json` | 修复后控制台 E2E 90/90，33.0s |
| `test-results/2026-11-26/logs/selftest-local.log` | 本机一体化自测 ALL PASS |
| `test-results/2026-11-26/logs/docker-test-local.log` | 修复前 Docker 双云 TCP/UDP 正向 |
| `test-results/2026-11-26/logs/docker-test-local-bugfix.log` | 修复后 Docker 双云 TCP/UDP 正向 |
| `test-results/2026-11-26/logs/e2e-negative.log` | 负向 12/12 |
| `test-results/2026-11-26/logs/agent-hotreload-console.log` | 控制台热下发成功、存量连接不断 |
| `test-results/2026-11-26/logs/agent-hotreload.log` | 修复前 CLI 变更不热下发 |
| `test-results/2026-11-26/logs/agent-restart-repro.log` | 修复前重启同版本拒绝 + 假告警 |
| `test-results/2026-11-26/logs/agent-restart-after-fix.log` | 修复后重启无告警 |
| `test-results/2026-11-26/logs/agent-wiped-state-restart.log` | 无本地状态重启后首推成功 |
| `test-results/2026-11-26/logs/agent-cli-hotpush.log` | 修复后 CLI 变更约 1s 热下发 |
| `test-results/2026-11-26/logs/agent-cli-add-agent-probe.log` | 修复后 CLI 新增 agent 自动探测 |
| `test-results/2026-11-26/logs/agent-kill-restart.log` | KILL 后恢复 |
| `test-results/2026-11-26/logs/agent-wait-online.log` | 等待上线探测与 `pending` 文案 |
| `test-results/2026-11-26/logs/s6-s9-live.txt` | S6 真实客户端 1/2 确认;S9 轮换后旧证书重连成功 |
| `test-results/2026-11-26/ui-console-gaps-final/results.json` | 第二轮补齐后 E2E 98/98,50.9s |
| `test-results/2026-11-26/logs/docker-test-local-gaps-clean.log` | 第二轮干净卷 Docker 双云联调,两端 SELFTEST-CLIENT-OK |
| `docs/zz-test-automation.md` §9/§10 | 用例矩阵与上一轮记录 |

---

## 10. 原型功能补齐（2026-11-26 第二轮）

按原型差距顺序补齐 S3 / S5 / S6 / S7 / S9 / S10,并逐项回归。

| 缺口 | 实现 | 关键文件 | 验证 |
| --- | --- | --- | --- |
| S3 YAML 导入 | 支持 `channels:` 列表或裸列表;解析 → 逐行校验(前缀/云/目标 CIDR+端口/组存在/时间段) → 差异预览(新增/更新/无变化/错误) → 确认后写库并重建受影响云;不直接写库 | `internal/console/channel_import.go`、`templates/channelimport.html`、`channels.html` | Go 单测 2 个;E2E 导入新增 + 越界拒绝 |
| S3 组筛选 | 通道列表增加“组”下拉,按组授权过滤 | `pages_console.go`、`channels.html` | E2E 冒烟 |
| S5 查看配置包 | `GET /channel/{cid}/bundle` 原样返回该云最新签名 blob,带版本/sha/签名头 | `channel_bundle.go` | E2E 校验 200 + `X-ZZ-Config-Version` + sha |
| S5 验签明细 | 配置 tab 增加版本/签名验签/目标白名单/持久化四行 + 最近 ACK + 查看配置包 | `channeldetail.html` | E2E 页面断言 |
| S6 逐步结果 | 执行前仅第 1 步点亮;执行后按 1-4 步表格展示动作/影响面/结果;第 2 步推送 `channels_changed` 并统计 `N/M 已确认`,未确认列入待跟进 | `pages_console.go`、`templates/channeldelete.html`、`internal/server/{server,session}.go`、`internal/clientcore/{clientcore,local}.go`、`proto` | Docker 真客户端实测删除 ch-a-01 返回 `1/2 已确认,1 台待跟进` |
| S7 矩阵即时生效 | 每个单元格独立表单,勾选即 POST `/grants/toggle`;取消先确认并断开该组存量会话;删除「应用矩阵变更」 | `pages_access.go`、`templates/grants.html` | Go 单测 toggle 入库/撤权;E2E 勾选与取消 |
| S9 全局系统状态 | 新增 `/system` 与导航;ZZ 本体(版本/uptime/活跃流/在线客户端/CPU/内存/控制面证书/HA)、每云 agent 卡片(期望 vs 实际/RTT/stream/fd/mem/后端失败率/白名单/证书到期)、安装包与上线表、四层防护、告警、证书卡;全局「全部重新下发」「连通性自检」 | `internal/console/system.go`、`templates/system.html`、`internal/server/server.go`、`internal/store/store.go`(v8)、`internal/proto`、`internal/agent` | E2E `/system` 与全局重下发;失败率字段由 agent 统计上送 |
| S9 证书轮换 | agent 证书到期入库;重新出包自动保留旧指纹 24h;隧道拨号接受新旧任一指纹;页面显示旧指纹与到期 | `store` v8、`transport`(VerifyPeerPins/ServerPins)、`tunnels.go`、`signer.go`、系统页 | Docker: 轮换后 DB `prev_cert_fp/prev_cert_until` 正确;重启旧 agent 仍 `tunnel up`(2048 旧证书通过) |
| S10 探测可达 | agent 页 endpoint 旁「探测可达」,双栈 Probe 并核对登记指纹 | `pages_console.go`、`agent.html` | E2E 死地址返回不可达且留在原页 |
| S10 出包字段 | 接收人留痕、agent_id/agent 版本展示、复制等价安装命令、等待上线 15s→5min 说明 | `agent.html`、`pages_console.go` | E2E 页面断言 |

### 10.1 第二轮回归

| 项目 | 结果 | 证据 |
| --- | --- | --- |
| 单元/集成 | `CGO_ENABLED=0 go test ./...` → **67 passed / 18 packages** | 本地输出 |
| 静态检查 | `go vet ./...` → 通过 | 本地输出 |
| 控制台 E2E | **98 passed / 0 failed**,50.9s(新增 12-gaps 6 例、冒烟补 `/system` 与 `/channels/import`) | `test-results/2026-11-26/ui-console-gaps-final/results.json` |
| Docker 双云 | `make docker-test-local` EXIT=0,两端 `SELFTEST-CLIENT-OK` | `test-results/2026-11-26/logs/docker-test-local-gaps.log` |
| S6 真客户端确认 | 真实客户端 listening ch-a-01,删除后控制台显示 `1/2 已确认,1 台待跟进(离线/旧版本,不阻塞删除)` | 本轮控制台响应与 Docker 日志 |
| S9 双指纹轮换 | 轮换后旧 agent 重启仍 `tunnel up`,无指纹拒绝;DB 旧指纹窗口 24h | 本轮 `docker compose logs server` |
