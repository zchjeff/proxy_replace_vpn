# ZZ 内网服务安全接入平台

> 版本 v2.1 · 2026-11-24。v2 的核心变更：A/B 从「iptables DNAT 转发机」改为「自研 zz agent 隧道端点」，通道身份从「转发机 + 端口」改为 `channel_id`。v2.1 收口三项遗留：通道表用 **SQLite**、**支持 UDP 通道**、**不做 agent 高可用**。完整变更清单见 [CHANGELOG.md](./CHANGELOG.md)。

## 概述

员工在电脑上安装 ZZ 客户端，用公司账号登录后拉取「有权限的通道列表」，客户端为每条通道在本机映射一个本地端口（如 `127.0.0.1:13306`）。业务客户端连本地端口即可，流量经一条长连接汇聚到 ZZ，ZZ 校验授权后按 `channel_id` 选择云，经 QUIC 隧道送到该云的 zz agent，由 agent 主动连接本云内的 RDS 或任意内网端口服务。

```
业务客户端 → 本地端口 → ZZ 客户端 →（QUIC/TLS 长连接）→ ZZ 服务端
                                                    │
                             （QUIC 隧道 · 指纹固定）├──▶ zz agent A ──▶ rds1 / rds2
                                                    └──▶ zz agent B ──▶ rds3 / rds4
```

已确定的前提：

| 项 | 结论 |
| --- | --- |
| 员工电脑与 ZZ | 上海办公室内网，同网段 |
| ZZ 出口公网 IP | 固定 |
| 云（A / B / …） | 每朵云一个固定公网 IP；A、B 同 region，但属不同阿里云账号、不同 VPC；后续可能新增 C |
| 云之间 | 不做任何网络互联，ZZ 分别与每朵云建隧道 |
| 部署形态 | 所有云同构：同一套 agent、同一套配置模板 |
| 入向端口 | 每朵云**只开一个入向端口（默认 443，UDP+TCP 同端口双栈）**；出物料时按 endpoint 端口生成，监听口与 endpoint 必须一致 |
| 云数量 | **可变**：新增云 = 云登记表加一行 + 生成一份安装包，ZZ 与客户端都不改代码 |
| 在线规模 | 20-30 人 |
| 通道范围 | 不只数据库，任意 TCP / UDP 端口服务 |
| 通道表存储 | **SQLite**（单文件 + WAL），每日备份 |
| agent 高可用 | **不做**：每云一个 agent，整机故障接受中断 |
| 审计要求 | 不做 SQL 审计，但要求连接稳定 |

## 架构

```mermaid
flowchart LR
    subgraph OFFICE["上海办公室内网"]
        APP["业务客户端<br/>mysql / redis-cli / ssh"]
        CLI["ZZ 客户端<br/>账号登录 · 通道列表<br/>本地端口映射"]
        ZZ["ZZ 服务端（KVM）<br/>认证 · 授权 · 选路<br/>配置签名与下发"]
        APP -->|"127.0.0.1:13306"| CLI
        CLI ===|"QUIC/TLS 长连接 :7000"| ZZ
    end

    ZZ ==>|"QUIC 隧道 · 自签证书指纹固定"| A["zz agent A<br/>A_IP:443"]
    ZZ ==>|"QUIC 隧道 · 自签证书指纹固定"| B["zz agent B<br/>B_IP:443"]

    subgraph C1["阿里云①"]
        A -->|"主动连 · 受 allowed_cidrs 限制"| R1[("rds1 / rds2")]
    end
    subgraph C2["阿里云②"]
        B -->|"主动连"| R3[("rds3 / rds4")]
    end
```

图示的 A / B 只是最早两朵云；云数量可变（见下文「云登记表」），新增 C 不需要改架构。

## 组件与信任边界

| 角色 | 位置 | 职责 | 信任级别 |
| --- | --- | --- | --- |
| ZZ 客户端 | 员工电脑 | 账号登录、拉取通道、本地端口映射、断线重连 | 不可信（终端），只持短期凭证 |
| **ZZ 服务端** | 上海办公室 KVM | **唯一收口**：账号体系、通道权限、认证、授权、多路复用中继、配置签名与下发；唯一知道「通道 → 哪个云」 | 唯一信任锚点 |
| zz agent | 各云 ECS | 隧道端点：验签配置、按 `channel_id` 主动连后端、上报状态 | 受控执行节点（不是信任锚点） |
| RDS / 内网服务 | 各自云 VPC 内 | 数据与业务 | 数据核心，只信任本云 agent |

核心原则：**权限判断只在 ZZ 做；agent 只做「channel_id → 目标」的受控映射**，且映射必须落在本地白名单内。新增一个数据库只需加一条通道，**不需要开端口、改安全组、改 iptables**。

zz client / zz server / zz agent 是同一套代码的三种角色，便于统一传输栈与配置格式。

## 通道模型

| 字段 | 示例 | 说明 |
| --- | --- | --- |
| 通道名 | `a-prod-mysql-ro` | 客户端展示用，全局唯一，强制带云前缀（前缀取自云登记表的标识） |
| `channel_id` | `ch-a-01` | **隧道内标识**，agent 用它查目标；与端口无关 |
| 所属云 | `a` / `b` / `c`… | 云登记表里的标识，决定走哪条隧道；**外键约束，不允许手填**；客户端必须展示 |
| 目标 | `rds1:3306` | agent 主动连接的地址，必须落在 `allowed_cidrs` / `allowed_ports` 内 |
| 协议 | `tcp` / `udp` | TCP 透传；UDP 按报文转发、保留边界、不重传 |
| 授权对象 | 组 `dba`、个人 `zhangsan` | 用户 → 组 → 通道，RBAC 三层 |
| 约束 | 时间段 / 最大并发 / 带宽 | 用于收缩暴露面 |
| 状态 | 正常 / 停用 / 下发中 / 漂移 | 停用＝保留配置但不下发、拒新连接；漂移＝agent 实际配置与通道表不一致 |

**通道身份 = `channel_id`，不是端口。** A 侧只有一个入向端口（默认 443），端口不再区分钟道，也不会再出现「同端口无法分流」的约束。

## 端口规划

| 位置 | 端口 | 用途 | 是否需要变更 |
| --- | --- | --- | --- |
| 员工电脑 | `127.0.0.1:13000+` | 客户端本地映射（TCP / UDP 各自监听，同号可共存） | 客户端自动分配，冲突顺延 |
| ZZ 服务端 | `:7000` | 客户端接入（QUIC/TLS） | 固定 |
| 每朵云 | `:443`（默认，与 endpoint 一致） | agent 隧道监听（唯一入向） | **新增通道 / 新增云永不涉及已装云的端口** |
| agent → 后端 | `3306` / `6379` / `22` / `53:udp` | 出向连接，受安全组与白名单双重限制 | 新增后端需加安全组出方向（UDP 单独放行） |

## 通道与授权规划

云登记表是云的**唯一事实来源**，`a` / `b` 只是最早的两行，不是代码里的枚举：

| 字段 | 示例 | 说明 |
| --- | --- | --- |
| 云标识 | `a` / `b` / `c` | 小写字母，2–8 位；同时决定通道名前缀与 `channel_id` 的 `ch-<cloud>-` 段 |
| 显示名 | 阿里云① / 阿里云③ | 客户端与服务端展示用，可随时改 |
| 归属 | 账号 / region / 备注 | 只给运维看 |
| 网段 cap | `192.168.0.0/16` | 本云 VPC 网段（A / B / C 可能同段）；出物料时写进 agent 本地 `cap_cidrs`，登记侧后续在 agent 页云信息卡维护（扩需上机同步 agent 本地），agent 本地始终只能上机改 |
| agent | 一个（endpoint + 指纹 + 版本 + 状态） | 本设计不做 agent 高可用，一云一 agent |

