// S4 新增 / 编辑通道:前缀校验、预检三分支、TOTP 提权、限制字段、启停。
const fs = require('fs');
const { test, expect } = require('@playwright/test');
const paths = require('../support/paths');
const totp = require('../support/totp');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

const NEW_URL = '/channels/new?cloud=cloud1';

async function fillBaseForm(page, { name, target, cid = '' }) {
  await page.selectOption('select[name="cloud"]', 'cloud1');
  if (cid) await page.fill('input[name="channel_id"]', cid);
  await page.fill('input[name="name"]', name);
  await page.fill('input[name="target"]', target);
}

test('新增通道:channel_id 前缀错误被拦', async ({ page }) => {
  await goto(page, NEW_URL, '新增通道');
  await fillBaseForm(page, { name: 'cloud1-bad', cid: 'ch-wrong-01', target: '10.0.0.22:80' });
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, /channel_id 必须以 ch-cloud1- 开头/);
});

test('新增通道:通道名前缀错误被拦', async ({ page }) => {
  await goto(page, NEW_URL, '新增通道');
  await fillBaseForm(page, { name: 'bad-name', cid: 'ch-cloud1-50', target: '10.0.0.22:80' });
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, /通道名必须以云标识 cloud1- 为前缀/);
});

test('新增通道:留空自动分配 ID,限制/时间段/授权组全部落库', async ({ page }) => {
  await goto(page, NEW_URL, '新增通道');
  await fillBaseForm(page, { name: 'cloud1-app', target: '10.0.0.22:3306' });
  await page.selectOption('select[name="proto"]', 'udp');
  await page.fill('input[name="max_sessions"]', '3');
  await page.fill('input[name="idle_timeout_s"]', '600');
  await page.fill('input[name="time_from"]', '09:00');
  await page.fill('input[name="time_to"]', '18:00');
  await page.fill('input[name="bandwidth_kbps"]', '512');
  await page.check('input[name="group"][value="dev"]');
  await page.click('button:has-text("保存并下发")');

  await expect(page).toHaveURL(/\/channel\/ch-cloud1-01\?tab=config$/);
  await expectFlash(page, '通道 ch-cloud1-01 已创建');
  await expect(page.locator('h1')).toContainText('cloud1-app');

  const body = page.locator('body');
  await expect(body).toContainText('10.0.0.22:3306');
  await expect(body).toContainText('udp');
  await expect(body).toContainText('09:00–18:00');
  await expect(body).toContainText('512 KB/s');
  await expect(body).toContainText('组 dev');
  await expect(body).toContainText('期望版本');
  await expect(body).toContainText('一致性');
  await shot(page, 'S4-channel-created');
});

test('编辑通道:改并发/超时/限速/时间段,留痕展示 before → after', async ({ page }) => {
  await goto(page, '/channels/edit?cid=ch-cloud1-01', '编辑通道');
  await page.fill('input[name="max_sessions"]', '5');
  await page.fill('input[name="idle_timeout_s"]', '300');
  await page.fill('input[name="bandwidth_kbps"]', '256');
  await page.fill('input[name="time_from"]', '08:30');
  await page.fill('input[name="time_to"]', '19:00');
  await page.click('button:has-text("保存并下发")');

  await expect(page).toHaveURL(/\/channel\/ch-cloud1-01\?tab=config$/);
  await expectFlash(page, /并发上限: 3 → 5/);
  await expectFlash(page, /空闲超时: 600s → 300s/);
  await expectFlash(page, /单会话限速: 512KB\/s → 256KB\/s/);

  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  const body = page.locator('body');
  await expect(body).toContainText('08:30–19:00');
  await expect(body).toContainText('256 KB/s');
  await page.click('a:has-text("变更历史")');
  await expect(page.locator('table tbody')).toContainText('channel.edit');
  await expect(page.locator('table tbody')).toContainText('3 → 5');
  await shot(page, 'S5-channel-history');
});

test('编辑通道:非法时间段被拦', async ({ page }) => {
  await goto(page, '/channels/edit?cid=ch-cloud1-01', '编辑通道');
  await page.fill('input[name="time_from"]', '25:00');
  await page.fill('input[name="time_to"]', '26:00');
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, /附加约束不合法/);
});

test('编辑通道:改到未放行端口,勾选提升但不填 TOTP 被拒', async ({ page }) => {
  await goto(page, '/channels/edit?cid=ch-cloud1-01', '编辑通道');
  await page.fill('input[name="target"]', '10.0.0.30:8080');
  await page.check('input[name="elevate"]');
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, '提升白名单需要输入 TOTP 动态码');
});

test('编辑通道:填 TOTP 后提升白名单成功并立即下发', async ({ page }) => {
  const secret = fs.readFileSync(paths.secretFile, 'utf8').trim();
  await goto(page, '/channels/edit?cid=ch-cloud1-01', '编辑通道');
  await page.fill('input[name="target"]', '10.0.0.30:8080');
  await page.check('input[name="elevate"]');
  await page.fill('input[name="totp"]', await totp.now(secret));
  await page.click('button:has-text("保存并下发")');
  await expect(page).toHaveURL(/\/channel\/ch-cloud1-01\?tab=config$/);
  await expectFlash(page, /target: 10\.0\.0\.22:3306 → 10\.0\.0\.30:8080/);

  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  await expect(page.locator('body')).toContainText('10.0.0.30:8080');
});

test('编辑通道:target 超出云 cap 被拒绝', async ({ page }) => {
  await goto(page, '/channels/edit?cid=ch-cloud1-01', '编辑通道');
  await page.fill('input[name="target"]', '192.168.1.10:80');
  await page.check('input[name="elevate"]');
  const secret = fs.readFileSync(paths.secretFile, 'utf8').trim();
  await page.fill('input[name="totp"]', await totp.now(secret));
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, /cap/);
});

test('详情页停用/启用通道', async ({ page }) => {
  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  await page.locator('form[action="/channels/toggle"] button').click();
  await expectFlash(page, /已停用/);
  await expect(page.locator('body')).toContainText('停用');
  await page.locator('form[action="/channels/toggle"] button').click();
  await expectFlash(page, /已启用/);
  await shot(page, 'S5-channel-detail');
});