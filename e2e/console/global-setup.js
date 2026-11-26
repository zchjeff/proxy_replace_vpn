// Playwright globalSetup:准备真实服务端,绑定管理员 TOTP,保存登录态。
const fs = require('fs');
const path = require('path');
const { chromium } = require('@playwright/test');
const paths = require('./support/paths');
const srv = require('./support/server');
const totp = require('./support/totp');

module.exports = async () => {
  paths.ensureDirs();
  for (const f of [paths.stateFile, paths.secretFile, paths.pidFile, paths.serverLog]) {
    fs.rmSync(f, { force: true });
  }

  srv.initServer();
  srv.seed();
  srv.startServer();
  await srv.waitReady();

  const browser = await chromium.launch();
  try {
    const ctx = await browser.newContext({
      baseURL: paths.baseURL,
      locale: 'zh-CN',
      viewport: { width: 1440, height: 900 },
    });
    const page = await ctx.newPage();

    await page.goto('/login');
    await page.fill('input[name="user"]', paths.adminUser);
    await page.fill('input[name="password"]', paths.adminPass);
    await page.click('button[type="submit"]');
    await page.waitForURL('**/totp/setup');

    const notice = await page.locator('.notice.mono').innerText();
    const m = notice.match(/密钥[:：]\s*([A-Z2-7]+)/i);
    if (!m) throw new Error(`未从 TOTP 绑定页读到密钥: ${notice}`);
    const secret = m[1].toUpperCase();
    fs.writeFileSync(paths.secretFile, secret, { mode: 0o600 });

    await page.fill('input[name="code"]', await totp.now(secret));
    await page.click('form[action="/totp/setup"] button[type="submit"]');
    try {
      await page.waitForURL(paths.baseURL + '/', { timeout: 10_000 });
    } catch (err) {
      const url = page.url();
      const flashText = (await page.locator('.flash').count())
        ? await page.locator('.flash').innerText()
        : '(无 flash)';
      await page.screenshot({ path: path.join(paths.shotsDir, 'setup-failure.png'), fullPage: true });
      throw new Error(`TOTP 绑定后仍在 ${url};flash=${flashText}`);
    }
    await page.locator('h1', { hasText: '总览' }).waitFor();

    await ctx.storageState({ path: paths.stateFile });
    console.log(`[zz-e2e] 服务端就绪 ${paths.baseURL}(admin 已绑定 TOTP)`);
    console.log(`[zz-e2e] 产物目录 ${paths.resultsDir}`);
  } catch (err) {
    console.error(`[zz-e2e] 初始化失败,服务端日志尾部:\n${srv.logTail()}`);
    await srv.stopServer();
    throw err;
  } finally {
    await browser.close();
  }
};