每朵云一份独立配置，规则模板一致；端口不再出现在通道定义里。新增云 C 时通道前缀 `c-`、`channel_id` 自动 `ch-c-01`，其余照抄。

三朵云同属 `192.168.0.0/16`，但子网不重叠：办公室 `192.168.1.0/24`、A `192.168.11.0/24`、B `192.168.20.0/24`、C 待定（示例 `192.168.30.0/24`）。cap 统一 `192.168.0.0/16`，`allowed_cidrs` 各自收到自己的 `/24`。

这张表的**唯一编辑入口是 S11「云登记表」**：新增一行就是加一朵云。通道表单里的「所属云」只能从表里下拉选，不允许手填、也不允许内联造数据；每朵云的元数据（账号 / endpoint）在该云 agent 页维护。

**阿里云①（A 侧）**

| 通道名 | channel_id | 目标 | 授权 |
| --- | --- | --- | --- |
| `a-prod-mysql-ro` | `ch-a-01` | `rds1:3306` | dba, dev |
| `a-report-mysql` | `ch-a-02` | `rds2:3306` | analyst |
| `a-redis-cache` | `ch-a-03` | `192.168.11.30:6379` | dev |
| `a-ssh-jump` | `ch-a-04` | `192.168.11.5:22` | ops |
| `a-internal-dns` | `ch-a-05` | `192.168.11.53:53`（udp） | ops, dev |

**阿里云②（B 侧）**

| 通道名 | channel_id | 目标 | 授权 |
| --- | --- | --- | --- |
| `b-biz-mysql` | `ch-b-01` | `rds3:3306` | dba, dev |
| `b-report-mysql` | `ch-b-02` | `rds4:3306` | analyst |
| `b-redis-cache` | `ch-b-03` | `192.168.20.30:6379` | dev |
| `b-ssh-jump` | `ch-b-04` | `192.168.20.5:22` | ops |

**通道名必须全局唯一**——两个 `prod-mysql` 长得一样是跨账号场景最常见的连错事故。

UDP 通道在表里同样只占一行，靠 `proto: udp` 区分：不新增端口、不新增隧道，客户端为它单独监听一个 UDP 端口。

## 通道管理

通道表是**唯一事实来源**：agent 配置、客户端通道列表、授权关系全部由它派生，**不允许在 agent 上手工改配置**。通道通过控制台逐条新增（或 YAML 导入），不需要改代码、不需要重启。

### 新增一条通道

```yaml
- name: b-biz-mysql        # 全局唯一
  channel_id: ch-b-01      # 隧道内标识
  cloud: b                 # a | b
  target: 192.168.20.15:3306   # 本云内网地址，必须在 allowed_cidrs 内
  proto: tcp                 # tcp | udp
  groups: [dba, dev]
  limits: { max_sessions: 10, idle_timeout: 30m }
```

保存后系统自动完成六件事：

1. 校验并写入通道表
2. 生成该云的完整配置包（含 `version` 递增）并**用 ZZ 私钥签名**
3. 通过已认证的隧道下发给对应 agent
4. agent 验签 → 校验 `version` 递增 → 校验目标在白名单内 → 落盘 → 应用 → 回 ACK
5. 在 agent 上**热加载**，只对新 stream 生效，存量连接不动
6. 客户端下次拉取通道列表（登录时 / 定时 60s / 服务端推送）即可看到

新增通道本身不改网络：不开端口、不动入方向、不碰 iptables。**唯一例外是新的后端 IP:端口**——出方向按后端逐条放行，见下文「加一个服务要动什么」。

### 停用一条通道

| 动作 | 效果 |
| --- | --- |
| 撤下发 | agent 配置移除该 `channel_id`，新 stream 一律拒绝 |
| 拒新连接 | 通道表标记停用，ZZ 授权校验直接拒绝 |
| 断存量 | 可选，默认断开并记录结束原因「通道停用」 |
| 恢复 | 重新下发即可，通道名与 `channel_id` 不变 |

停用期间通道名仍被占用，不会出现「停用后别人抢注同名」。

### 删除一条通道

反向流程：先撤授权 → 客户端停止监听该本地端口 → 断开存量会话 → 下发删除该 `channel_id` 的配置（版本递增）。

客户端 60 秒内未确认停监听的（离线 / 旧版本）列入待跟进，**不阻塞删除流程**。已删除的通道名**永久禁止复用**，避免历史日志对不上。

### UDP 通道

| 项 | 处理 |
| --- | --- |
| 客户端本地 | 单独监听一个 **UDP** socket，与同号 TCP 端口互不影响；通道卡标 `udp` |
| 隧道封装 | 每个 UDP 报文封一帧（QUIC DATAGRAM 扩展或长度前缀帧），**保留报文边界**，不合并、不拆包 |
| agent 侧 | 按「客户端源地址:端口 → 后端」维护 UDP 会话映射，空闲 60s 回收；会话数受 `max_sessions` 限制 |
| 语义 | **不保证到达、不重传、不排序**——丢包直接暴露给业务层 |
| 白名单 | 目标端口要同时出现在 `allowed_ports` 与安全组出方向（UDP），否则整包拒绝 |
| 日志 | 一条 UDP 会话记一行，`proto=udp`；字节数按报文总长累计 |

不做 UDP-over-TCP 之类的补偿：一旦在隧道里重传，延迟与语义都会比原生 UDP 更差。

### 校验规则

| 项 | 要求 |
| --- | --- |
| 通道名 | 全局唯一；前缀 = 该云在登记表中的标识（`a-` / `b-` / `c-`…），必须与 `cloud` 一致 |
| `channel_id` | 全局唯一；建议由系统分配 `ch-<cloud>-<seq>`，不手填 |
| `target` | 必须同时落在 `allowed_cidrs` 与 `allowed_ports` 内，否则整包拒绝 |
| 白名单自身 | `allowed_cidrs` 必须是 `cap_cidrs` 的子集；越界整包拒绝。`cap_cidrs` 只在本地改，不进下发通道 |
| `cloud` | 必须已存在于云登记表（外键），且与通道名前缀一致 |
| `groups` | 必须已存在，否则拒绝保存 |
| 配置版本 | 每次下发 `version` 严格递增，不允许回滚到旧版本 |

### 变更留痕

每次增删改记录：操作人、时间、变更前后差异、下发的配置版本与 agent ACK 结果。不做 SQL 审计，但**通道结构的变更必须有记录**——否则出了问题无法回溯是何时加的口子。

## zz agent

A、B 各跑一个常驻进程，是数据面唯一的执行器。

### 职责与方向

```
变更前：客户端 → ZZ → A_IP:13306 →（DNAT）→ rds1:3306
变更后：客户端 → ZZ →（QUIC 隧道）→ zz agent → rds1:3306
```

agent 收到 `OPEN_STREAM(channel_id)` 后，查本地映射表并主动连接后端。原 DNAT 的「一个监听端口对应一个目标」约束随之消失。

**方向：ZZ 主动连 agent。** 每朵云有固定公网 IP，ZZ 在办公室内网无公网入口，因此 agent 是 server（监听 endpoint 端口，默认 443），ZZ 是 client（主动连接），对**每朵云各维护一条** QUIC 长连接。

```
ZZ ──QUIC──▶ A_IP:443（agent 监听）
ZZ ──QUIC──▶ B_IP:443（agent 监听）
```

反向（agent 主动连 ZZ）需要 ZZ 暴露公网入口，等于把办公室内网对外开放，不采用。

### 配置下发与三道约束

agent 执行 ZZ 下发的配置，因此必须防止它沦为中心端的傀儡（ZZ 被攻破即可让 agent 连任意内网地址）：

| 约束 | 内容 |
| --- | --- |
| 目标白名单（两层） | 本地 `cap_cidrs` 只有 root 能改，**签名配置里出现该字段即整包拒绝**；`allowed_cidrs` / `allowed_ports` 由签名配置下发且必须 ⊆ cap。target 越出 allowed 则整包拒绝并告警 |
| 签名 + 版本 | 配置包由 ZZ 私钥签名，agent 验签；只接受 `version` 递增，防重放与回滚 |
| 持久化 + 降级 | 配置落盘后应用；ZZ 不可达时用缓存继续服务，`on_start_without_config: refuse` |

