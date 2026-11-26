// S6 删除向导:输入全名确认 → 四步结果 → 名称/ID 永久占用。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

const CID = 'ch-cloud1-02';
const NAME = 'cloud1-temp';

test('先建一条用后即删的通道', async ({ page }) => {
  await goto(page, '/channels/new?cloud=cloud1', '新增通道');
  await page.fill('input[name="channel_id"]', CID);
  await page.fill('input[name="name"]', NAME);
  await page.fill('input[name="target"]', '10.0.0.11:3306');
  await page.click('button:has-text("保存并下发")');
  await expect(page).toHaveURL(new RegExp(`/channel/${CID}\\?tab=config`));
  await expectFlash(page, `通道 ${CID} 已创建`);
});

test('删除页展示四步影响范围', async ({ page }) => {
  await goto(page, `/channels/delete/${CID}`, `删除通道 ${NAME}`);
  await expect(page.locator('.stepper .step')).toHaveCount(4);
  await expect(page.locator('.stepper .step.on')).toHaveCount(1);
  await expect(page.locator('body')).toContainText('永久占用');
  await shot(page, 'S6-delete-wizard');
});

test('确认名不完整时拒绝删除并留在向导', async ({ page }) => {
  await goto(page, `/channels/delete/${CID}`, '删除通道');
  await page.fill('input[name="confirm"]', 'wrong-name');
  await page.click('button:has-text("执行删除")');
  await expect(page).toHaveURL(new RegExp(`/channels/delete/${CID}$`));
  await expectFlash(page, new RegExp(`请输入完整通道名 ${NAME}`));

  await page.goto('/channels');
  await expect(page.locator('table tbody')).toContainText(NAME);
});

test('输入完整通道名完成四步删除', async ({ page }) => {
  await goto(page, `/channels/delete/${CID}`, '删除通道');
  await page.fill('input[name="confirm"]', NAME);
  await page.click('button:has-text("执行删除")');
  await expect(page).toHaveURL(new RegExp(`/channels/delete/${CID}$`));
  await expect(page.locator('h1')).toContainText(`删除通道 ${NAME}`);
  const body = page.locator('body');
  await expect(body).toContainText('执行结果');
  await expect(body).toContainText('软删除通道');
  await expect(body).toContainText('通道名永久占用');
  await expect(body).toContainText('断开存量会话');
  await shot(page, 'S6-delete-done');

  await page.click('a:has-text("返回通道列表")');
  await expect(page.locator('table tbody')).not.toContainText(NAME);
});

test('已删 channel_id 重建被永久占用拦截', async ({ page }) => {
  await goto(page, '/channels/new?cloud=cloud1', '新增通道');
  await page.fill('input[name="channel_id"]', CID);
  await page.fill('input[name="name"]', 'cloud1-temp2');
  await page.fill('input[name="target"]', '10.0.0.11:3306');
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, /创建通道失败/);
  await expectFlash(page, /永久不可复用/);
});

test('已删通道名换 ID 重建同样被拦截', async ({ page }) => {
  await goto(page, '/channels/new?cloud=cloud1', '新增通道');
  await page.fill('input[name="channel_id"]', 'ch-cloud1-77');
  await page.fill('input[name="name"]', NAME);
  await page.fill('input[name="target"]', '10.0.0.11:3306');
  await page.click('button:has-text("保存并下发")');
  await expectFlash(page, /创建通道失败/);
  await expectFlash(page, /永久不可复用/);
});