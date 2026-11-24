# 变更记录

## 2026-11-24 · 架构变更：DNAT 转发机 → agent 隧道端点

> 本文记录 `PROJECT.md` 方案从 v1 到 v2 的设计变更。`PROJECT.md` 目前仍是 v1，待原型调整完成后统一合并。

### 一句话摘要

A/B 从「iptables DNAT 纯转发机」改为「自研 zz agent 隧道端点」，A/B 只开一个 QUIC 端口；
准入不再依赖 IP 白名单 + 路由器策略，而由隧道握手本身完成身份认证。

### 变更清单

| # | 项 | 变更前 | 变更后 | 原因 |
| --- | --- | --- | --- | --- |
| 1 | 转发机形态 | iptables DNAT，无状态转发 | zz agent 常驻进程，隧道端点 | 单端口、动态通道、天然抗绕过 |
| 2 | A/B 端口 | 13306 / 13307 / 16379 / 12222 多端口 | 仅一个 443（可任意） | 暴露面收敛，新增通道零网络变更 |
| 3 | 组件角色 | zz client / zz server | zz client / zz server / zz agent（一套代码三种角色） | agent 是数据面执行器 |
| 4 | 传输协议 | TCP + smux/yamux | QUIC（内置 TLS 1.3 + 多路复用） | 消除 TCP 队头阻塞 |
| 5 | 链路加密 | 讨论过 WireGuard / mTLS / CA | 自签证书 + 双向指纹固定（cert pinning） | 无域名、无 CA、无续期 |
| 6 | 通道配置 | 控制台录入后手工/脚本下发 iptables | ZZ 远程下发 + agent 热加载 | 加通道 = 改一行数据 |
| 7 | 强制准入 | 办公室路由器路由引导（PBR / ACL）为必需 | 降级为**可选纵深**，不再是安全前提 | 隧道握手即认证 |
| 8 | 安全组 | 仅配置入方向 | 入 + 出方向双向收窄 | 阻断数据外泄与横向移动 |
| 9 | 通道模型字段 | `listen`（A 侧监听端口） | `channel_id`（隧道内标识），A 侧统一 443 | 端口不再是通道身份 |
| 10 | 通道责任人 | 有 | 已删除 | 运维统一管理 |

### 详细说明

#### 1. 转发机改为 agent

```
变更前：客户端 → ZZ → A_IP:13306 →（DNAT）→ rds1:3306
变更后：客户端 → ZZ →（QUIC 隧道）→ zz agent → rds1:3306
```

agent 收到 `OPEN_STREAM(channel_id)` 后，查本地映射表并主动连接后端。原 DNAT 的「一个监听端口对应一个目标」约束随之消失——新增通道不再需要开端口、改安全组、改 iptables。

#### 2. 方向：ZZ 主动连 agent

A/B 有固定公网 IP，ZZ 在办公室内网无公网入口，因此 **agent 是 server（监听 443），ZZ 是 client（主动连接）**。ZZ 对 A、B 各维护一条 QUIC 长连接。

```
ZZ ──QUIC──▶ A_IP:443（agent 监听）
ZZ ──QUIC──▶ B_IP:443（agent 监听）
```

反向（agent 主动连 ZZ）需要 ZZ 暴露公网入口，等于把办公室内网对外开放，不采用。

#### 3. 配置下发与三道约束

ZZ 通过已认证的隧道下发通道定义，agent 热加载。为防止 agent 沦为中心端的傀儡（ZZ 被攻破即可让 agent 连任意内网地址）：

| 约束 | 内容 |
| --- | --- |
| 目标白名单 | agent 本地持有 `allowed_cidrs` / `allowed_ports`，下发目标越界则整包拒绝并告警 |
| 签名 + 版本 | 配置包由 ZZ 私钥签名，agent 验签；只接受 `version` 递增，防重放与回滚 |
| 持久化 + 降级 | 配置落盘后应用；ZZ 不可达时用缓存继续服务，`on_start_without_config: refuse` |

下发/校验流程：

```
验签 → version 递增 → target 在 allowed_cidrs/ports 内 → 落盘 → 应用 → 回 ACK
失败任一步：拒绝整包 + 告警
热加载只对新 stream 生效，存量连接不动
```

#### 4. 加密与身份：自签 + 指纹固定