```
验签 → version 递增 → target 在 allowed_cidrs/ports 内 → 落盘 → 应用 → 回 ACK
失败任一步：拒绝整包 + 告警
热加载只对新 stream 生效，存量连接不动
```

被 agent 拒收是**确定性失败**（多为登记侧 cap/白名单扩了而 agent 本地 `cap.yaml` 没同步），ZZ 不会 3s 一次死循环重推：按 `3s → 6s → 12s → 24s → 30s` 退避重推，新版本一出现立即回到首档；上机改完 cap 后最多 30s 自愈。同一条 alarm 在 10 分钟内只落一条 `change_logs`（`alerts` 另做合并），不再刷流水账。

agent 在 `config_ack` 与每 30s 的 `stats` 里回带本机 `cap_cidrs`；控制台概览/白名单页发现 `allowed ⊄ agent 本地 cap` 时直接显示两端差异与上机修复命令（`zz-agent agent cap set …` + 重启），不用等 alarm 里的原文去猜。旧版 agent 不带该字段时不做判断。

### 白名单两层，通道是服务清单

先把三个东西分开，否则「允许端口」会被误当成「已经开了哪些服务」：

| 层 | 字段 | 存在哪 | 谁能改 | 换它的代价 |
| --- | --- | --- | --- | --- |
| 网段上限 cap | `cap_cidrs` | agent 本地 `/etc/zz/cap.yaml`（root 0600） | 登记侧在 agent 页云信息卡改（allowed 的上界；扩后须同步）；agent 本地只能上机改：编辑 `etc/zz/cap.yaml` 或 `docker compose exec zz-agent zz-agent agent cap set …` 后 `docker compose restart` | `scp` + `restart`，不换证书、不换 `agent_id` |
| 目标授权 allowed | `allowed_cidrs` / `allowed_ports` | 包内初始值 + 签名配置覆盖 | 控制台「提升白名单」+ 变更留痕 | 签名下发 + ACK，秒级 |
| 服务通道 channel | `target` / `groups` / `limits` | ZZ 通道表（SQLite） | 控制台日常操作 | 改一行数据 + 下发 |

规则：

- `allowed_cidrs ⊆ cap_cidrs`，`target` ⊆ `allowed_*`；任何一级越界整包拒绝并告警
- **签名配置里不允许出现 `cap_cidrs`**：schema 里没有这个字段，多出来即视为攻击特征
- cap 只有**网段**这一维；端口不设 cap，`allowed_ports` 由控制台维护
- **每个 agent 只持自己那朵云的 `allowed_*`**：A 的 agent 拿不到 `192.168.20.0/24`，B 的也拿不到 `192.168.11.0/24`；两边都开 `3306` 互不影响——端口是「目标机器上的端口」，作用域是通道目标，不是全局端口表。真正要求全局唯一的只有通道名、`channel_id`、客户端本地端口

### 网段怎么选

`cap_cidrs` / `allowed_cidrs` 填本云 VPC 的实际网段就行，私有段没有偏好：`192.168.0.0/16` 与 `10.0.0.0/16` 完全等价。用 `192.168.0.0/16`（阿里云 VPC 常见选择）时，四件事要提前知道：

| 注意点 | 影响 | 处理 |
| --- | --- | --- |
| 办公网、家用路由、Docker 默认网桥也常是 `192.168.x` | 在 ZZ 或员工电脑上直接 `ping 192.168.11.15` 会打到本机所在局域网，不是云上那台 | 功能不受影响：只有 agent 直连后端，ZZ 与客户端都只走 `127.0.0.1` + 隧道；但排障必须「cloud + target」一起看，日志里 `cloud` 字段不可省 |
| A、B 同属 `192.168.0.0/16`，但子网不同（A `192.168.11.0/24`、B `192.168.20.0/24`） | 互不重叠；两边都有 `x.x.x.15` 也不会是同一台 | 靠 `cloud` 区分通道归属即可。**因为不重叠，将来做 VPC 互联 / 专线不用改段**；若哪天真出现两朵云同子网，才必须重编 |
| 阿里云元数据 `100.100.100.200`、内网 DNS `100.100.2.136/138` | 不在 `192.168.0.0/16` 内 | 恰好被 cap 挡在外面，agent 拿不到实例元数据凭证——这是好事，别为了省事把 cap 改成 `0.0.0.0/0` |
| `192.168.0.0/16` = 65534 个地址 | 爆炸半径大 | cap 可以给 `/16`，但 `allowed_cidrs` 按服务实际所在子网收到 `/24`（如 A 的 `192.168.11.0/24`）；出了这个子网就必须有人点一次「提升」，不会悄悄生效 |

一句话：**cap 用 VPC 网段兜底，allowed 用服务子网收紧**。两层都填 `/16` 能用，但等于放弃了第二层的意义。

为什么 cap 必须留在本地：签发私钥和通道表都在 ZZ 上。cap 若可下发，攻破 ZZ 就能自己把 agent 放开到整个内网，「agent 不是傀儡」这句话就空了。cap 是四层防护第 ③ 层唯一的物理支点。

### 加一个服务要动什么

```
新服务 192.168.11.88:5432

① 5432 已在 allowed_ports、IP 在 allowed_cidrs、安全组已放行
   → 只加通道，agent 完全无感
② IP 在 cap 内，端口不在 allowed_ports
   → 控制台「提升该云白名单」→ 签名下发 → ACK（不重装、不换指纹）
③ IP 超出 cap（新增 VPC / 跨账号）
   → 上机改 cap（编辑 etc/zz/cap.yaml 或 docker compose exec … cap set）+ docker compose restart → 再走 ②
```

**重出物料 ≠ 重装**：物料里三样东西寿命不同——`certs/` 是身份（换 = 新 `agent_id` 与新指纹）、`policy.yaml` 只是边界参数、`cap.yaml` 装机后归上机管。换 `policy.yaml` 就是 `scp` + `restart`，两分钟；二进制在镜像里跟 tag 走，升级是 `compose pull` 滚动替换。

出方向按**每个后端 IP:端口一条**（见下文安全组），所以严格说：**新后端 = 一条安全组规则 + 一条通道**，这是唯一仍落在网络层的动作。顺序永远先放行、后加通道；反了就是「已下发但连不通」，表现为连后端超时。

### 加密与身份：自签 + 指纹固定

不引入域名、CA、HTTPS。双方各持一张自签证书，互相把对方证书的 SHA-256 指纹写死在配置里。

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
  -keyout agent.key -out agent.crt -days 3650 -nodes \
  -subj "/CN=zz-agent-a" \
  -addext "subjectAltName=IP:1.2.3.4"
```

```yaml
# ZZ 侧：只信任这几张指纹
agents:
  - cloud: a
    endpoint: 1.2.3.4:443
    sha256: "AB:CD:EF:..."
```

```yaml
# agent 侧
zz:
  sha256: "12:34:56:..."   # 只接受这张 ZZ 证书连入
tunnel:
  listen: 443
policy:
  cap_cidrs: ["192.168.0.0/16"]      # 网段上限：装机写入，只有 root 能在本机改
  allowed_cidrs: ["192.168.11.0/24"]   # 本云服务子网，必是 cap 子集，可被签名配置覆盖
  allowed_ports: [3306, 6379, 22]
  on_start_without_config: refuse
