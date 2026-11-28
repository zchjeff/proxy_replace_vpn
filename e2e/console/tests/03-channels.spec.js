// S3 通道列表:筛选、状态徽标 / 白名单(云详情 → 白名单 tab)编辑与空提交防误清。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

const WL_URL = '/agent/cloud1?tab=whitelist';

function wlForm(page) {
  return page.locator('#wlform');
}

test('列表展示种子通道、云与授权信息', async ({ page }) => {
  await goto(page, '/channels', '通道');
  const rows = page.locator('table tbody tr');
  await expect(rows).toHaveCount(2);
  const body = page.locator('body');
  await expect(body).toContainText('cloud1-rds');
  await expect(body).toContainText('cloud1-web');
  await expect(body).toContainText('ops');
  await expect(body).toContainText('未授权'); // web 没有组授权
  await expect(body).toContainText('10.0.0.11:3306');
  await shot(page, 'S3-channels');
});

test('按关键字与云筛选', async ({ page }) => {
  await page.goto('/channels?q=cloud1-rds');
  await expect(page.locator('table tbody tr')).toHaveCount(1);
  await expect(page.locator('table tbody')).toContainText('cloud1-rds');
  await expect(page.locator('table tbody')).not.toContainText('cloud1-web');

  await page.goto('/channels?cloud=cloud2');
  await expect(page.locator('table tbody')).toContainText('没有匹配的通道');

  await page.goto('/channels?q=cloud1&cloud=cloud1');
  await expect(page.locator('table tbody tr')).toHaveCount(2);
});

test('状态筛选:已停用列表为空(种子通道均启用)', async ({ page }) => {
  await page.goto('/channels?status=' + encodeURIComponent('已停用'));
  await expect(page.locator('table tbody')).toContainText('没有匹配的通道');
});

test('白名单页展示 cap 与 allowed,空提交被拦截并要求二次确认', async ({ page }) => {
  await goto(page, WL_URL, '演示云 · agent 与安装');
  const form = wlForm(page);
  await expect(form.locator('input[name="cidrs"]')).toHaveValue('10.0.0.0/8');
  await expect(form.locator('input[name="ports"]')).toHaveValue('80, 3306');
  await expect(page.locator('body')).toContainText('cap_cidrs');
  await expect(page.locator('body')).toContainText('allowed_cidrs');

  await form.locator('input[name="cidrs"]').fill('');
  await form.locator('input[name="ports"]').fill('');
  await form.locator('button:has-text("保存白名单并下发")').click();
  await expectFlash(page, /空提交/);
  // 空提交被拦后出现二次确认卡,而不是直接清空。
  await expect(page.locator('#wl-confirm-empty')).toBeVisible();
  await expect(page.locator('#wl-confirm-empty button:has-text("确认清空并保存")')).toBeVisible();

  await page.goto(WL_URL);
  await expect(wlForm(page).locator('input[name="cidrs"]')).toHaveValue('10.0.0.0/8');
});

test('扩大端口白名单:保存即下发并展示下发进度', async ({ page }) => {
  await goto(page, WL_URL, '演示云 · agent 与安装');
  const form = wlForm(page);
  await form.locator('input[name="ports"]').fill('80,3306,443');
  await form.locator('button:has-text("保存白名单并下发")').click();
  await expectFlash(page, '云 cloud1 白名单已保存');

  await page.goto(WL_URL);
  await expect(wlForm(page).locator('input[name="ports"]')).toHaveValue('80, 3306, 443');
});
