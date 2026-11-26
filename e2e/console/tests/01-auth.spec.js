// S1 登录:未登录跳转、错误密码、非管理员、TOTP 二次验证、退出、Cookie 属性。
const fs = require('fs');
const { test, expect } = require('@playwright/test');
const paths = require('../support/paths');
const totp = require('../support/totp');
const { expectFlash, shot } = require('../support/ui');

test.use({ storageState: { cookies: [], origins: [] } });
test.describe.configure({ mode: 'serial' });

function secret() {
  return fs.readFileSync(paths.secretFile, 'utf8').trim();
}

async function submitLogin(page, user, pass, code) {
  await page.goto('/login');
  await page.fill('input[name="user"]', user);
  await page.fill('input[name="password"]', pass);
  await page.click('form[action="/login"] button[type="submit"]');
  if (code === undefined) return;
  // 管理员已绑定 TOTP 时,密码通过后先落到 /totp/verify;此处在同一上下文补动态码。
  if (/\/totp\/verify$/.test(page.url())) {
    await page.fill('input[name="code"]', code);
    await page.click('form[action="/totp/verify"] button[type="submit"]');
  }
}

test('未登录访问控制台跳到 /login', async ({ page }) => {
  for (const url of ['/channels', '/users', '/clouds']) {
    await page.goto(url);
    await expect(page).toHaveURL(/\/login$/);
    await expect(page.locator('h1')).toContainText('ZZ 控制台');
  }
  await shot(page, 'S1-login');
});

test('错误密码提示且不建会话', async ({ page }) => {
  await submitLogin(page, paths.adminUser, 'wrong-password');
  await expect(page).toHaveURL(/\/login$/);
  await expectFlash(page, '账号或密码错误');
});

test('非管理员账号被拒绝', async ({ page }) => {
  await submitLogin(page, 'bob', paths.bobPass, '123456');
  await expect(page).toHaveURL(/\/login$/);
  await expectFlash(page, /仅限管理员/);
});

test('管理员登录进入 TOTP 验证,错误码提示,正确码进入总览', async ({ page }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass);
  await expect(page).toHaveURL(/\/totp\/verify$/);
  await expect(page.locator('h1')).toContainText('二次验证');
  await shot(page, 'S1-totp-verify');

  await page.fill('input[name="code"]', '000000');
  await page.click('form[action="/totp/verify"] button[type="submit"]');
  await expect(page).toHaveURL(/\/totp\/verify$/);
  await expectFlash(page, '动态码不正确');

  await page.fill('input[name="code"]', await totp.now(secret()));
  await page.click('form[action="/totp/verify"] button[type="submit"]');
  await expect(page).toHaveURL(paths.baseURL + '/');
  await expect(page.locator('h1')).toContainText('总览');
});

test('会话 Cookie 为 HttpOnly + SameSite=Strict', async ({ page, context }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass, await totp.now(secret()));
  await expect(page).toHaveURL(paths.baseURL + '/');
  const cookies = await context.cookies();
  const sess = cookies.find((c) => c.name === 'zzsess');
  expect(sess, '登录后应有 zzsess').toBeTruthy();
  expect(sess.httpOnly).toBe(true);
  expect(sess.sameSite).toBe('Strict');
});

test('退出登录清会话,之后访问回到 /login', async ({ page }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass, await totp.now(secret()));
  await expect(page.locator('h1')).toContainText('总览');
  await page.click('button:has-text("退出")');
  await expect(page).toHaveURL(/\/login$/);
  await page.goto('/');
  await expect(page).toHaveURL(/\/login$/);
});

test('已绑定 TOTP 后再访问 /totp/setup 会转到验证页', async ({ page }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass);
  await expect(page).toHaveURL(/\/totp\/verify$/);
  await page.goto('/totp/setup');
  await expect(page).toHaveURL(/\/totp\/verify$/);
});

test('连续 5 次失败锁定账号(用非管理员 bob,避免影响管理员)', async ({ page }) => {
  // 第 5 次失败才写入锁定;第 6 次尝试直接返回 ErrLocked。
  for (let i = 0; i < 6; i++) {
    await submitLogin(page, 'bob', `bad-${i}`);
  }
  await expectFlash(page, /锁定 10 分钟/);
});