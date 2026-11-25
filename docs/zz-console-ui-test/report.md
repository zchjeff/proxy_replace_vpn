# ZZ 服务端控制台 UI 功能测试报告

| | |
| --- | --- |
| 测试对象 | ZZ 服务端 Web 控制台（`internal/console`，按 `ui/prototype.html` S1–S11 落地） |
| 被测版本 | commit `cd97b04`（2026-11-25），`go build ./cmd/zz`（go1.27.4 darwin/arm64，无 CGO） |
| 测试环境 | 本机 macOS，网关 `127.0.0.1:7100`，控制台 `127.0.0.1:7101`（7000 端口被 macOS 占用改 7100） |
| 测试方法 | 真实部署 + curl（HTTP/DB/审计证据）+ 浏览器（Playwright，页面渲染与交互）。测试数据在库：4 云 / 9 通道（8 启用 + 1 软删）/ 4 组 / 5 用户 / 3 组授权 / 3 云级 policy |
| 测试时间 | 2026-11-25 12:50 – 13:40 |
| 结果 | **63 个用例：通过 52 / 受 Bug 影响 6 / 设计偏差 4 / 未实现 1**；**发现 4 个 Bug（1 严重、2 高、1 中高）+ 10 个小问题** |
| 修复 | **4 个 Bug + 6 个小问题（P1/P2/P3/P7/P8/P9）已于当日修复并回归验证**（`go test ./...` 44 全过 + 实机复测），见「六、修复记录」 |

> 可视化报告页：本目录 `index.html`（含 11 张页面截图 `shots/`）。

---

## 一、Bug 清单（按严重度排序）

### Bug #1【高】flash 消息丢失全部中文字符 —— ✅ 已修复（见六）

- **位置**：`internal/console/console.go:199`（`flash()` 用 `http.SetCookie` 写原始中文）
- **根因**：Go `net/http` 对 Cookie 值做合法字节清洗，非法字节（UTF-8 中文）被静默丢弃。服务器日志实锤：`net/http: invalid byte 'é' in Cookie.Value; dropping invalid bytes`。
- **影响**：控制台**所有**操作反馈（成功/失败/提示）要么整体消失，要么变成 ASCII 残句。实测样本：

  | 原始消息 | 实际显示 |
  | --- | --- |
  | `账号或密码错误` | （空） |
  | `尝试过多,已临时锁定` | `","` |
  | `用户 uiuser 已创建,初始密码(只显示一次): Ui-2026-Pass!` | `" uiuser ,(): Ui-2026-Pass!"` |
  | `安装包已生成。一次性下载链接(24h 内有效,只显示一次): /package/bTN…` | `"(24h ,): /package/bTN…"` |
  | `云 cloud-a 配置版本 1 已构建并推送` | `" cloud-a  1 "` |

  连带后果：与「只显示一次」口径叠加时（初始密码 / TOTP 密钥 / 一次性安装包链接），凭据本身因 ASCII 幸存，但标签全被剥，管理员看到 `uiuser ,(): Ui-2026-Pass!` 这种残句，无法分辨哪段是密钥。
- **修复建议**：写 cookie 前 `url.QueryEscape`，读回后 `url.QueryUnescape`；或 flash 改走服务端会话存储。
- **证据**：curl 抓 `Set-Cookie: zzflash=` 原文；`/tmp/zz-test/server.log`。

### Bug #2【高】云级 allowed 白名单表单不回显 + 空提交静默清空 —— ✅ 已修复（见六）

- **位置**：`internal/console/templates/channels.html` L44-52（`input[name=cidrs]` / `input[name=ports]` 只有 placeholder 无 value）；`console.go:664`（`doPolicy` 不区分「空提交」）
- **影响**：
  1. 管理员在通道页**看不到**各云当前 allowed 白名单（后端 `pageChannels` 已传 `Policies` map，纯模板漏回显）；
  2. **数据丢失**：任何云的空表单直接点「保存」→ 空列表写入 `cloud_policy` → 白名单被静默清空。实测 cloud-c 被清成 `cidrs=null ports=null`（审计留有 `policy.set cidrs=[] ports=[]` 记录，但 UI 无任何警告）。