不引入域名、CA、HTTPS。双方各持一张自签证书，互相把对方证书的 SHA-256 指纹写死在配置里。

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
  -keyout agent.key -out agent.crt -days 3650 -nodes \
  -subj "/CN=zz-agent-a" \
  -addext "subjectAltName=IP:1.2.3.4"
```

```yaml
# ZZ 侧
agents:
  - cloud: a
    endpoint: 1.2.3.4:443
    sha256: "AB:CD:EF:..."
```

```yaml
# agent 侧
zz:
  endpoint: 192.168.1.10:7001
  sha256: "12:34:56:..."
tunnel:
  listen: 443
policy:
  allowed_cidrs: ["10.2.0.0/16"]
  allowed_ports: [3306, 6379, 22]
  on_start_without_config: refuse
```

端口 443 仅为降低被防火墙拦截的概率，可换成任意端口。指纹固定比 CA 体系更严格：CA 签发的任何证书都会被信任，指纹固定只信任这一张。

#### 5. 安全组：入 + 出双向

**入方向**

| 优先级 | 类型 | 源 | 协议/端口 |
| --- | --- | --- | --- |
| 1 | 允许 | `ZZ出口IP/32` | TCP/UDP:443 |
| 2 | 拒绝 | `0.0.0.0/0` | ALL |

**出方向**

| 优先级 | 类型 | 目的 | 协议/端口 |
| --- | --- | --- | --- |
| 1 | 允许 | `rds1内网IP/32` | TCP:3306 |
| 2 | 允许 | `rds2内网IP/32` | TCP:3306 |
| 3 | 允许 | `缓存实例IP/32` | TCP:6379 |
| 4 | 拒绝 | `0.0.0.0/0` | ALL |

出方向收窄的意义：agent 即使被攻破，也无法连接 VPC 内其它机器或向外回传数据，与 agent 进程内的 `allowed_cidrs` 形成网络层 + 进程层双保险。

#### 6. 四层防护模型

```
① 安全组入方向：只开一个端口 + 源 IP 白名单    → 挡全网扫描
② QUIC + 自签证书指纹固定                      → 挡同出口 IP 的冒用
③ agent 目标白名单（cidrs / ports）             → 挡 SSRF 与横向
④ 安全组出方向：只允许到指定后端 IP:端口         → 挡数据外泄与跳板
```

四层均不依赖「使用者自觉」。

### 删除的运维项

改为 agent 方案后，以下配置与监控不再需要：

```
net.ipv4.ip_forward = 1
iptables PREROUTING DNAT 规则（13306 → rds1:3306 …）
iptables POSTROUTING MASQUERADE
nf_conntrack_max / conntrack 超时调优
conntrack 使用率监控
```

新增需要关注的：

```
agent 进程存活（systemd Restart=always）
agent 文件描述符数、内存
每条隧道上的并发 stream 数
后端连接失败率与 RTT（agent 回报）
```

### 新增约束与前提

1. 办公室出口 IP 变更时，A、B 两个账号的安全组需同步更新
2. 心跳 10 秒，同时承担安全组会话保活职责
3. A/B 需允许部署自研进程（已确认）
4. QUIC 需放行 UDP 端口（若出口防火墙严格限制 UDP，需回退为 TCP + TLS + 多连接池）

### 对 PROJECT.md 的影响

| 章节 | 处理 |
| --- | --- |
| 转发机配置 | **整章重写**为「zz agent」 |
| 通道与端口规划 | A/B 端口表合并为单行（443） |
| 强制准入 | 降级为「可选纵深」，不再是必需 |
| 通道模型 | `listen` 字段改为 `channel_id` |
| 链路加密 | 并入 agent 隧道章节，删除 WireGuard / mTLS / CA 讨论 |
| 稳定性 | 传输层改为 QUIC，删除 TCP 队头阻塞相关表述 |
| 容量与高可用 | 监控指标从 conntrack 改为 agent 资源与 stream 数 |
| 落地前需补齐 | 新增：QUIC 库选型、证书轮换策略、UDP 端口放行确认 |

### 遗留决策

1. 通道表存储：SQLite（够用）还是 PostgreSQL（更稳）
2. 是否同时提供 Web 控制台，或先只做 API + YAML 导入
3. 证书轮换周期与轮换流程（是否需要双证书并存过渡）
4. agent 是否需要支持 UDP 通道（当前仅 TCP）