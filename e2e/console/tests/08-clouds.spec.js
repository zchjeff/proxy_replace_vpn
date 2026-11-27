// S11 云登记表:登记校验、重复登记、元数据、清理前置条件、软删标识占用。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

async function register(page, { id, display, cap, account = '', endpoint = '' }) {
  await page.goto('/clouds');
  await page.fill('form[action="/clouds/new"] input[name="id"]', id);
  await page.fill('form[action="/clouds/new"] input[name="display"]', display);
  await page.fill('form[action="/clouds/new"] input[name="cap"]', cap);
  await page.fill('form[action="/clouds/new"] input[name="account"]', account);
  await page.fill('form[action="/clouds/new"] input[name="endpoint"]', endpoint);
  await page.click('form[action="/clouds/new"] button:has-text("登记")');
}

test('云登记表展示种子云、cap、allowed 与通道计数', async ({ page }) => {
  await goto(page, '/clouds', '云登记表');
  const body = page.locator('body');
  await expect(body).toContainText('cloud1');
  await expect(body).toContainText('演示云');
  await expect(body).toContainText('10.0.0.0/8');
  await expect(body).toContainText('allowed: 10.0.0.0/8');
  await expect(body).toContainText('cloud2');
  await shot(page, 'S11-clouds');
});

test('云连接测试:无 agent 时报 E3001 离线', async ({ page }) => {
  await goto(page, '/clouds', '云登记表');
  const row = page.locator('tr').filter({ hasText: '演示云' });
  await row.locator('form[action="/clouds/test"] button').click();
  await expect(page).toHaveURL(/\/clouds$/);
  await expectFlash(page, /连接测试失败:云 cloud1 E3001 该云隧道不可用/);
  await shot(page, 'S11-cloud-connect-test');
});

test('云标识不合法被拒', async ({ page }) => {
  await register(page, { id: 'Bad_ID', display: '坏云', cap: '192.168.0.0/16' });
  await expect(page).toHaveURL(/\/clouds$/);
  await expectFlash(page, /云标识必须小写字母开头/);
});

test('cap 缺失 / 非法被拒', async ({ page }) => {
  await register(page, { id: 'cloudx', display: '坏云', cap: ' ' });
  await expectFlash(page, /请填本云 VPC 网段 cap/);

  await register(page, { id: 'cloudx', display: '坏云', cap: 'not-a-cidr' });
  await expectFlash(page, /不是合法 CIDR/);
});

test('登记 cloud3 并自动跳到 agent 页;重复登记被拒', async ({ page }) => {
  await register(page, {
    id: 'cloud3',
    display: '第三云',
    cap: '192.168.0.0/16',
    account: 'acct-3',
    endpoint: '1.2.3.4:443',
  });
  await expect(page).toHaveURL(/\/agent\/cloud3$/);
  await expect(page.locator('h1')).toContainText('第三云 · agent 与安装');
  await expectFlash(page, /已登记/);

  await register(page, {
    id: 'cloud3',
    display: '第三云',
    cap: '192.168.0.0/16',
    endpoint: '1.2.3.4:443',
  });
  await expectFlash(page, /拒绝重复登记/);
});

test('保存云元数据(账号 / endpoint,在 agent 页)', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const meta = page.locator('form[action="/agent/cloud1/meta"]');
  await meta.locator('input[name="account"]').fill('acct-1');
  await meta.locator('input[name="endpoint"]').fill('10.9.9.9:8443');
  await meta.locator('button:has-text("保存元数据")').click();
  await expectFlash(page, '云 cloud1 登记信息已更新');
  await expect(page.locator('form[action="/agent/cloud1/meta"] input[name="account"]')).toHaveValue('acct-1');
  await goto(page, '/clouds', '云登记表');
  await expect(page.locator('body')).toContainText('acct-1');
});

test('endpoint 格式非法被拒', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const meta = page.locator('form[action="/agent/cloud1/meta"]');
  await meta.locator('input[name="endpoint"]').fill('不是endpoint');
  await meta.locator('button:has-text("保存元数据")').click();
  await expectFlash(page, /endpoint 格式应为/);
});

test('有未删通道的云不能清理', async ({ page }) => {
  await goto(page, '/clouds', '云登记表');
  const row = page.locator('tr').filter({ hasText: '演示云' });
  page.once('dialog', (d) => d.accept());
  await row.locator('button:has-text("清理")').click();
  await expectFlash(page, /该云还有 \d+ 条未删除通道/);
});

test('清理 cloud3 后标识永久占用,不能重新登记', async ({ page }) => {
  await goto(page, '/clouds', '云登记表');
  const row = page.locator('tr').filter({ hasText: '第三云' });
  page.once('dialog', (d) => d.accept());
  await row.locator('button:has-text("清理")').click();
  await expectFlash(page, /已清理\(软删\)/);
  await expect(page.locator('body')).not.toContainText('第三云');

  await register(page, {
    id: 'cloud3',
    display: '复活云',
    cap: '192.168.0.0/16',
    endpoint: '1.2.3.5:443',
  });
  await expectFlash(page, /登记失败/);
  await expectFlash(page, /永久不可复用/);
});