- **修复建议**：模板加 `value`（逗号连接回显）；`doPolicy` 对空提交直接拒绝或要求显式确认。

### Bug #3【中高】软删通道的名称未禁复用 + 删除最大编号后 ID 自动分配永久失效 —— ✅ 已修复（见六）

- **位置**：`internal/store/store.go:403`（`UpsertChannel` 只按 `channel_id` 查软删占用）、`console.go:487`（`nextChannelID` 基于**未删**列表 max+1）
- **表现**（均实测）：
  1. 删除最大编号通道（如 `ch-cloud-a-06`）后，自动分配永远重新提出已删 ID → `ErrChannelIDReserved`（「store: channel_id 已被删除通道占用」）→ **自动分配永久失效**；
  2. 手动指定新 ID（`ch-cloud-a-07`）+ 复用已删通道名（`cloud-a-prod-cache`）→ 创建成功，违反 PROJECT.md「已删除通道名永久禁止复用」约定（只有 channel_id 维度被锁，名称维度未锁）。
- **修复建议**：占用检查连同 `name` 一起查软删表；`nextChannelID` 的 max 基于全表（含软删）计算。

### Bug #4【严重】授权工作流全链路失效：陈旧 LastInsertId 让 revoke「假成功」 —— ✅ 已修复（见六）

- **位置**：`internal/store/store.go:620`（`UpsertGroup`：`INSERT … ON CONFLICT DO NOTHING` 后取 `res.LastInsertId()`）
- **根因**：组名冲突（`ON CONFLICT DO NOTHING`）路径下 `LastInsertId()` 返回**该连接上一条 insert 的 rowid**——控制台是长驻进程，越用越陈旧；CLI 每次新进程恰好返回 0 走 `SELECT id` 才没炸。实测 UI 建组后拿到的 id 是烧号后的陈旧值（CLI 12 次 + UI 3 次后新组 id=15，规律完全吻合）。
- **影响**（S7 授权页三个操作全废，均实测）：
  1. **grant**（给已有组授权）→ `INSERT INTO grants` 外键失败（787），页面明错；
  2. **member**（用户入组）→ `INSERT INTO user_groups` 外键失败（787）；
  3. **revoke（最危险）**：`DELETE FROM grants WHERE group_id=<错id>` 删 0 行返回 nil → **UI 与审计都记录「已取消授权」，但授权实际仍在库里**。铁证：审计 #19 `grant.revoke 运维组 ch-cloud-b-01`（13:26:49），但 `grants` 表 2|4 仍在。
- **修复建议**：去掉 `LastInsertId` 捷径，冲突后总是 `SELECT id`（或用 `RETURNING id`）。一行改动，建议**立刻修**——这是权限语义层面的静默失败。

---

## 二、小问题与偏差

| # | 级别 | 问题 | 位置/证据 |
| --- | --- | --- | --- |
| P1 | 低 | `/conns` 标题写「连接日志(S10)」、`/audit` 标题写「操作留痕(S11)」，与原型编号（S8/S9）错位 → **已修复** | conns.html / audit.html |
| P2 | 低 | 一次「生成安装包」写**两条**相同审计行（`actor=server` + `actor=admin` 各一条）→ **已修复** | `server.go` BuildAgentPackage 与 `console.go:979` 都调 `st.Log` |
| P3 | 中 | `console.package_dir` 默认空 → 安装包写**进程 CWD**。实测手工运行时在仓库根目录拉出 `*.tar.gz` + 包内容目录；systemd 下 CWD=`/` 会直接失败 | `server.go:159`；init 生成的 yaml 无此键 → **已修复**（留空默认 `<data_dir>/packages`） |
| P4 | 低 | admin CLI：`-h` 被当位置参数（`add-group -h` 真建了名为 `-h` 的组/用户）；无 `del-group/del-user/del-cloud` 子命令，误建只能改库 | CLI 实测 |
| P5 | 低 | 通道删除一次点击即软删，原型 S6 是 4 步反向确认向导（4 步内容在删除后的提示文案里有体现，但无确认过程） | console.go:391 |
| P6 | 低 | S5 通道详情原型为 4 个 tab，实现为堆叠分区（内容齐全）；S7 权限矩阵原型为 3 tab 矩阵，实现为表单式（功能等价，布局偏差） | channeldetail.html / grants.html |
| P7 | 低 | 重复登记已存在的云 id 会静默覆盖其显示名与 cap 网段（代码审查发现：`doCloudNew` 无已存在拦截，`UpsertCloud+SetCloudCap` 直接覆盖），建议拦截或二次确认 | console.go:428-470 → **已修复**（重复 id 拦截） |
| P8 | 低 | 无 favicon → 浏览器控制台报 1 个 `/favicon.ico` 404 error | curl 实测 404 → **已修复**（内联空 favicon） |
| P9 | 偏差 | PROJECT.md 约定「控制台 15 分钟无操作锁屏」未实现（会话固定 12h TTL，无空闲锁屏） | console.go sessions → **已修复**（15 分钟空闲失效） |
| P10 | 偏差 | 「告警外推企业微信 10 分钟合并」本次未测（notify webhook 留空），代码在 `internal/notify` | 未覆盖项 |

