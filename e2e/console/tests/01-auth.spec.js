// S1 登录:未登录跳转、错误密码、非管理员、退出、Cookie 属性、锁定。
const { test, expect } = require('@playwright/test');
const paths = require('../support/paths');
const { expectFlash, shot } = require('../support/ui');

test.use({ storageState: { cookies: [], origins: [] } });
test.describe.configure({ mode: 'serial' });

async function submitLogin(page, user, pass) {
  await page.goto('/login');
  await page.fill('input[name="user"]', user);
  await page.fill('input[name="password"]', pass);
  await page.click('form[action="/login"] button[type="submit"]');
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
  await submitLogin(page, 'bob', paths.bobPass);
  await expect(page).toHaveURL(/\/login$/);
  await expectFlash(page, /仅限管理员/);
});

test('管理员登录直接进入总览', async ({ page }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass);
  await expect(page).toHaveURL(paths.baseURL + '/');
  await expect(page.locator('h1')).toContainText('总览');
});

test('会话 Cookie 为 HttpOnly + SameSite=Strict', async ({ page, context }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass);
  await expect(page).toHaveURL(paths.baseURL + '/');
  const cookies = await context.cookies();
  const sess = cookies.find((c) => c.name === 'zzsess');
  expect(sess, '登录后应有 zzsess').toBeTruthy();
  expect(sess.httpOnly).toBe(true);
  expect(sess.sameSite).toBe('Strict');
});

test('退出登录清会话,之后访问回到 /login', async ({ page }) => {
  await submitLogin(page, paths.adminUser, paths.adminPass);
  await expect(page.locator('h1')).toContainText('总览');
  await page.click('button:has-text("退出")');
  await expect(page).toHaveURL(/\/login$/);
  await page.goto('/');
  await expect(page).toHaveURL(/\/login$/);
});

test('连续 5 次失败锁定账号(用非管理员 bob,避免影响管理员)', async ({ page }) => {
  // 第 5 次失败才写入锁定;第 6 次尝试直接返回 ErrLocked。
  for (let i = 0; i < 6; i++) {
    await submitLogin(page, 'bob', `bad-${i}`);
  }
  await expectFlash(page, /锁定 10 分钟/);
});
