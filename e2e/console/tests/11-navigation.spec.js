// 顶部导航、下载页、重新下发、404 兜底。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

test('顶部导航逐项可达', async ({ page }) => {
  const links = [
    ['总览', '/', '总览'],
    ['云登记', '/clouds', '云登记表'],
    ['通道', '/channels', '通道'],
    ['授权', '/grants', '授权矩阵'],
    ['用户', '/users', '用户与权限'],
    ['日志与告警', '/conns', '日志与告警'],
    ['下载', '/download', '下载'],
  ];
  for (const [text, path, h1] of links) {
    await page.goto('/');
    await page.click(`header nav a:has-text("${text}")`);
    await expect(page).toHaveURL(new RegExp(`${path.replace('/', '\\/')}$`));
    await expect(page.locator('h1')).toContainText(h1);
  }
});

test('下载页说明出物料方式与 24 小时一次性', async ({ page }) => {
  await goto(page, '/download', '下载');
  const body = page.locator('body');
  await expect(body).toContainText('agent 安装物料');
  await expect(body).toContainText('一次性');
  await expect(body).toContainText('24 小时');
  await expect(body).toContainText('员工客户端');
  await shot(page, 'download');
});

test('agent 页「重新下发」重建签名配置并提示版本', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  await page.getByRole('button', { name: '重新下发', exact: true }).click();
  await expect(page).toHaveURL(/\/$/);
  await expectFlash(page, /已下发配置 v|配置版本|已构建/);
});

test('通道详情页「重新下发」同样可用', async ({ page }) => {
  await goto(page, '/channel/ch-cloud1-rds?tab=config', 'cloud1-rds');
  await page.getByRole('button', { name: '重新下发', exact: true }).click();
  await expect(page).toHaveURL(/\/$/);
  await expectFlash(page, /已下发配置 v|配置版本|已构建/);
});

test('不存在的通道 / 云提示并回到列表', async ({ page }) => {
  await page.goto('/channel/ch-nope-99');
  await expect(page).toHaveURL(/\/channels$/);
  await expectFlash(page, '通道不存在');

  await page.goto('/agent/nope');
  await expect(page).toHaveURL(/\/clouds$/);
  await expectFlash(page, '云不存在: nope');
});