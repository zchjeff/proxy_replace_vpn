// S7 用户:创建、组、个人授权、启停、解锁、TOTP 开关、证书区、权限推导。
const { test, expect } = require('@playwright/test');
const paths = require('../support/paths');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

function userRow(page, name) {
  return page.locator('table tbody tr').filter({ hasText: name });
}

test('用户列表展示种子账号与管理员标识', async ({ page }) => {
  await goto(page, '/users', '用户与权限');
  await expect(userRow(page, 'alice')).toContainText('ops');
  await expect(userRow(page, 'bob')).toBeVisible();
  await expect(userRow(page, paths.adminUser)).toContainText('管理员');
  await expect(userRow(page, paths.adminUser)).toContainText('已绑定');
  await shot(page, 'S7-users');
});

test('创建员工 carol(指定初始密码)', async ({ page }) => {
  await goto(page, '/users', '用户与权限');
  await page.fill('form[action="/users/new"] input[name="name"]', 'carol');
  await page.fill('form[action="/users/new"] input[name="password"]', paths.carolPass);
  await page.click('form[action="/users/new"] button');
  await expectFlash(page, /用户 carol 已创建/);
  await expectFlash(page, /初始密码/);
  await expect(userRow(page, 'carol')).toBeVisible();
});

test('编辑 carol:加入 dev 组并追加 web 个人授权', async ({ page }) => {
  await goto(page, '/users/edit?name=carol', '编辑用户 carol');
  await page.check('input[name="group"][value="dev"]');
  await page.click('button:has-text("保存组")');
  await expectFlash(page, 'carol 的组已更新');

  await page.check('input[name="channel"][value="ch-cloud1-web"]');
  await page.click('button:has-text("保存个人授权")');
  await expectFlash(page, 'carol 的个人授权已更新');

  await goto(page, '/users/edit?name=carol', '编辑用户 carol');
  await expect(page.locator('input[name="group"][value="dev"]')).toBeChecked();
  await expect(page.locator('input[name="channel"][value="ch-cloud1-web"]')).toBeChecked();
  await expect(page.locator('body')).toContainText('尚未签发设备证书');
  await shot(page, 'S7-user-edit');
});

test('禁用 / 启用 carol', async ({ page }) => {
  await goto(page, '/users', '用户与权限');
  await userRow(page, 'carol').locator('button:has-text("禁用")').click();
  await expectFlash(page, 'carol 状态: disabled');
  await expect(userRow(page, 'carol')).toContainText('禁用');

  await userRow(page, 'carol').locator('button:has-text("启用")').click();
  await expectFlash(page, 'carol 状态: active');
  await expect(userRow(page, 'carol').locator('.chip.ok')).toContainText('正常');
});

test('生成 / 重置 carol 的 TOTP', async ({ page }) => {
  await goto(page, '/users', '用户与权限');
  await userRow(page, 'carol').locator('button:has-text("生成 TOTP")').click();
  await expectFlash(page, /TOTP 已开启;密钥/);
  await expect(userRow(page, 'carol')).toContainText('已绑定');

  await userRow(page, 'carol').locator('button:has-text("重置 TOTP")').click();
  await expectFlash(page, 'carol 的 TOTP 已关闭');
  await expect(userRow(page, 'carol')).toContainText('未绑定');
});

test('解除登录锁', async ({ page }) => {
  await goto(page, '/users', '用户与权限');
  await userRow(page, 'carol').locator('button:has-text("解锁")').click();
  await expectFlash(page, 'carol 的登录锁已解除');
});

test('权限推导展示 carol 的组与个人授权通道', async ({ page }) => {
  await goto(page, '/users?tab=derive&target=carol', '用户与权限');
  const body = page.locator('body');
  await expect(body).toContainText('carol');
  await expect(body).toContainText('dev');
  await expect(body).toContainText('cloud1-web');
});