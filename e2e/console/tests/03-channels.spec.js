// S3 通道列表:筛选、白名单查看 / 空提交防误清 / 扩大白名单需 TOTP。
const fs = require('fs');
const { test, expect } = require('@playwright/test');
const paths = require('../support/paths');
const totp = require('../support/totp');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

function policyForm(page, cloud) {
  return page
    .locator('form[action="/policy"]')
    .filter({ has: page.locator(`input[name="cloud"][value="${cloud}"]`) });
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

test('状态筛选:停用列表为空(种子通道均启用)', async ({ page }) => {
  await page.goto('/channels?status=' + encodeURIComponent('停用'));
  await expect(page.locator('table tbody')).toContainText('没有匹配的通道');
});

test('白名单展示 cap 与 allowed,空提交被拦截', async ({ page }) => {
  await goto(page, '/channels', '通道');
  const form = policyForm(page, 'cloud1');
  await expect(form).toBeVisible();
  await expect(form.locator('input[name="cidrs"]')).toHaveValue('10.0.0.0/8');
  await expect(form.locator('input[name="ports"]')).toHaveValue('80,3306');

  await form.locator('input[name="cidrs"]').fill('');
  await form.locator('input[name="ports"]').fill('');
  await form.locator('button:has-text("保存白名单")').click();
  await expectFlash(page, /空提交/);

  await page.goto('/channels');
  await expect(policyForm(page, 'cloud1').locator('input[name="cidrs"]')).toHaveValue('10.0.0.0/8');
});

test('扩大端口白名单未填 TOTP 被拒,填对后保存', async ({ page }) => {
  await goto(page, '/channels', '通道');
  let form = policyForm(page, 'cloud1');
  await form.locator('input[name="ports"]').fill('80,3306,443');
  await form.locator('button:has-text("保存白名单")').click();
  await expectFlash(page, '扩大白名单需要输入 TOTP 动态码');

  await page.goto('/channels');
  form = policyForm(page, 'cloud1');
  await expect(form.locator('input[name="ports"]')).toHaveValue('80,3306');

  const secret = fs.readFileSync(paths.secretFile, 'utf8').trim();
  await form.locator('input[name="ports"]').fill('80,3306,443');
  await form.locator('input[name="totp"]').fill(await totp.now(secret));
  await form.locator('button:has-text("保存白名单")').click();
  await expectFlash(page, '白名单已更新');

  await page.goto('/channels');
  await expect(policyForm(page, 'cloud1').locator('input[name="ports"]')).toHaveValue('80,3306,443');
});