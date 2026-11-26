// S8 连接日志 / 操作留痕 / 告警 / CSV 导出。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

test('日志页三个 tab 都可渲染', async ({ page }) => {
  await goto(page, '/conns', '日志与告警');
  await expect(page.locator('body')).toContainText('连接日志');
  await page.click('.tabs a:has-text("操作留痕")');
  await expect(page).toHaveURL(/tab=audit/);
  await page.click('.tabs a:has-text("告警")');
  await expect(page).toHaveURL(/tab=alerts/);
  await shot(page, 'S8-logs');
});

test('操作留痕包含登录、建云、建通道、用户与授权动作', async ({ page }) => {
  await goto(page, '/conns?tab=audit', '日志与告警');
  const body = page.locator('body');
  for (const action of ['console.login', 'cloud.add', 'channel.add', 'user.add', 'grant.add']) {
    await expect(body).toContainText(action);
  }
  await expect(body).toContainText('admin');
  await shot(page, 'S8-audit');
});

test('连接日志筛选无结果时显示空态', async ({ page }) => {
  await page.goto('/conns?tab=conns&q=no-such-user');
  await expect(page.locator('body')).toContainText('没有连接记录');
});

test('操作留痕包含通道新增详情', async ({ page }) => {
  await page.goto('/conns?tab=audit');
  await expect(page.locator('body')).toContainText('channel.add');
  await expect(page.locator('body')).toContainText('ch-cloud1-01');
});

test('CSV 导出返回 attachment 且表头正确', async ({ page }) => {
  const res = await page.request.get('/export/conns.csv');
  expect(res.status()).toBe(200);
  const ct = res.headers()['content-type'] || '';
  expect(ct).toContain('text/csv');
  expect(res.headers()['content-disposition'] || '').toContain('attachment');
  const text = await res.text();
  expect(text.split('\n')[0]).toContain(',');
  expect(text.split('\n')[0]).toMatch(/用户|通道|云|开始|结束/);
});

test('告警 tab 空态与已处理提示可渲染', async ({ page }) => {
  await page.goto('/conns?tab=alerts');
  const body = page.locator('body');
  await expect(body).toContainText('告警');
  // 没有真实 agent 握手失败时是空态;有告警则显示处理按钮。
  const hasEmpty = await body.getByText('没有').count();
  const hasResolve = await page.locator('form[action="/alerts/resolve"]').count();
  expect(hasEmpty + hasResolve).toBeGreaterThan(0);
});