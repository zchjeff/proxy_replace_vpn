// S2 总览:关键卡片、种子通道、四层防护与告警区。
const { test, expect } = require('@playwright/test');
const { goto, shot } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

test('总览展示 KPI、通道、四层防护与最近变更', async ({ page }) => {
  await goto(page, '/', '总览');

  await expect(page.locator('.kpi')).toHaveCount(4);
  await expect(page.locator('h2', { hasText: '四层防护' })).toBeVisible();
  await expect(page.locator('h2', { hasText: '最近变更' })).toBeVisible();

  const body = page.locator('body');
  await expect(body).toContainText('cloud1-rds');
  await expect(body).toContainText('cloud1-web');
  await expect(body).toContainText('演示云');
  await expect(body).toContainText('10.0.0.11:3306');
  await expect(body).toContainText('等待上线');
  await shot(page, 'S2-dashboard');
});

test('总览的通道表可跳到通道详情', async ({ page }) => {
  await goto(page, '/', '总览');
  await page.click('a:has-text("cloud1-rds")');
  await expect(page).toHaveURL(/\/channel\/ch-cloud1-rds/);
  await expect(page.locator('h1')).toContainText('cloud1-rds');
});

test('总览带 30 秒自动刷新脚本', async ({ page }) => {
  await page.goto('/');
  const html = await page.content();
  expect(html).toMatch(/setTimeout/);
  expect(html).toMatch(/30/);
});