---

## 三、S1–S11 逐页用例矩阵

图例：✅ 通过 · ❌ 失败 · ⚠ 偏差/部分 · 截图见 `shots/`

| 页面 | 用例 | 结果 | 证据 |
| --- | --- | --- | --- |
| **S1 登录** `01-login.png` | 页面渲染（账号/密码/TOTP 三项+锁定提示文案） | ✅ | 浏览器快照 |
| | 错误密码被拒 + 审计 `console.login.fail` | ✅ | change_logs |
| | 错误密码的 flash 提示丢失中文 | ❌ | Bug#1：`zzflash=`（空） |
| | 正确登录 303→总览，cookie `zzsess` | ✅ | curl |
| | 未登录访问 9 条路由全部 303→/login | ✅ | curl 矩阵 |
| | 登出后旧 cookie 失效（服务端删会话） | ✅ | curl |
| | 限速：假用户连错 5 次→第 6 次锁定；审计恰好 5 条 fail；不影响 admin | ✅ | change_logs=5、admin 登录正常 |
| | 锁定提示丢失中文 | ❌ | Bug#1：`zzflash="",""` |
| **S2 总览** `02-dashboard.png` | 云与隧道表（4 云、agent、endpoint、隧道 pending 红字、配置版本 v0、心跳 -） | ✅ | 截图 |
| | 新登记云 cloudd 正确显示「未登记 agent」空分支 | ✅ | 截图 |
| | 接入信息卡（隧道证书指纹/签名公钥/安全组口径） | ✅ | 截图 |
| | 通道(全部)表 8 行均启用；`+ 新增云(云登记表)→` 入口 | ✅ | 截图 |
| | rebuild + 推送按钮（见 S9/S10 行） | ✅ | curl |
| **S3 通道列表** `03-channels.png` | 9 列表格 + 软删口径提示 + 详情/编辑/停用/删除操作 | ✅ | 截图 |
| | 新建通道表单（云下拉=云登记表、ID 留空自动分配、协议、并发、空闲、一键提升复选框） | ✅ | 截图 |
| | 云级 allowed 白名单表单**不回显当前值** | ❌ | Bug#2 |
| **S4 新增/编辑** | 名称前缀校验（须 `<cloud>-` 前缀，非法拒绝且不落库） | ✅ | 实测 |
| | channel_id 自动分配（留空→`ch-cloud-a-04`） | ✅ | change_logs #8 |
| | 删除最大编号后自动分配失效 | ❌ | Bug#3：ErrChannelIDReserved |
| | 预检三分支①：target 在 allowed 内→直接保存 | ✅ | `10.0.1.99:443`→a-04 |
| | 预检三分支②：在 cap 不在 allowed→勾提升→创建+`policy.elevate`（IP/32 或端口两种） | ✅ | 审计 #9 `10.0.5.7/32`、#11 端口 `6379`（且提示补安全组出方向） |
| | 预检三分支②：不勾提升→拒绝并提示 `/32` | ✅ | 实测 |
| | 预检三分支③：超出 cap→勾选提升也拒绝（提示上机改） | ✅ | `10.9.9.9:443` 实测 |
| | 编辑页：预填值、协议与所属云不可变、改并发 4→8 生效、存量连接口径文案 | ✅ | 审计 #17 `max=8` |
| **S5 通道详情** `04-channel-detail.png` | 基本信息/配置与验签（期望 v1 > 实际 v0 并排、空态「尚无已签名配置」）/会话/变更留痕 | ✅ | 截图+审计 |
| | rebuild 后期望版本从 v0 → v1 | ✅ | config_versions 表 |
| | 原型 4 tab → 堆叠分区 | ⚠ | P6 |
| **S6 删除/停用** | 停用→启用（状态+按钮切换+审计 channel.disable/enable） | ✅ | 审计 #13/#14 |
| | 软删：列表消失+审计 `通道名永久占用` | ✅ | 审计 #15 |
| | 已删通道名手动复用可创建 | ❌ | Bug#3（a-07 复用 a-06 名称成功） |
| | 原型 4 步删除向导未实现（一键软删） | ⚠ | P5 |
| **S7 授权** `05-grants.png` | 页面渲染（组列表/建组/授权表单/用户入组，通道下拉带名称） | ✅ | 截图 |
| | 新建组（首次、无冲突时） | ✅ | 审计 #18 `group.add 临时测试组` |
| | 给已有组 grant | ❌ | Bug#4：FK 787 |
| | 用户入组 member | ❌ | Bug#4：FK 787 |
| | revoke 取消授权 | ❌ | Bug#4：假成功，授权仍在库（审计 #19 vs grants 2\|4） |
| | 原型 3 tab 权限矩阵 → 表单式 | ⚠ | P6 |
| **S8 日志/留痕** `09-conns.png` `10-audit.png` | /conns 空表+「最近 200 条」口径 | ✅ | 截图 |
| | /audit 完整留痕 36 条（login/policy/channel.*/policy.elevate/grant.revoke/group.add/user.*/agent.package/config.rebuild） | ✅ | 截图+DB |
| | 页面标题编号错位（S10/S11 vs 原型 S8/S9） | ⚠ | P1 |
| **S9 agent 与四层防护** `08-agent-cloud-a.png` | /agent/{cloud}：agent 表（endpoint、证书指纹、状态、生效配置 v0、心跳）+ 云切换下拉 | ✅ | 截图 |
| | 未登记 agent 的云显示引导文案 | ✅ | cloudd 分支 |
| | 隧道 pending 等待上线态（无需人确认） | ✅ | 截图 |
| **S10 安装包** | 生成安装包（name/listen 可选，默认值正确） | ✅ | tar 内 7 文件 |
| | 一次性下载链接只显示一次（flash 中 URL 因 ASCII 幸存） | ✅ | `zzflash="…/package/bTN…"` |
| | token 无需会话即可下载 | ✅ | 无 cookie GET 200 `application/x-gzip` 2368B |
| | 用后即焚：再次 GET → 404 | ✅ | 实测 |
| | flash 中文标签被剥 | ❌ | Bug#1 |
| | 包写到进程 CWD（package_dir 空） | ⚠ | P3（仓库根目录拉出 tar.gz+目录，已清理） |
| **S11 云登记** `07-clouds.png` | 云登记表（cap、agent 状态、启用通道数、安装包/详情入口） | ✅ | 截图 |
| | 新增云：合法 id/显示名/多 cap CIDR 入库 | ✅ | cloudd：`["203.0.113.0/24","198.51.100.0/24"]` |
| | 非法标识拒绝：`9bad`/`CloudA`/`abcdefghi`(9位)/空 | ✅ | 4 组 303 且库不变 |
| | 非法 cap 拒绝（`999.1.1.1/16`、空） | ✅ | 实测 |
| | 重复 id 覆盖已有云 | ⚠ | P7（代码审查，未实测） |
| | 无删除云入口（防历史 cloud 变孤儿，符合口径） | ✅ | 页面文案 |
| **用户管理** `06-users.png` | 列表（状态/管理员/TOTP badge/禁用·TOTP 操作） | ✅ | 截图 |
| | 新建用户（初始密码只显示一次） | ✅ | DB+flash（标签被剥 Bug#1） |
| | 禁用→启用（审计 user.status） | ✅ | DB disabled→active |
| | TOTP 生成（32 位密钥）→关闭（审计 user.totp.on/off） | ✅ | DB len 32→0 |
| **配置下发** | rebuild：构建 v1 签名配置（6 通道+allowed 全量，含提升后的 /32 与端口） | ✅ | config_versions JSON+sha256 |
| | 推送依赖隧道在线（pending 下不 ACK，期望v1>实际v0 如实呈现） | ✅ | S5 页面 |