```

agent **不需要知道 ZZ 的地址**（方向是 ZZ 连入），配置里只保留 `zz.sha256` 用于校验连入方身份。CHANGELOG 中遗留的 `zz.endpoint` 字段不再存在。

端口默认 443（仅为降低被防火墙拦截的概率），也可用任意端口；**物料 `policy.yaml` 的监听口按出物料时的 endpoint 端口生成，两者必须一致**。指纹固定比 CA 体系更严格：CA 签发的任何证书都会被信任，指纹固定只信任这一张。

实际装机时不需要手敲上面这段 `openssl`：`zz agent package` 内部就是它——生成 agent 证书、取 ZZ 自己的指纹、把两侧指纹分别写进包内 `policy.yaml` 与 ZZ 的 `agents[]`。

### 安全组：入 + 出双向

**入方向**

| 优先级 | 类型 | 源 | 协议/端口 |
| --- | --- | --- | --- |
| 1 | 允许 | `ZZ出口IP/32` | **UDP:443**（QUIC）+ **TCP:443**（fallback，两条都要开） |
| 2 | 拒绝 | `0.0.0.0/0` | ALL |

**出方向**

| 优先级 | 类型 | 目的 | 协议/端口 |
| --- | --- | --- | --- |
| 1 | 允许 | `rds1内网IP/32` | TCP:3306 |
| 2 | 允许 | `rds2内网IP/32` | TCP:3306 |
| 3 | 允许 | `缓存实例IP/32` | TCP:6379 |
| 4 | 允许 | `DNS / 日志服务IP/32` | UDP:53,514 |
| 5 | 拒绝 | `0.0.0.0/0` | ALL |

出方向收窄的意义：agent 即使被攻破，也无法连接 VPC 内其它机器或向外回传数据，与进程内的 `allowed_cidrs` 形成网络层 + 进程层双保险。

代价要说清楚：按后端逐条放行，意味着**每新增一个后端 IP:端口就要加一条规则**。这条规则决定了一个通道是「已下发但连不通」还是「能用」，所以顺序永远是先放行、后加通道。后续可选接阿里云 OpenAPI 自动加规则，第一期手动。

### 四层防护模型

```
① 安全组入方向：只开一个端口 + 源 IP 白名单    → 挡全网扫描
② QUIC/TCP 双传输 + 自签证书指纹固定             → 挡同出口 IP 的冒用
③ agent 目标白名单（cidrs / ports）             → 挡 SSRF 与横向
④ 安全组出方向：只允许到指定后端 IP:端口         → 挡数据外泄与跳板
```

四层均不依赖「使用者自觉」。

### 进程与运维

agent 以 docker compose 常驻（`restart: unless-stopped`），需要关注指标：容器存活、文件描述符数、内存、隧道上的并发 stream 数、后端连接失败率与 RTT。

v2 之后**不再需要**的配置与监控：

```
net.ipv4.ip_forward = 1
iptables PREROUTING DNAT 规则
iptables POSTROUTING MASQUERADE
nf_conntrack_max / conntrack 超时调优
conntrack 使用率监控
```

## agent 部署与安装

### 一套代码，两个产物

zz client / server / agent 同仓库同模块，靠子命令区分角色：

```
cmd/zz/main.go          # server | client | agent | version
internal/tunnel/        # QUIC 连接、stream、datagram 封装
internal/config/        # 配置包格式、验签、version、落盘与热加载
internal/policy/        # allowed_cidrs / allowed_ports 校验
internal/agent/         # 映射表、UDP 会话、后端拨号
```

```bash
# 交叉编译：A/B 都是 Linux，agent 不需要 CGO
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=0.1.0" -o dist/zz-0.1.0-linux-amd64 ./cmd/zz
sha256sum dist/zz-0.1.0-linux-amd64 > dist/zz-0.1.0-linux-amd64.sha256
```

产物分成两个：ZZ 侧（能加载签发私钥、能算授权）与 A/B 侧 agent 包（用 build tag 去掉签发与授权代码）。**配置签名私钥绝不进入 A/B 的二进制**——ZZ 被攻破时 agent 仍要靠本地白名单自保，这个边界必须从编译期就切开。

二进制由 CI 产出并打进镜像（`make build-agent-image && make push-agent-image` 发布）；`manifest.json` 记镜像完整引用（`image: <registry>/zz-agent:<tag>`），不记二进制哈希。

### 身份在 ZZ 上生成，安装物料下发

不采用「agent 先 init、人工把指纹抄回 ZZ」的流程：那是整条链路上唯一需要人眼比对、也最容易抄错的一步。改为**由 ZZ 生成每台 agent 的身份**，打成安装物料下发。

**生成的动作在控制台上做**（S11 登记云 → 该云 agent 页出物料），不需要登 ECS、也不需要敲命令：

```
S11 云登记表 → 「新增云」登记标识 c（A / B 只是最早两行）
→ 云 a/b/c 的 agent 页填表：镜像 tag · endpoint · 允许目标 CIDR · 允许端口
→ 生成 → 结果区一次性下载链接（24h） + agent_id + 证书指纹 + 三段装机命令
```

新增云的入口在页面上必须显式可见：S9「安装物料与上线」卡里的新增云、S11 云登记表。**不允许把新增云做成一个隐藏手势或一句「去命令行加」**——否则第一台 C 就装不起来。

页面按钮背后就是一条子命令，两者必须参数与产物一致：

```bash
zz server admin package a --tag <tag> --endpoint 47.100.12.8:443 \
  --out <目录>          # CLI 不碰白名单:初始 allowed 在向导步3 落库,
                        # 页面出物料表单也不含白名单字段
```

CLI 只用于批量或没有浏览器时；**它不提供任何页面上没有的能力**（否则会出现「命令行能改白名单、页面不能」的认知分裂）。

物料内容（解压即 docker compose 项目；**不含二进制、不含 install.sh**）。默认是镜像分发形态，共 6 件：

```
zz-agent-a.tar.gz
└── zz-agent-a/              # 解压即 compose 项目（tar 顶层目录）
    ├── compose.yaml          # image 写死 <registry>/zz-agent:<tag>；host 网络 + ./etc/zz 挂载 + restart: unless-stopped
    ├── manifest.json         # agent_id / cloud / 证书指纹 / zz_tunnel_sha256 / mode / 镜像引用 / 版本
    └── etc/zz/
        ├── certs/agent.crt
        ├── certs/agent.key   # 0600，一次性
        ├── policy.yaml       # 已预填 zz.sha256 / sign_pubkey / listen / refuse
        └── cap.yaml          # 登记表预填的 cap 上限（上机可改，重装保留）
```

镜像 `zz-agent:<tag>` 只含二进制与容器入口（无任何敏感物，可公开拉），由 `make build-agent-image && make push-agent-image` 发布；compose.yaml 里写死的镜像引用即物料的「版本」。

目标机拉不到私有镜像仓库时，可改出**源码自建**形态（`console.agent_build: true` 或 CLI `--build`）：在 6 件之外多出

```
    ├── Dockerfile            # 多阶段：golang 构建 -tags agent → alpine 运行层
    ├── .dockerignore         # 排除 etc/、var/、manifest.json：私钥不进构建上下文
    └── src/                  # agent 所需源码子集（go.mod/go.sum + cmd/zz + internal/{agent,buildinfo,config,policy,proto,transport} + docker/agent/docker-entrypoint.sh）
