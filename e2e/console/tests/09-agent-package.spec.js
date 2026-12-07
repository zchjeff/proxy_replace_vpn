// S9 / S10 agent 页(4 tab)、安装物料一次性下载、元数据编辑。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

let packageHref = '';

test('agent 页概览:生命周期 stepper、云信息、运行状态', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const body = page.locator('body');
  await expect(body).toContainText('zz-cloud1-01');
  await expect(body).toContainText('10.9.9.9:7443');
  await expect(body).toContainText('登记云');
  await expect(body).toContainText('生成安装物料');
  await expect(body).toContainText('装机上线');
  await expect(body).toContainText('云信息');
  await expect(body).toContainText('重新下发');
  await expect(body).toContainText('轮换身份');
  await expect(body).toContainText('安装与升级'); // tab
  await expect(body).toContainText('白名单'); // tab
  await shot(page, 'S9-agent');
});

test('agent 页白名单 tab:cap 只读与 allowed 编辑', async ({ page }) => {
  await goto(page, '/agent/cloud1?tab=whitelist', '演示云 · agent 与安装');
  const body = page.locator('body');
  await expect(body).toContainText('cap_cidrs');
  await expect(body).toContainText('allowed_cidrs');
  await expect(body).toContainText('保存白名单并下发');
});

test('agent 页安装与升级 tab:镜像分发与隧道固定', async ({ page }) => {
  await goto(page, '/agent/cloud1?tab=package', '演示云 · agent 与安装');
  const body = page.locator('body');
  await expect(body).toContainText('镜像分发');
  await expect(body).toContainText('隧道固定');
  await expect(body).toContainText('生成安装物料');
});

test('云信息卡保存元数据(承接 /clouds 行内编辑)', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  await page.fill('input[name="account"]', 'aliyun-e2e');
  await page.click('button:has-text("保存元数据")');
  await expectFlash(page, /登记信息已更新/);
  await expect(page.locator('input[name="account"]')).toHaveValue('aliyun-e2e');
  await shot(page, 'S10-agent-meta');
});

test('云信息卡可编辑 cap:扩 cap 保存 + 非法 CIDR 拒', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const cap = page.locator('input[name="cap"]');
  await expect(cap).toHaveValue('10.0.0.0/8');
  await cap.fill('10.0.0.0/8, 192.168.0.0/16');
  await page.click('button:has-text("保存元数据")');
  await expectFlash(page, /cap 已更新为/);
  await expect(cap).toHaveValue('10.0.0.0/8, 192.168.0.0/16');
  await cap.fill('notacidr');
  await page.click('button:has-text("保存元数据")');
  await expectFlash(page, /不是合法 CIDR/);
  await expect(cap).toHaveValue('10.0.0.0/8, 192.168.0.0/16');
  await shot(page, 'S10-agent-cap');
});

test('生成安装物料:结果卡展示一次性链接 / 指纹 / manifest 与装机命令', async ({ page }) => {
  await goto(page, '/agent/cloud1?tab=package', '演示云 · agent 与安装');
  const form = page.locator('#package');
  await expect(form.locator('input[name="endpoint"]')).toHaveValue('10.9.9.9:8443');
  const tagVal = await form.locator('input[name="tag"]').inputValue();
  expect(tagVal.length).toBeGreaterThan(0);
  await form.locator('button:has-text("生成安装物料")').click();

  // 成功不走 flash:结果卡承载一次性链接与装机命令。
  await expect(page).toHaveURL(/\/agent\/cloud1\?tab=package&token=/);
  const notice = page.locator('#package .notice');
  await expect(notice).toContainText('一次性下载(24 小时有效');
  packageHref = await notice.locator('a').getAttribute('href');
  expect(packageHref).toMatch(/^\/package\/[A-Za-z0-9_-]+$/);
  const body = page.locator('body');
  await expect(body).toContainText('agent_id');
  await expect(body).toContainText('zz-cloud1-01');
  await expect(body).toContainText('证书指纹');
  await expect(body).toContainText('manifest sha256');
  await expect(body).toContainText('docker compose up -d');
  await expect(body).toContainText('make build-agent-image');
  // endpoint 端口即物料监听端口:结果卡/脚注必须回显 8443,不能写死 443。
  await expect(body).toContainText('0.0.0.0:8443');
  await expect(body).toContainText('安全组放行 8443');
  await shot(page, 'S9-package');
});

test('安装物料链接只能下载一次,之后返回 410', async ({ page }) => {
  expect(packageHref).not.toBe('');
  const first = await page.request.get(packageHref);
  expect(first.status()).toBe(200);
  expect(first.headers()['content-type']).toContain('application/gzip');
  const buf = await first.body();
  expect(buf.length).toBeGreaterThan(100);
  expect([buf[0], buf[1]]).toEqual([0x1f, 0x8b]);

  const second = await page.request.get(packageHref);
  expect(second.status()).toBe(410);
  await expect.poll(async () => (await second.text()).length).toBeGreaterThan(0);
});

test('伪造 / 过期 token 返回 410', async ({ page }) => {
  const res = await page.request.get('/package/not-a-real-token');
  expect(res.status()).toBe(410);
  expect(await res.text()).toContain('链接无效或已使用');
});

test('重新下载入口(页面链接)已消费后显示失败', async ({ page }) => {
  const res = await page.goto(packageHref);
  expect(res.status()).toBe(410);
  await expect(page.locator('body')).toContainText('链接无效或已使用');
});