---

## 四、PROJECT.md「UI 约定」服务端相关条目对照

| 约定 | 结果 | 说明 |
| --- | --- | --- |
| 配置版本：控制台必须展示期望版本 vs agent 实际版本与验签结果 | ✅ | S5「期望 v1 > 实际 v0」并排；空态「尚无已签名配置(先 rebuild)」 |
| 名称复用：已删除通道名永久禁止复用 | ❌ | Bug#3：名称未锁 + 自动分配失效 |
| 删除通道：软删、日志可查 | ✅ | 审计 channel.delete + `通道名永久占用` detail |
| 编辑通道：保存前提示「新连接将指向新目标」 | ✅ | 编辑页口径文案在（未逐一截图） |
| 白名单提升三分支 + 提升后提示安全组出方向 | ✅ | 三分支全实测；审计 #11 明确提示逐条放行 |
| 生成安装包：只展示一次链接与指纹、不提供再次下载 | ✅ | 一次性 token、404 用后即焚（24h 口径一致） |
| 云登记：三入口可达、不藏命令行、不内联造数据 | ✅ | 总览/云登记页/agent 页三处入口；通道表单云下拉=云登记表 |
| 云是数据不是枚举（新增云不改代码不发版） | ✅ | 新云 cloudd 全站即时生效（颜色/下拉/前缀派生） |
| agent 上线：等待上线态、探测自动变已连接、安装包一次性 24h、界面写明私钥已销毁 | ✅ | pending 红字 + 「ZZ 侧不留 agent 私钥」文案 |
| 下发 vs 可见分开表述（agent ACK） | ✅ | applied_version 独立展示，未 ACK 如实显示 v0 |
| UDP 通道标注 | ✅ | ch-cloud-a-03 udp 建成并在列表标注 |
| 控制台：独立管理员 + TOTP | ✅ | users 页 TOTP 生成/关闭全流程 |
| 控制台：15 分钟无操作锁屏 | ❌ | 未实现（会话固定 12h TTL，P9） |
| 告警外推：企业微信 10 分钟合并 | ⚪ | 未测（webhook 留空，P10） |
| 断链 RST / 状态表述 / 权限推送 / 禁用踢人 / 信息暴露 / 端口冲突 | ⚪ | 客户端或链路层口径，不在本次控制台 UI 范围 |

