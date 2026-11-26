// S1–S11 页面全部可达 + 关键区块渲染(只读冒烟)。
const { test, expect } = require('@playwright/test');
const { goto, shot } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

const PAGES = [
  ['S2-dashboard', '/', '总览'],
  ['S3-channels', '/channels', '通道'],
  ['S3-channel-import', '/channels/import', 'YAML 导入'],
  ['S4-channel-new', '/channels/new?cloud=cloud1', '新增通道'],
  ['S4-channel-edit', '/channels/edit?cid=ch-cloud1-rds', '编辑通道'],
  ['S5-detail-sessions', '/channel/ch-cloud1-rds?tab=sessions', 'cloud1-rds'],
  ['S5-detail-config', '/channel/ch-cloud1-rds?tab=config', 'cloud1-rds'],
  ['S5-detail-logs', '/channel/ch-cloud1-rds?tab=logs', 'cloud1-rds'],
  ['S5-detail-history', '/channel/ch-cloud1-rds?tab=history', 'cloud1-rds'],
  ['S6-delete-wizard', '/channels/delete/ch-cloud1-web', '删除通道'],
  ['S7-grants', '/grants', '授权矩阵'],
  ['S7-users', '/users', '用户与权限'],
  ['S7-users-matrix', '/users?tab=matrix', '用户与权限'],
  ['S7-users-derive', '/users?tab=derive', '用户与权限'],
  ['S7-user-edit', '/users/edit?name=alice', '编辑用户 alice'],
  ['S8-logs', '/conns', '日志与告警'],
  ['S8-audit', '/conns?tab=audit', '日志与告警'],
  ['S8-alerts', '/conns?tab=alerts', '日志与告警'],
  ['S11-clouds', '/clouds', '云登记表'],
  ['S9-system', '/system', '系统状态'],
  ['S9-agent', '/agent/cloud1', '演示云 · agent 与安装'],
  ['S10-agent-install', '/agent/cloud1/install', 'SSH 远程安装'],
  ['download', '/download', '下载'],
];

for (const [name, url, h1] of PAGES) {
  test(`${name} 渲染 ${url}`, async ({ page }) => {
    const errors = [];
    page.on('pageerror', (e) => errors.push(e.message));
    await goto(page, url, h1);
    await expect(page.locator('header nav a').first()).toBeVisible();
    await shot(page, name);
    expect(errors, `页面 JS 错误: ${errors.join('; ')}`).toEqual([]);
  });
}

test('S8 旧入口 /audit 跳转到日志留痕页', async ({ page }) => {
  await page.goto('/audit');
  await expect(page).toHaveURL(/\/conns\?tab=audit$/);
  await expect(page.locator('h1')).toContainText('日志与告警');
});

test('未知路径返回 404', async ({ page }) => {
  const res = await page.goto('/no-such-page');
  expect(res.status()).toBe(404);
});