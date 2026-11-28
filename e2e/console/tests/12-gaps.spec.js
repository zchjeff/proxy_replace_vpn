// S3 YAML 导入 / S5 配置包 / S9 系统状态:补原型差距后的回归。
const { test, expect } = require('@playwright/test');
const { goto, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

test('S3 YAML 导入:先预览差异,确认后才写入', async ({ page }) => {
  await goto(page, '/channels/import', 'YAML 导入');
  const yaml = [
    'channels:',
    '  - name: cloud1-yaml',
    '    cloud: cloud1',
    '    channel_id: ch-cloud1-yaml',
    '    target: 10.0.0.13:3306',
    '    groups: [dev]',
    '    max_sessions: 2',
    '    idle_timeout: 15m',
  ].join('\n');
  await page.fill('textarea[name="yaml"]', yaml);
  await page.click('button:has-text("解析并预览差异")');
  await expect(page.locator('body')).toContainText('差异预览');
  await expect(page.locator('body')).toContainText('cloud1-yaml');
  await expect(page.locator('body')).toContainText('新增');

  await page.click('button:has-text("确认写入")');
  await page.waitForURL(/\/channels$/);
  await expect(page.locator('body')).toContainText(/YAML 导入完成:新增 1/);
  await expect(page.locator('table tbody')).toContainText('cloud1-yaml');
});

test('S3 YAML 导入:越界目标被预览拒绝,不写库', async ({ page }) => {
  await goto(page, '/channels/import', 'YAML 导入');
  const yaml = [
    'channels:',
    '  - name: cloud1-bad',
    '    cloud: cloud1',
    '    target: 10.0.0.14:5432',
    '    groups: [dev]',
  ].join('\n');
  await page.fill('textarea[name="yaml"]', yaml);
  await page.click('button:has-text("解析并预览差异")');
  await expect(page.locator('body')).toContainText('错误');
  await expect(page.locator('body')).toContainText(/端口 5432 不在 allowed_ports 内/);
  await expect(page.locator('button:has-text("确认写入")')).toBeDisabled();
});

test('S5 查看配置包:返回已签名 blob 与版本/sha 头', async ({ page }) => {
  await goto(page, '/channel/ch-cloud1-web?tab=config', 'cloud1-web');
  await page.getByRole('button', { name: '重新下发配置' }).click();
  await page.waitForTimeout(300);
  await goto(page, '/channel/ch-cloud1-web?tab=config', 'cloud1-web');
  const resp = await page.request.get('/channel/ch-cloud1-web/bundle');
  expect(resp.status()).toBe(200);
  expect(resp.headers()['x-zz-config-version']).toBeTruthy();
  expect(resp.headers()['x-zz-config-sha256']).toMatch(/^[0-9a-f]{64}$/);
  const body = await resp.text();
  expect(body).toContain('ch-cloud1-web');
});

test('S9 系统状态:ZZ 本体 / agent 卡片 / 证书 / 全局按钮', async ({ page }) => {
  await goto(page, '/system', '系统状态');
  const body = page.locator('body');
  await expect(body).toContainText('ZZ 本体');
  await expect(body).toContainText('后端失败率');
  await expect(body).toContainText('证书与轮换');
  await expect(body).toContainText('连通性自检');
  await page.getByRole('button', { name: '全部重新下发' }).click();
  await expectFlash(page, /全部重新下发/);
});

test('S10 探测可达:死地址返回不可达但仍留在 agent 页', async ({ page }) => {
  // 出物料表单在 云详情 → 安装与升级(package)标签页。
  await goto(page, '/agent/cloud1?tab=package', '演示云 · agent 与安装');
  const form = page.locator('#package');
  await form.locator('input[name="endpoint"]').fill('127.0.0.1:9');
  await form.getByRole('button', { name: '探测可达' }).click();
  await expect(page).toHaveURL(/\/agent\/cloud1$/);
  await expect(page.locator('body')).toContainText(/探测 127\.0\.0\.1:9/);
  await expect(page.locator('body')).toContainText('不可达');
});

test('S6 删除结果逐条展示,含客户端停监听确认数', async ({ page }) => {
  await goto(page, '/channels/delete/ch-cloud1-yaml', 'cloud1-yaml');
  await page.fill('input[name="confirm"]', 'cloud1-yaml');
  await page.click('button:has-text("执行删除")');
  const body = page.locator('body');
  await expect(body).toContainText('客户端停监听');
  await expect(body).toContainText(/已确认/);
  await expect(body).toContainText('下发删除配置');
});