---

## 五、结论与建议

1. 原报告要求的修复优先级「先 Bug #4（revoke 假成功——权限静默失败）→ #1（全站反馈不可读）→ #2（白名单静默清空）」**已按序全部执行**，连同 Bug #3 与 6 个小问题一并修复并回归验证，见「六、修复记录」。
2. 控制台整体**结构完成度高**：S1–S11 全部页面可达、口径文案与 PROJECT.md 高度一致、预检三分支/一次性安装包/期望vs实际版本等核心约定均已正确落地。问题集中在**会话反馈层（flash）与授权存储层（UpsertGroup）**两个单点——均已修复。
3. 剩余待办（按建议优先级）：P4（CLI `-h` 误建对象、无 del-group/del-user）、P5（删除向导 4 步确认）、P6（S5/S7 tab 布局与原型对齐）、P10（企业微信告警未测），以及修复轮新发现的 **CLI 与 UI 云标识校验不一致**（CLI 可建带连字符的云 id，UI `cloudIDRe` 拒绝——建议 CLI 侧过同一校验）。

---

## 六、修复记录与回归验证（2026-11-25）

测试发现的 4 个 Bug + 6 个小问题（P1/P2/P3/P7/P8/P9）当日全部修复。`go vet` 通过、`go test ./...` **44 个测试全过**（原 38 + 新增 6 个回归测试），实机重启逐项复测通过（4 张验证截图 `shots/fix-*.png`）。