```

`src/` 由 `make agent-src`（脚本 `scripts/build-agent-src.sh`）从 `go list -deps -tags agent` 的模块内包生成，**天然不含 signer / store / console 源码**（build tag 剔除，服务端专用文件也不随包下发）；服务端镜像把它内置在 `/usr/share/zz/agent-src.tgz`。此时 compose.yaml 用 `build: {context: .}` 现场构建、`manifest.json: mode=source`，目标机 `docker compose up -d --build` 即装机，不需要镜像仓库；首次构建需拉 golang/alpine 基础镜像，内网可用 `--build-arg ZZ_AGENT_GO_IMAGE=...` 覆盖。

方向没变（仍是 ZZ 连 agent），变的只是**谁持有什么**：

- agent 的证书指纹在生成那一刻就进了 ZZ 的 `agents[]`，不需要人录
- ZZ 的证书指纹直接写进包里的 `policy.yaml: zz.sha256`，不需要人写
- **私钥只在打包时存在**：下载链接签发后 ZZ 立即销毁 agent 私钥，只留公钥证书与指纹；页面上、日志里、数据库里都不得留存
- **页面不展示私钥，只展示指纹与一次性链接**；关掉就不再展示，丢了只能重新生成（会得到新 `agent_id` 与新指纹）

三条硬约束：

| 约束 | 原因 |
| --- | --- |
| 安装物料 = 一次性凭据 | 物料里是 agent 私钥。下载链接一次性、24h 过期，物料用 age/gpg 加密传输 |
| 一机一份 | 两台共用身份等于把 A 的私钥放在 B 上；`agent_id` 与指纹必须唯一 |
| 不做 TOFU | 不搞「第一次连上来就信任」——首次启动正是最容易被抢跑的时刻；指纹必须来自 ZZ 生成，而不是 agent 自报 |

### 自举：没有配置时也要能启动

`on_start_without_config: refuse` 指的是**业务通道**，不是进程：

- 没有任何已签名配置时，agent 照常监听 443、照常接受已 pin 的 ZZ 连入
- 只开放一条内部「控制面」channel：拉配置、报状态、回 ACK
- 任何业务 `OPEN_STREAM` 一律拒绝，回 `E2010 no-config`
- 第一份配置验签通过并落盘后，业务通道才开放

否则会死锁：agent 不启动 → 拉不到配置 → 永远不启动。

### 新增一朵云（C）

云不是写死的枚举：`a` / `b` 只是登记表里最早的两行。

1. S11「新增云」：填标识 `c`、显示名「阿里云③」、归属阿里云账号 → 写进云登记表（只写数据，不生成证书）
2. 到 S10 生成 `zz-agent-c-<ver>.tgz`（endpoint、CIDR、端口按 C 的实际填）
3. 装到 C 的 ECS，自动上线
4. 之后新建通道时前缀 `c-`、`channel_id` 自动 `ch-c-01`

ZZ 的隧道表、客户端的云标签都由登记表驱动，**加云不改代码、不发客户端版本**。反过来，删除一朵云走 S11 登记行的「清理」按钮或 CLI `del-cloud`：前置是该云通道已全部删除（含停用未删的——否则它们会挂着已清理云的孤儿行）；清理为软删，登记行保留、历史日志的 `cloud` 不变孤儿，标识永久占用不可复用（防新云冒用旧标识）；该云 agent 登记随云一并清理（一云一 agent），控制台清理立即停该云隧道，CLI 清理重启后生效。

### 云上安装步骤（A / B / C 相同，只换物料）

以 A 为例，Ubuntu 22.04 / Alibaba Cloud Linux 3 均可，1C1G 起，需已装 Docker 与 compose 插件。装机**纯手动，无 install.sh**：物料解压即 compose 项目，目标机三条命令：

```bash
# 0.（仅镜像分发）登录镜像仓库；安全组放行 agent 监听端口/tcp+udp（与 endpoint 一致，默认 443；源仅 ZZ 出口 IP）
docker login <registry>

# 1. 传物料（管理机；下载链接一次性，过期自毁）
curl -fL <一次性链接> -o zz-agent-a.tar.gz
scp zz-agent-a.tar.gz root@A_IP:/opt/

# 2. 起容器（目标机；源码自建形态把最后一步换成 up -d --build）
ssh root@A_IP 'tar xzf /opt/zz-agent-a.tar.gz -C /opt/ && cd /opt/zz-agent-a && docker compose up -d'

# 3. 验证（容器 running = selfcheck 全绿；ZZ ≤15s 拨号命中即自动上线）
ssh root@A_IP 'cd /opt/zz-agent-a && docker compose ps && docker compose logs -f zz-agent'
```

源码自建形态**不需要第 0 步**：镜像在目标机由包内 `Dockerfile + src/` 构建（`docker compose up -d --build`），适合私有 registry 不可达的云。首次构建需要能拉 `golang:1.27-alpine` / `alpine:3.20`（或改 `build.args` 指向内网镜像）。

容器入口（镜像内 `/usr/local/bin/zz-agent-entrypoint`）依次完成：校验 `/etc/zz/{certs/agent.crt, certs/agent.key, policy.yaml, cap.yaml}` 齐套 → `selfcheck`（试绑 policy.yaml 中的监听端口，未全绿容器退出）→ 前台 `agent run`。装好后**无需回控制台点任何按钮**：ZZ 下一轮拨号（≤15s，平拍不退避）命中即自动上线并推配置。

```yaml
# /etc/zz/policy.yaml —— 包里预填，之后可在本机改；白名单不接受下发
zz:
  sha256: "12:34:56:..."            # ZZ 证书指纹
  sign_pubkey: "..."                # ZZ 配置签名公钥（验下发配置包）
                                    # 注意：这里没有 zz.endpoint，方向是 ZZ 连入
tunnel:
  listen: 0.0.0.0:443               # 与 ZZ 拨号的 endpoint 端口一致(默认 443)
policy:
  allowed_cidrs: ["192.168.11.0/24"]    # 本云服务子网；B 侧换 192.168.20.0/24
  allowed_ports: [3306, 6379, 22, 53]
  on_start_without_config: refuse
state:
  dir: /var/lib/zz                  # 落盘的签名配置与运行状态
log:
  level: info
  file: /var/lib/zz/agent.log
```

包内 compose 物料（就位 `/opt/zz-agent` 后 `docker compose up -d`；源码自建形态另有 `--build`）：

```yaml
# compose.yaml（节选）—— host 网络直接占用宿主上 policy.yaml 的监听端口（默认 443，tcp+udp），证书/配置挂载包内 ./etc/zz
name: zz-agent
services:
  zz-agent:
    # 镜像分发：image: <registry>/zz/zz-agent:<tag>
    # 源码自建：build: { context: ., args: { ZZ_VERSION: "<tag>" } } + image: zz-agent:<cloud>
    image: <registry>/zz/zz-agent:<tag>
    restart: unless-stopped
    network_mode: host
    volumes:
      - ./etc/zz:/etc/zz
      - ./var/lib/zz-agent:/var/lib/zz-agent
      - ./var/log/zz-agent:/var/log/zz-agent
