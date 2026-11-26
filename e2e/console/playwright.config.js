// ZZ 控制台浏览器级 E2E。服务端由 globalSetup 用真实 zz 二进制拉起,
// 所有用例共用一个已绑定 TOTP 的管理员 storageState。
const { defineConfig, devices } = require('@playwright/test');
const paths = require('./support/paths');

module.exports = defineConfig({
  testDir: './tests',
  outputDir: paths.playwrightOutDir,
  fullyParallel: false,
  workers: 1,
  retries: process.env.CI ? 1 : 0,
  timeout: 45_000,
  expect: { timeout: 8_000 },
  reporter: [
    ['list'],
    ['html', { outputFolder: paths.htmlReportDir, open: 'never' }],
    ['json', { outputFile: paths.jsonReportFile }],
  ],
  use: {
    baseURL: paths.baseURL,
    storageState: paths.stateFile,
    locale: 'zh-CN',
    timezoneId: 'Asia/Shanghai',
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    video: 'off',
    actionTimeout: 10_000,
    navigationTimeout: 15_000,
  },
  projects: [
    {
      name: 'chromium',
      use: { ...devices['Desktop Chrome'], channel: 'chromium', viewport: { width: 1440, height: 900 } },
    },
  ],
  globalSetup: require.resolve('./global-setup'),
  globalTeardown: require.resolve('./global-teardown'),
});