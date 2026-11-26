// Playwright globalSetup:准备真实服务端,保存登录态。
const fs = require('fs');
const path = require('path');
const { chromium } = require('@playwright/test');
const paths = require('./support/paths');
const srv = require('./support/server');

module.exports = async () => {
  paths.ensureDirs();
  for (const f of [paths.stateFile, paths.pidFile, paths.serverLog]) {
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
    try {
      await page.waitForURL(paths.baseURL + '/', { timeout: 10_000 });
    } catch (err) {
      const url = page.url();
      const flashText = (await page.locator('.flash').count())
        ? await page.locator('.flash').innerText()
        : '(无 flash)';
      await page.screenshot({ path: path.join(paths.shotsDir, 'setup-failure.png'), fullPage: true });
      throw new Error(`登录后仍在 ${url};flash=${flashText}`);
    }
    await page.locator('h1', { hasText: '总览' }).waitFor();

    await ctx.storageState({ path: paths.stateFile });
    console.log(`[zz-e2e] 服务端就绪 ${paths.baseURL}(admin 已登录)`);
    console.log(`[zz-e2e] 产物目录 ${paths.resultsDir}`);
  } catch (err) {
    console.error(`[zz-e2e] 初始化失败,服务端日志尾部:\n${srv.logTail()}`);
    await srv.stopServer();
    throw err;
  } finally {
    await browser.close();
  }
};