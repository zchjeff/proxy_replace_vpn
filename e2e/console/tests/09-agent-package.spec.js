// S9 / S10 agent 页、安装包一次性下载、SSH 装机表单校验。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

let packageHref = '';

test('agent 页展示运行状态、白名单、已登记 agent、隧道指纹', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const body = page.locator('body');
  await expect(body).toContainText('zz-cloud1-01');
  await expect(body).toContainText('10.9.9.9:7443');
  await expect(body).toContainText('cap_cidrs');
  await expect(body).toContainText('allowed_cidrs');
  await expect(body).toContainText('隧道固定');
  await expect(body).toContainText('生成安装包');
  await expect(body).toContainText('重新下发');
  await shot(page, 'S9-agent');
});

test('SSH 远程安装表单预填 endpoint / cap,缺主机被拦', async ({ page }) => {
  await goto(page, '/agent/cloud1/install', 'SSH 远程安装');
  await expect(page.locator('input[name="host"]')).toHaveValue('10.9.9.9');
  await expect(page.locator('input[name="port"]')).toHaveValue('22');
  // 摘掉 host 的 required,让空值直达服务端校验(浏览器校验会拦住提交)。
  await page.$eval('input[name="host"]', (el) => el.removeAttribute('required'));
  await page.fill('input[name="host"]', '');
  await page.click('button:has-text("生成安装包并 SSH 安装")');
  await expect(page.locator('body')).toContainText('请填写 SSH 主机与 agent endpoint');
  await shot(page, 'S10-agent-install');
});

test('生成 agent 安装包:一次性链接与指纹/ manifest 展示', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const form = page.locator('#package');
  await expect(form.locator('input[name="endpoint"]')).toHaveValue('10.9.9.9:8443');
  await form.locator('button:has-text("生成安装包")').click();

  await expect(page).toHaveURL(/\/agent\/cloud1\?token=/);
  await expectFlash(page, /安装包已生成/);
  const notice = page.locator('#package .notice');
  await expect(notice).toContainText('一次性下载(24 小时有效)');
  packageHref = await notice.locator('a').getAttribute('href');
  expect(packageHref).toMatch(/^\/package\/[A-Za-z0-9_-]+$/);
  const body = page.locator('body');
  await expect(body).toContainText('agent_id');
  await expect(body).toContainText('zz-cloud1-01');
  await expect(body).toContainText('证书指纹');
  await expect(body).toContainText('manifest sha256');
  await shot(page, 'S9-package');
});

test('安装包链接只能下载一次,之后返回 410', async ({ page }) => {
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