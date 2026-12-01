// S4 新增 / 编辑通道:失败不清空表单、字段级错误、越白名单提升确认流、超 cap 上机指引、停用确认页。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

const NEW_URL = '/channels/new?cloud=cloud1';
const EDIT_URL = '/channels/edit?cid=ch-cloud1-01';

async function fillBaseForm(page, { name, target, cid = '' }) {
  await page.selectOption('select[name="cloud"]', 'cloud1');
  if (cid) await page.fill('input[name="channel_id"]', cid);
  await page.fill('input[name="name"]', name);
  await page.fill('input[name="target"]', target);
}

test('新增通道:channel_id 前缀错误留在表单,字段级报错且输入不清空', async ({ page }) => {
  await goto(page, NEW_URL, '新增通道');
  await fillBaseForm(page, { name: 'cloud1-bad', cid: 'ch-wrong-01', target: '10.0.0.22:80' });
  await page.click('button:has-text("保存并下发")');
  await expect(page).toHaveURL(/\/channels\/new/);
  await expect(page.locator('.fielderr')).toContainText(/channel_id 必须以 ch-cloud1- 开头/);
  await expect(page.locator('input[name="channel_id"]')).toHaveValue('ch-wrong-01');
  await expect(page.locator('input[name="name"]')).toHaveValue('cloud1-bad');
});

test('新增通道:通道名前缀错误同栏报错,输入保留', async ({ page }) => {
  await goto(page, NEW_URL, '新增通道');
  await fillBaseForm(page, { name: 'bad-name', cid: 'ch-cloud1-50', target: '10.0.0.22:80' });
  await page.click('button:has-text("保存并下发")');
  await expect(page).toHaveURL(/\/channels\/new/);
  await expect(page.locator('.fielderr')).toContainText(/通道名必须以云标识 cloud1- 为前缀/);
  await expect(page.locator('input[name="name"]')).toHaveValue('bad-name');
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
  await goto(page, EDIT_URL, '编辑通道');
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

test('编辑通道:非法时间段留在表单,字段级报错', async ({ page }) => {
  await goto(page, EDIT_URL, '编辑通道');
  await page.fill('input[name="time_from"]', '25:00');
  await page.fill('input[name="time_to"]', '26:00');
  await page.click('button:has-text("保存并下发")');
  // POST 200 回渲染停留在 action 路径(query 丢失是预期)。
  await expect(page).toHaveURL(/\/channels\/edit/);
  await expect(page.locator('.fielderr')).toContainText(/附加约束不合法/);
  await expect(page.locator('input[name="time_from"]')).toHaveValue('25:00');
});

test('编辑通道:改到未放行端口,先就地确认「提升白名单并保存」再生效', async ({ page }) => {
  await goto(page, EDIT_URL, '编辑通道');
  await page.fill('input[name="target"]', '10.0.0.30:8080');
  await page.click('button:has-text("保存并下发")');

  // 未确认时不保存,就地展开提升确认卡,表单保留。
  await expect(page).toHaveURL(/\/channels\/edit/);
  const card = page.locator('#elevatecard');
  await expect(card).toBeVisible();
  await expect(card).toContainText('端口 8080');
  await expect(page.locator('input[name="target"]')).toHaveValue('10.0.0.30:8080');
  await shot(page, 'S4-elevate-confirm');

  await card.locator('button:has-text("提升白名单并保存")').click();
  await expect(page).toHaveURL(/\/channel\/ch-cloud1-01\?tab=config$/);
  await expectFlash(page, /target: 10\.0\.0\.22:3306 → 10\.0\.0\.30:8080/);

  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  await expect(page.locator('body')).toContainText('10.0.0.30:8080');
});

test('编辑通道:target 超出云 cap 留在表单,给出上机扩 cap 指引', async ({ page }) => {
  await goto(page, EDIT_URL, '编辑通道');
  await page.fill('input[name="target"]', '192.168.1.10:80');
  await page.click('button:has-text("保存并下发")');
  await expect(page).toHaveURL(/\/channels\/edit/);
  const deny = page.locator('#capdeny');
  await expect(deny).toBeVisible();
  await expect(deny).toContainText(/cap 只能在 agent 机器上改/);
  await expect(deny.locator('#capcmd')).toContainText('zz-agent agent cap set');
  await expect(page.locator('input[name="target"]')).toHaveValue('192.168.1.10:80');
  await shot(page, 'S4-cap-deny');
});

test('详情页停用/启用:独立确认页,显示影响面', async ({ page }) => {
  // 新通道默认停用,先走启用分支,再走停用分支
  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  await page.click('a[href="/channel/ch-cloud1-01/toggle"]');
  await expect(page).toHaveURL(/\/channel\/ch-cloud1-01\/toggle$/);
  await expect(page.locator('h1')).toContainText('启用通道');
  await expect(page.locator('body')).toContainText('启用影响');
  await page.locator('form[action="/channels/toggle"] button:has-text("确认启用")').click();
  await expectFlash(page, /已启用/);

  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  await page.click('a[href="/channel/ch-cloud1-01/toggle"]');
  await expect(page.locator('h1')).toContainText('停用通道');
  await expect(page.locator('body')).toContainText('停用影响');
  await page.locator('form[action="/channels/toggle"] button:has-text("确认停用")').click();
  await expectFlash(page, /已停用/);
  await shot(page, 'S5-channel-detail');
});

test('通道连接测试:列表与详情入口,无 agent 时报 E3001 离线', async ({ page }) => {
  await goto(page, '/channels', '通道');
  const row = page.locator('tr').filter({ hasText: 'ch-cloud1-01' });
  await row.locator('form[action="/channels/test"] button').click();
  await expect(page).toHaveURL(/\/channels$/);
  await expectFlash(page, /连接测试失败:ch-cloud1-01 E3001 云 cloud1 隧道离线或尚未上线/);

  await goto(page, '/channel/ch-cloud1-01?tab=config', 'cloud1-app');
  await page.locator('form[action="/channels/test"] button').click();
  await expect(page).toHaveURL(/\/channel\/ch-cloud1-01\?tab=config$/);
  await expectFlash(page, /连接测试失败:ch-cloud1-01 E3001/);
  await shot(page, 'S5-channel-connect-test');
});