```

镜像（`docker/agent/Dockerfile`，基础镜像可 `ZZ_AGENT_BASE_IMAGE` 覆盖）烧进 `zz-agent` 与容器入口 `/usr/local/bin/zz-agent-entrypoint`，不含任何敏感物。源码自建形态则由包内 `Dockerfile` 从 `src/` 用 `-tags agent` 构建同样的运行层。入口脚本校验 `/etc/zz` 齐套（证书/policy/cap 由物料 compose 挂载 `./etc/zz:/etc/zz` 注入），再 `zz-agent agent selfcheck --config /etc/zz/policy.yaml`（此时候旧容器已被 compose 替换、443 空闲），全绿才 `exec zz-agent agent run`。

```bash
# 3. 确认容器与隧道，剩下的交给 ZZ 自己发现
cd /opt/zz-agent && docker compose ps        # selfcheck 全绿容器才保持 running
ss -lunp | grep ':443'                        # QUIC 走 UDP，应看到 udp 监听
docker compose logs -f zz-agent               # 等到 control channel ready
```

4. **ZZ 侧什么都不用做**：这条 agent 在出物料时就已经以 `pending` 登记在 S9；拨号命中后自动变「已连接」，并主动下发当前配置（`version` 可能已 > 1），agent 验签回 ACK
5. **第一条通道验收**：S4 新建 `a-prod-mysql-ro` → 下发 → agent 日志出现 `hot reload` → 本机 `mysql -h 127.0.0.1 -P 13306` 连通

B 侧只换物料：`zz server admin package b --endpoint B_IP:443`（源码自建加 `--build`），装机命令一模一样。

### 上线发现与心跳

装完不需要人点「上线」，但也不是 agent 主动上报——ZZ 在办公室内网没有公网入口，agent 找不到 ZZ。所以是 **ZZ 按登记清单探测**：

| 阶段 | 行为 |
| --- | --- |
| 等待上线 `pending` | 包一生成就登记。ZZ 每 15s 试一次握手（平拍不退避，等待装机是常态） |
| 已连接 `online` | 握手 + 指纹匹配成功，隧道建立；ZZ 立即下发当前配置，agent 回 ACK |
| 心跳保活 | 上线后不再探测，改走应用层 ping 10s / 连续 3 次无响应判定断链 |
| 断链 `degraded` | 回到重拨节奏，退避 5s → 15s → 30s 封顶；期间客户端看到 `E3001` |
| 离线 `offline` | 拨号失败即转离线，S9 标黄；探测按 30s 封顶节奏持续，agent 重启/升级后 ≤30s 内自动重连；告警同源同类 10 分钟合并，不刷屏 |

**指纹已知，才敢探测**：这是「按图索骥」，不是盲扫——ZZ 生成时就知道该端点的证书指纹，握手对不上直接丢弃并记一条拒绝日志。它与「谁连上来都先信任」的 TOFU 是两件事。

两条附加规则：

- **同一 `agent_id` 只允许一条活跃隧道**：新连接直接顶掉旧的。不做 agent 高可用，双活会抢 stream，出现一条通道两个会话。
- **发现 ≠ 授权**：上线只代表隧道通了；通道能不能用仍取决于配置 `version` 与授权。反过来，配置正确但隧道没通，客户端只会看到 `E3001`。

`endpoint` 可以填域名，换 IP 时省得改配置；但安全组仍按 IP 放行，换 IP 时两边都要动。

### 验收清单

| 项 | 期望 |
| --- | --- |
| `ss -lunp` | UDP 443 监听，进程为 zz |
| 上线发现 | 装完不点任何按钮，S9 在 30s 内从「等待上线」自动变「已连接」 |
| 隧道 | ZZ 侧 S9 显示「已连接」，RTT < 50ms |
| 配置 | `zz agent show-config` 的 `version` 与 S9 一致，签名校验 passed；启动日志能打印 `cap_cidrs` |
| 正向 | 授权账号能连业务通道，连接日志有记录 |
| 负向 | 未授权账号被拒；`openssl s_client` 或错指纹客户端握手失败 |
| 自举 | 清空 `/var/lib/zz/config` 重启，进程仍起来且只拒业务流 |
| 白名单 | 本地改 cap 后重启，`zz agent show-cap` 与 `/etc/zz/cap.yaml` 一致；下发一个带 `cap_cidrs` 的配置包，应整包拒绝并在日志留一条告警 |
| 时间 | `chronyc tracking` 偏差 < 1s（证书有效期校验依赖时钟） |

### 升级与回滚

```bash
# 1. 管理机：先发布新镜像（tag 用新版本号；源码自建形态跳过这一步）
make build-agent-image VERSION=<新> && make push-agent-image
# 2. 控制台：同一表单换 tag/版本号出新物料 → scp 到目标机
# 3. 目标机：覆盖解压 + 滚动替换（上机改过 cap 的先备份 etc/zz/cap.yaml）
tar xzf /opt/zz-agent-a.tar.gz -C /opt/
cd /opt/zz-agent-a && docker compose pull && docker compose up -d
#   源码自建形态改为：docker compose up -d --build（覆盖解压后现场重建）
# compose 滚动替换（先停旧容器再启新，期间通道短暂中断）
```

配置**永远由 ZZ 下发**，升级不动通道；二进制回滚不影响通道表。但配置包版本只增不减，旧二进制遇到不认识的字段必须**拒绝并告警**，绝不能静默忽略——所以回滚前先确认旧版本兼容当前配置包的字段。

重启期间该云全部通道中断（无备机），挑低峰做；客户端会自动重连，但存量业务连接必然断。

**证书轮换走同一入口**：控制台 agent 页「轮换身份」出带新身份的新物料，新私钥不进配置下发通道；两端先同时接受新旧两张指纹，装新物料重启后观察 ≥24h 且旧指纹无握手，才从 ZZ 移除旧指纹。

### 容易踩的坑

| 现象 | 真实原因 |
| --- | --- |
| `ss` 看到监听，ZZ 侧握手超时 | 安全组只放了 TCP 监听口、没放 UDP 同端口。双端口都要开（QUIC 走 UDP，fallback 走 TCP），源仅 ZZ 出口 IP |
| 指纹校验失败但指纹看起来一样 | 控制台与本地一个用冒号分隔一个用裸 hex，或大小写不一致；统一由控制台规范化 |
| 包丢了想重下 | 安装物料是一次性凭据，下载链接 24h 过期且私钥已从 ZZ 销毁；只能重新生成（会得到新身份与新指纹） |
| 证书报错 `certificate is not yet valid` | 服务器时间漂移，装 chrony |
| 业务全拒、日志 `E2010` | 首启还没有落盘的签名配置，或配置 version 回退 |
| 业务全拒、日志说 target 越界 | 只改了安全组没改 `allowed_ports`（或 UDP 通道只放了 TCP）；先进控制台「提升白名单」再重试 |
| 白名单提升了还是连不通 | 安全组出方向按**后端 IP:端口**逐条放行，新后端必须单独加一条；规则顺序要先放行再加通道 |
| 下发配置被 agent 整包拒绝，日志提 `cap_cidrs` | 有人把 cap 放进了签名配置；或登记侧扩了 cap 但 agent 本地未同步。登记 cap 在 agent 页云信息卡改；agent 本地 cap 上机改（编辑 `etc/zz/cap.yaml` 或 `docker compose exec`）。概览页会直接标出 `allowed` 超出的条目与上机命令；改完 agent 最多 30s 自动重推成功 |
| 控制台报「配置漂移」 | 有人在 agent 上手工改了配置；手工改动会被下一次下发覆盖 |
| 配了 UDP 通道连不通 | 安全组出方向与 `allowed_ports` 都要放行 **UDP**，缺一个就整包拒绝 |

## 准入：隧道握手即认证

v1 依赖「路由器把 A/B 的包引导到 ZZ + ZZ 不做三层转发」来强制准入。v2 下这条链路不再成立，也不再需要：

| 场景 | v2 结果 |
| --- | --- |
| 员工直连 `A_IP:443` | 安全组只放行 ZZ 出口 IP，被拒 |
| 员工冒用 ZZ 出口 IP | 无法完成指纹固定的 QUIC 握手，被拒 |
| 员工通过 ZZ 客户端 | 本地端口 → 隧道 → ZZ → agent，通过并留日志 |
| 外部攻击者 | 安全组 + 指纹双重拦截 |

**路由器策略路由降级为可选的纵深**：如果仍希望「办公室内有人尝试直连时留下可见记录」，可以保留 PBR/ACL 把去往 A/B 的流量引到 ZZ 丢弃并告警。它属于可观测性增强，**不再是安全前提**，未配置也不影响准入闭环。

## 认证与授权（员工侧）

1. **账号密码**：服务端以 Argon2id 存哈希，登录签发短期 Access Token（15-30 分钟）+ Refresh Token。
2. **每次开通道都鉴权**，不是登录时发一把万能钥匙。权限变更、离职吊销立即生效，无需等重连。
3. **设备证书（默认启用）**：首次登录在客户端生成密钥对，ZZ 签发客户端证书，之后走 mTLS，防止「密码泄露 + 任意机器」。
4. 登录失败限速 + 锁定；Token 绑定设备指纹；通道列表按权限动态返回，服务端二次校验。
5. **管理员账号独立**：控制台账号与员工账号分属两套体系，15 分钟无操作锁屏；员工账号即使属于管理员组也不能登录控制台。
6. **设备证书上限**：首次登录自动签发（不等审批），每账号上限由服务端配置（`server.yaml` 的 `client_cert_quota`，默认 3 张，覆盖 win/mac GUI + Linux 无头 CLI 各一台），换机需管理员先吊销旧证书。

权限模型：`用户 → 组 → 通道`，通道粒度 = `channel_id + 目标`，可叠加时间段 / 最大并发 / 带宽上限。

四类密钥互不复用：员工设备证书（客户端 ↔ ZZ）、ZZ 服务端证书（客户端校验 ZZ）、ZZ 配置签名私钥（ZZ → agent 配置包）、agent 隧道证书（ZZ ↔ agent 双向指纹固定）。

## 链路加密

| 段 | 加密与身份 |
| --- | --- |
| 客户端 ↔ ZZ | QUIC/TLS 1.3；ZZ 证书指纹预置在客户端安装包内（或由客户端内置 CA 签发），设备证书做双向认证 |
| ZZ ↔ agent | QUIC + 自签证书 + 双向指纹固定，不使用 CA / WireGuard / mTLS |
| agent ↔ 后端 | 后端自身强制 TLS（如 RDS `require_secure_transport=ON`） |

不叠加多层隧道加密：链路层加密只做一段，其余交给后端服务自身 TLS。

客户端安装包由发布阶段用 `make build-gui ZZ_DEFAULT_SERVER=… ZZ_DEFAULT_PIN=…` 把服务器地址与指纹预置进 `zz-gui`；读取优先级为「本机 `client.yaml` > 包内预置 > 空」，预置值不覆盖用户已填指纹（登录页点「更换」展开后可改服务器与指纹）。`client.yaml` 同时记录这两个值是否来自预置：未手改的预置值在升级新包时自动跟随，手改值保持优先；老配置无标记时按手填处理并提供「使用安装包预置」一键切换。未预置且本机未配置时（CI 构建），首次启动先强制填写服务器地址与指纹，保存后才进入登录页。各平台安装包须在对应平台原生构建，产物与 `SHA256SUMS` 上传到 `server.yaml` 的 `console.client_release_dir`，控制台 `/download` 列出并下载（也可只发布到 GitHub Release，用 `console.client_download_url` 指定下载页）；每位员工的账号与接入说明在「用户 → 编辑 → 下载接入配置」生成，其中的员工端地址取 `console.client_addr`，留空时按「访问控制台的主机名 + 网关端口」推导。取指纹可用 `zz server pin`（证书在即可重算，指纹是公开值）。客户端自更新源二选一：走控制台（`update_url` / 包内 `defaultUpdateURL`，取 `<基址>/updates/latest.json`）或公开 GitHub 仓库（`update_github_repo: <owner>/<repo>`，取 `releases/latest/download/` 下的 `latest.json` 与安装包）；`update_github_repo` 非空时优先，且只支持正式版。两者都未配置时回落到源码内置的 `builtinUpdateGitHubRepo`（默认 `zchjeff/proxy_replace_vpn`），保证不带参数打包也开箱可检查更新；「设置 → 软件更新」可直接编辑更新地址 / GitHub 仓库，并有「自动检查更新」开关（默认开）。

## 稳定性

### 数据面

- **一条连接承载所有通道**：客户端与 ZZ 之间只维持 1 条长连接，所有通道走多路复用 stream；ZZ 与每个 agent 之间也只有 1 条 QUIC 隧道。
- **QUIC 消除 TCP 队头阻塞**，丢包只影响单条 stream。
- **UDP 通道不做重传与排序**：QUIC DATAGRAM 帧同样会丢，丢包由业务层处理；跨公网质量差的服务应改用 TCP 通道。
- **双向心跳**：应用层 ping 10 秒，连续 3 次无响应判定断链；心跳同时承担安全组会话保活职责。
- **服务端空闲超时设为 0 或 ≥30 分钟**，避免中间 NAT 清除空闲连接。
- **指数退避重连**：1s → 2s → 4s → 8s → 16s → 30s 封顶 + 随机抖动。
- **重连后自动恢复**：重新认证 → 重拉通道 → 重建本地监听端口。

### 边界

隧道断开时，下层业务连接必然断开，无法续传。设计目标是「**秒级恢复 + 客户端自动重连**」，不是「绝对不断」。需要接近零中断时，只能在客户端侧加连接池与重试。

### 连接状态机

```mermaid
stateDiagram-v2
    [*] --> 未登录
    未登录 --> 认证中: 提交账号密码
    认证中 --> 未登录: 校验失败（限速/锁定）
    认证中 --> 在线: 签发Token并返回通道列表
    在线 --> 重连中: 心跳超时或连接断开
    重连中 --> 在线: 重连成功并重建通道
    重连中 --> 未登录: 重试耗尽或Token过期
    在线 --> 未登录: 主动登出或被吊销
