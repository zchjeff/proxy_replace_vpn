# 控制台浏览器级 UI 自动化(S1–S11)

真实二进制 + 真实 SQLite + 真 Chromium:每个测试轮次临时 `zz server init`,
用 `zz server admin` 播种两朵云/两条通道/两个组/三个账号,再启动服务端,
在浏览器里绑定管理员 TOTP,之后所有用例复用登录态。

## 运行

```bash
make test-ui-console        # 一键:构建 zz/zz-agent → 选空闲端口 → Playwright
make test-ui                # 控制台 E2E + Fyne GUI 离屏测试
```

首次运行会在本目录 `npm ci`,并使用 Playwright 1.65.1 的 Chromium
(未下载时先 `npx playwright install chromium`)。

只跑部分用例:

```bash
node e2e/console/run.js tests/04-channels-crud.spec.js
node e2e/console/run.js --grep "S6"
```

## 产物

默认写入 `test-results/<YYYY-MM-DD>/ui-console/`:

| 路径 | 内容 |
| --- | --- |
| `shots/` | 每个页面/关键状态的整页截图 |
| `html-report/` | Playwright HTML 报告(`npx playwright show-report`) |
| `results.json` | 机器可读结果 |
| `playwright/` | 失败用例的 trace / 截图 |
| `server.log` | 被测算 `zz server` 日志 |
| `server/` | 临时 keys / data / server.yaml(可复现现场) |

`ZZ_E2E_RESULTS` 可改产物根目录,`ZZ_E2E_CONSOLE_PORT` / `ZZ_E2E_TUNNEL_PORT`
可固定端口;默认每次由 `run.js` 选空闲端口。

## 覆盖

| 文件 | 页面 / 能力 |
| --- | --- |
| `00-smoke` | S1–S11 全部页面 200 + 标题 + 无 JS 错误 + 截图 |
| `01-auth` | 未登录跳转、错密码、非管理员、TOTP 错/对、Cookie 属性、退出、账号锁定 |
| `02-dashboard` | KPI、四层防护、最近变更、通道表、30s 自动刷新 |
| `03-channels` | 列表/搜索/云/状态筛选、白名单展示、空提交防误清、扩端口需 TOTP |
| `04-channels-crud` | 前缀校验、自动 ID、协议/限额/时间段/组、编辑留痕、预检三分支、启停 |
| `05-delete-wizard` | 四步影响范围、确认全名、软删结果、ID/名称永久占用 |
| `06-grants` | 授权矩阵勾选/撤权、新建组、权限推导 |
| `07-users` | 建用户、组/个人授权、启停、TOTP 开关、解锁、证书区、推导 |
| `08-clouds` | 登记校验、重复/非法、元数据、清理前置、软删标识占用 |
| `09-agent-package` | agent 页、SSH 表单 TOTP 门禁、出包、一次性下载、伪造 token |
| `10-logs` | 三个 tab、操作留痕内容、筛选、CSV、告警空态 |
| `11-navigation` | 顶部导航、下载页、重新下发、404 / 不存在资源 |

已知实现缺口仍按预期红记录在 `docs/zz-test-automation.md` §4.4:
服务端不发 `CHANNELS_CHANGED` / `FORCE_LOGOUT`,GUI 无周期拉取;本套件
不把这部分强行改绿。