// S7 授权矩阵 + 权限推导。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

async function matrixCell(page, group, channelName) {
  const headers = await page.locator('table.matrix thead th').allInnerTexts();
  const col = headers.findIndex((t) => t.includes(channelName));
  expect(col, `矩阵里应有通道列 ${channelName}`).toBeGreaterThan(0);
  const row = page.locator('table.matrix tbody tr').filter({ hasText: group });
  return row.locator('td').nth(col).locator('input[type="checkbox"]');
}

test('矩阵展示种子组与组授权,权限推导可算通道', async ({ page }) => {
  await goto(page, '/grants', '授权矩阵');
  const body = page.locator('body');
  await expect(body).toContainText('ops');
  await expect(body).toContainText('dev');
  await expect(await matrixCell(page, 'ops', 'cloud1-rds')).toBeChecked();
  await shot(page, 'S7-grants');

  await goto(page, '/users?tab=derive&target=alice', '用户与权限');
  await expect(page.locator('body')).toContainText('alice');
  await expect(page.locator('body')).toContainText('cloud1-rds');
  await shot(page, 'S7-derive');
});

test('新建组并给 dev 勾选 web 通道', async ({ page }) => {
  await goto(page, '/grants', '授权矩阵');
  await page.fill('form[action="/grants/new-group"] input[name="name"]', '质量组');
  await page.click('form[action="/grants/new-group"] button');
  await expectFlash(page, /质量组 已创建/);
  await expect(page.locator('body')).toContainText('质量组');

  const cell = await matrixCell(page, 'dev', 'cloud1-web');
  await expect(cell).not.toBeChecked();
  await Promise.all([page.waitForNavigation(), cell.check()]);
  await expectFlash(page, /已授权组 dev → ch-cloud1-web/);
  await page.goto('/grants');
  await expect(await matrixCell(page, 'dev', 'cloud1-web')).toBeChecked();
});

test('用户矩阵页与授权页一致', async ({ page }) => {
  await goto(page, '/users?tab=matrix', '用户与权限');
  await expect(await matrixCell(page, 'dev', 'cloud1-web')).toBeChecked();
  await expect(await matrixCell(page, 'ops', 'cloud1-rds')).toBeChecked();
  await shot(page, 'S7-users-matrix');
});

test('取消勾选即撤权并留痕', async ({ page }) => {
  await goto(page, '/grants', '授权矩阵');
  const cell = await matrixCell(page, 'dev', 'cloud1-web');
  page.once('dialog', d => d.accept());
  await Promise.all([page.waitForNavigation(), cell.uncheck()]);
  await expectFlash(page, /已撤销组 dev → ch-cloud1-web/);
  await page.goto('/conns?tab=audit');
  await expect(page.locator('body')).toContainText('grant.revoke');
});