```

## 容量与高可用

| 项 | 结论 |
| --- | --- |
| ZZ 承载 | 2C4G 足够：30 人 × 1-3 通道 ≈ 30-90 条 stream |
| 真正瓶颈 | ZZ → 各云的公网带宽；各后端服务自身的 `max_connections` |
| ZZ 高可用 | 双实例 + 客户端配置主备地址；双云下 ZZ 是全局单点，必须规划 |
| agent 高可用 | **不做多实例**：每云单个 agent，容器 `restart: unless-stopped` 只兜进程级故障；整机故障时该云通道全断，恢复 = 重跑 agent + ZZ 自动重连隧道，期间客户端显示「暂不可用」并给 `E3001` |
| 控制面数据 | 通道表存 SQLite（单文件 + WAL）；每日 `VACUUM INTO` 备份到另一块盘并保留 14 天；30 人规模的元数据量可忽略 |
| 监控 | ZZ：活跃 stream、每通道流量、心跳超时、配置下发 ACK；agent：进程存活、fd / 内存、并发 stream、后端失败率与 RTT；安全组拒绝计数 |

## 通道日志

不做 SQL 审计，但每条通道的连接记录必须留，否则出问题无法定位：

```
时间 / 员工账号 / 通道名 / channel_id / 协议 / 所属云 / 员工电脑内网 IP / 目标 / 时长 / 上下行字节 / 结束原因
```

`cloud`、`channel_id`、`from` 三个字段不可省：少了 `cloud` 双云出事分不清哪边，少了 `channel_id` 不知道走的哪条映射，少了 `from` 只知道账号不知道哪台电脑。`proto` 用来区分同号端口下的 TCP / UDP 会话。

## 客户端与服务端 UI 约定

线框原型：`ui/prototype.html`（服务端 S1–S9、客户端 C1–C8、流程 F1–F2，浏览器直接打开）。下列口径已定，实现时不得偏离：

| 场景 | 约定 |
| --- | --- |
| 断链处理 | 本地端口**保持监听但立即 RST**，不排队、不静默丢弃——业务端看到 `reset` 才能区分「ZZ 断了」与「本机没启动服务」 |
| 状态表述 | 状态条以「可用通道数」为主语；长连接在但通道全关时显示「在线 · 0 条可用」 |
| 权限变更 | 服务端**推送**，不等 60s 轮询；被撤通道转灰条 + 「从列表移除」 |
| 账号被禁用 | 停全部监听、退回登录页，不展示任何通道名 |
| 删除通道 | 60s 未确认停监听的列入待跟进、不阻塞；通道软删，日志可查 |
| 名称复用 | 已删除的通道名**永久禁止复用** |
| 编辑通道 | 改 `target` 会让新 stream 走新目标、存量 stream 不受影响；保存前提示「新连接将指向新目标」 |
| 配置版本 | 控制台必须展示**期望版本 vs agent 实际版本**与验签结果，不允许出现「以为下发成功」 |
| agent 不可达 | 通道卡显示「暂不可用」，客户端错误码 `E3001` 指向 S9 隧道状态；ZZ 自动重连隧道，不要求员工重装 |
| agent 无配置 | 业务流被拒时给 `E2010`，指向 S9 该云的配置版本与 ACK 状态，不提示员工重装 |
| agent 上线 | S9 必须有「等待上线」态：装完由 ZZ 拨号命中自动变「已连接」，不需要人点确认；安装物料一次性、24h 过期，界面要写明私钥已销毁 |
| 云登记 | 所属云只能从**云登记表**下拉选；新增云走 S11 的独立入口（S9 卡片、S11 登记表两处都要能到），不得藏在命令行里；每云元数据（账号 / endpoint）在该云 agent 页维护；清理入口同样显式可见（S11 行内「清理」+ CLI `del-cloud`：前置=该云通道已全部删除，软删+标识永久占用，agent 随云清理） |
| 白名单提升 | S4 预检必须分三种结局：「已放行可保存」/「端口不在 allowed_ports，一键提升后保存」/「IP 超出 cap，先扩 cap：agent 页云信息卡 + 上机同步 agent 本地 `cap.yaml`」；提升后仍要提示「新后端还需一条安全组出方向」 |
| 生成安装物料 | 在该云 agent 页填 endpoint 与白名单就能出物料，不要求登 ECS 敲命令；生成后只展示一次链接与指纹，页面不得提供「再次下载」；装机纯手动（无 install.sh），控制台不经 SSH 接触目标机 |
| 云标签 | 标识 + 显示名由服务端下发，客户端与服务端都**不得硬编码 A / B**；新增一朵云不发客户端版本，颜色按标识自动分配 |
| 证书轮换 | 双指纹并存：两端先同时接受新旧两张，观察 ≥24h 且旧指纹无握手后再删旧；控制台展示当前有效指纹与到期日 |
| 下发 vs 可见 | 「已下发（agent ACK）」与「客户端已刷新 22/24」分开表述，不用一个「已生效」盖住两件事 |
| 信息暴露 | 客户端只显示「本地端口 + 通道名 + 所属云」，不显示 agent 公网 IP、隧道细节与后端 `target` |
| UDP 通道 | 卡片标 `udp` 并注明「不重传，丢包由业务层处理」；本地 TCP / UDP 同号端口各自独立，冲突判定也分开 |
| 端口冲突 | 本地端口冲突时一键顺延并重开监听，同时提示旧本地地址失效 |
| 控制台 | 独立管理员账号，15 分钟无操作锁屏 |
| 告警外推 | 企业微信，10 分钟内同源同类合并为一条并累加次数 |

### 界面清单

| 端 | 屏幕 |
| --- | --- |
| 服务端 | S1 登录 · S2 总览告警 · S3 通道列表 · S4 新增/编辑通道 · S5 通道详情（会话 / 配置与验签 / 日志 / 变更）· S6 删除向导 · S7 用户组与权限矩阵 · S8 日志与留痕 · S9 agent 与四层防护 · S10 agent 页（安装与升级，镜像分发）· S11 云登记表（新增云与清理，云是数据不是枚举） |
| 客户端 | C1 登录 · C2 通道列表 · C3 通道详情 · C4 断链重连 · C5 托盘 · C6 设置与证书 · C7 本地诊断 · C8 权限变更/被踢 |

分工原则：控制台只负责「改配置 + 看记录」，客户端只负责「监听端口 + 保持连线」，同一动作不在两端重复实现。

## 实施顺序

1. 通道表 + 控制面 API（登录、通道列表、开通道鉴权）
2. zz agent：QUIC 服务端、配置验签、白名单、热加载、ACK 上报（含 UDP 会话映射）；`zz server admin package` 生成安装物料（镜像分发：物料 = 解压即 compose 项目，无 install.sh），控制台 S10 复用同一条路径；S11 云登记表 CRUD（通道前缀与 `channel_id` 由标识派生）；cap / allowed 两级白名单（cap 本地 root 持有、allowed 签名下发，`allowed ⊆ cap`）
3. ZZ 服务端：中继转发、配置签名与下发、连接日志、限速与踢人
4. ZZ 客户端：本地端口映射（TCP / UDP）、QUIC 连接、心跳重连
5. 安全组双向收紧 + 证书指纹固定（打通四层防护）
6. 后端服务开强制 TLS
7. 高可用：ZZ 双实例（agent 不做备机）
8. 可选：路由器策略路由纵深（仅用于「绕过尝试可见」）

## 落地前需补齐的信息

1. **QUIC 库选型**：Go 用 `quic-go`，或 C/Rust 用 `msquic`/`quinn`——取决于 zz 三端的实现语言
2. **UDP 放行确认（已定：一期实现）**：双栈常开——agent 与 ZZ 同端口同时监听 UDP（QUIC）与 TCP（fallback）；拨号 QUIC 优先（3s 超时自动回退 TCP + TLS + 多连接池，last-good 记忆 1h），安全组入方向按 endpoint 端口各开 UDP 与 TCP 两条（默认 443:443）
3. **证书轮换策略（已定口径）**：自签 10 年有效；轮换走双指纹并存——先在两端同时接受新旧两张指纹，观察 ≥24h 且旧指纹无握手后再删除旧指纹，任何时刻至少有一张能连上
4. **通道表存储（已定）**：SQLite——30 人规模、写入单点、元数据量小，WAL + 每日 `VACUUM INTO` 备份足够；不引入 PostgreSQL 的运维面
5. **控制台形态（已定）**：做 Web 控制台，按 `ui/prototype.html` 的 S1–S11 落地；第一期做 S1–S6 + S10 + S11（登录 / 总览 / 通道列表 / 新增编辑 / 详情 / 删除 / 云登记 / 生成安装物料），S7–S9 先用 CLI 与 YAML 顶住——S10、S11 必须在一期，否则第一次装机还得敲命令
6. **UDP 通道（已定：支持）**：`proto: udp`，QUIC DATAGRAM 帧保留报文边界、不重传；需确认办公室出口与各云安全组出方向放行 UDP
7. **agent 高可用（已定：不做）**：A、B 分属不同阿里云账号，各自单 agent；整机故障接受该云中断，不做第二台与选路
8. ~~`zz.endpoint` 字段~~（已定：删除）：方向是 ZZ 主动连 agent，agent 不监听控制面，配置中只保留 `zz.sha256` 用于校验连入方
9. **安装物料加密方式**：age 或 gpg 二选一（配合一次性链接 + 24h 过期）；物料内私钥仅传输中加密，落地即 0600
10. **各云 cap 网段与初始 allowed_ports**：cap 统一 `192.168.0.0/16`（本云 VPC）；`allowed_cidrs` 按子网收到 `/24`（办公室 `192.168.1.0/24`、A `192.168.11.0/24`、B `192.168.20.0/24`、C 待定）；`allowed_ports` 初始按现有服务列（3306 / 6379 / 22 / 53），以后靠「提升白名单」扩，不再重装
11. **客户端形态（已定：win/mac GUI + Linux 无头 CLI）**：Go 单仓单 module；核心逻辑在无 GUI 的 `clientcore`（可独立集成测试），桌面壳是 Fyne（登录 C1 / 通道卡 C2 / 托盘 C5 / 系统通知 C8），CI 在 macOS 与 Windows runner 上原生 `fyne package`（.app 与 NSIS 安装包），不做交叉编译；Linux 员工端是无头 CLI（`zz client` 子命令，纯 Go 可交叉编译，deb/RPM 包内带用户级 systemd 单元），与桌面 GUI 共享 `clientconfig`/`clientcore` 内核但使用独立 state 目录（`~/.config/zz-cli`），详见 `docs/zz-client.md`；内部分发不购买代码签名证书（Windows SmartScreen「仍要运行」、macOS 首次右键打开），控制台提供下载页；每账号设备证书上限可配（`client_cert_quota`，默认 3），覆盖 win/mac GUI + Linux CLI