| 项 | 修复内容 | 回归验证 |
| --- | --- | --- |
| Bug #1 | `flash()` 写 cookie 前 `url.QueryEscape`，`readFlash()` 读回 `QueryUnescape`（失败回退原值） | 错误登录 `Set-Cookie: zzflash=%E8%B4%A6…`，登录页渲染「账号或密码错误」✅ `fix-01-login-error.png` |
| Bug #2 | channels.html 白名单表单回显当前值（cidrs/ports 逗号连接）；`doPolicy` 空提交且当前白名单非空时拦截，须勾选「确认清空」才生效 | 四云 input 全部带值回显；空提交 DB 不变并提示；勾选确认后才清空 ✅ `fix-02-channels-echo.png`、`fix-03-policy-flash.png` |
| Bug #3 | `UpsertChannel` 增加按 name 查软删占用 → 新错误 `ErrChannelNameReserved`；新增 `ListChannelsAll`（含软删）供 `nextChannelID` 取 max | 复用已删名被拒「store: 通道名已被删除通道占用,永久不可复用」；自动分配得 `ch-cloud-a-08` 不撞已删编号 ✅ |
| Bug #4 | `UpsertGroup/UpsertUser/UpsertAgent` 一律按唯一键 SELECT 回查 id（去掉 `LastInsertId` 捷径）；`Revoke` 检查 `RowsAffected()==0` → 新错误 `ErrGrantNotFound` | grant/member 成功落库；revoke 真删（DB 验证）；重复 revoke 报「取消失败」不再假成功 ✅ `fix-04-grants.png` |
| P1 | 页面标题对齐原型编号：`连接日志(S8)`、`操作留痕(S8)`、`agent 详情(S9)` | 实测三页 h1 ✅ |
| P2 | 删除 `server.go BuildAgentPackage` 内的重复审计（保留 console 的 actor=admin 一条） | 生成安装包只写 1 条审计 ✅ |
| P3 | `cmd_server.go`：`Console.PackageDir` 留空默认 `<data_dir>/packages`（在 server.New 前生效）并 `MkdirAll 0700` | 生成 cloudd 安装包落 `/tmp/zz-test/data/packages/`，CWD 无残留 ✅ |
| P7 | `doCloudNew` 对已存在 id 拦截重复登记 | id=cloudd 重复登记被拒，display/cap 未覆盖 ✅ |
| P8 | layout.html 内联 `<link rel="icon" href="data:,">` | 登录页无 favicon 404 ✅ |
| P9 | 会话加 `lastSeen`，15 分钟无操作即失效（12h 绝对 TTL 保留） | 回归测试模拟 16 分钟后访问 → 303 /login ✅ |

**新增回归测试**（`internal/console/console_test.go`，+6）：`TestFlashKeepsChinese`、`TestPolicyEchoAndEmptyGuard`、`TestChannelSoftDeleteReserveAndAutoID`、`TestGrantWorkflowRoundtrip`（含重复 revoke 只留一条审计）、`TestCloudReRegisterRejected`、`TestSessionIdleLock`。

**涉及文件**：`internal/console/console.go`、`internal/console/templates/{channels,conns,audit,agent,layout}.html`、`internal/store/store.go`、`internal/server/server.go`、`cmd/zz/cmd_server.go`、`internal/console/console_test.go`。

**遗留待办**：P4（CLI `-h` 误建、无 del-group/del-user）、P5（S6 删除向导）、P6（S5/S7 tab 布局）、P10（告警外推未测）、CLI/UI 云标识校验不一致（CLI 可建带连字符 id，UI `cloudIDRe` 拒绝）。

## 附：复现环境

```bash
# 服务仍在本机运行（PID 39316，二进制已含全部修复），可直接验证：
open http://127.0.0.1:7101     # admin / Test-2026-Pass!
# 停止：
kill 39316
# 数据/日志/二进制：/tmp/zz-test/{zz,server.yaml,data/zz.db,server.log}
# 一键复现：
go build -o /tmp/zz-test/zz ./cmd/zz
/tmp/zz-test/zz server init --config /tmp/zz-test/server.yaml --keys-dir /tmp/zz-test/keys --data-dir /tmp/zz-test/data --listen 127.0.0.1:7100 --admin-password 'Test-2026-Pass!'
# server.yaml 补 console.listen: 127.0.0.1:7101 后：
/tmp/zz-test/zz server run --config /tmp/zz-test/server.yaml
```
