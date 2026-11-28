// S11 云列表 + 接入向导:五步登记、重复登记、元数据、清理确认页、软删标识占用。
const { test, expect } = require('@playwright/test');
const { goto, shot, expectFlash } = require('../support/ui');

test.describe.configure({ mode: 'serial' });

// 向导步1 云身份:登记一行后落到步2(网络)。
async function wizardIdentity(page, { id, display = '', account = '' }) {
  await goto(page, '/clouds/new', '接入新云');
  await page.fill('form[action="/clouds/wizard/identity"] input[name="id"]', id);
  if (display) await page.fill('form[action="/clouds/wizard/identity"] input[name="display"]', display);
  if (account) await page.fill('form[action="/clouds/wizard/identity"] input[name="account"]', account);
  await page.click('form[action="/clouds/wizard/identity"] button:has-text("下一步")');
}

// 向导步2 网络:cap + endpoint。
async function wizardNetwork(page, { id, cap, endpoint = '' }) {
  await expect(page).toHaveURL(new RegExp(`/clouds/new\\?cloud=${id}$`));
  await page.fill('form[action="/clouds/wizard/network"] input[name="cap"]', cap);
  if (endpoint) await page.fill('form[action="/clouds/wizard/network"] input[name="endpoint"]', endpoint);
  await page.click('form[action="/clouds/wizard/network"] button:has-text("下一步")');
}

// 向导步3 初始白名单:默认建议 = cap;提交后落到步4(出物料)。
async function wizardPolicy(page, { id, ports = '' }) {
  await expect(page).toHaveURL(new RegExp(`/clouds/new\\?cloud=${id}$`));
  if (ports) await page.fill('form[action="/clouds/wizard/policy"] input[name="ports"]', ports);
  await page.click('form[action="/clouds/wizard/policy"] button:has-text("下一步")');
}

test('云列表展示种子云、状态徽标与 cap chips;未上线行有「继续接入」', async ({ page }) => {
  await goto(page, '/clouds', '云登记');
  const body = page.locator('body');
  await expect(body).toContainText('cloud1');
  await expect(body).toContainText('演示云');
  await expect(body).toContainText('10.0.0.0/8'); // cap chip
  await expect(body).toContainText('cloud2');
  await expect(body).toContainText('备用云');
  await expect(body).toContainText('等待上线'); // cloud1:已登记 agent,未上线
  await expect(body).toContainText('未装机'); // cloud2:还没出物料
  await expect(body.locator('a:has-text("继续接入")').first()).toBeVisible();
  // 状态轮询:页面挂全量快照属性,新端点返回各云 agent 状态(cloud1 的 agent 从未上线,已被服务端 15s 平拍探测转 offline;cloud2 未装机 → 空串)。
  await expect(page.locator('[data-agents-watch]')).toHaveCount(1);
  const st = await page.request.get('/clouds/status.json');
  expect(st.status()).toBe(200);
  expect(await st.json()).toEqual({ cloud1: 'offline', cloud2: '' });
  await shot(page, 'S11-clouds');
});

test('云连接测试:无 agent 在线时报 E3001 离线', async ({ page }) => {
  await goto(page, '/clouds', '云登记');
  const row = page.locator('tr').filter({ hasText: '演示云' });
  await row.locator('form[action="/clouds/test"] button').click();
  await expect(page).toHaveURL(/\/clouds$/);
  await expectFlash(page, /连接测试失败:云 cloud1 E3001 该云隧道不可用/);
  await shot(page, 'S11-cloud-connect-test');
});

test('向导步1:云标识不合法留在表单,字段级报错', async ({ page }) => {
  await wizardIdentity(page, { id: 'Bad_ID', display: '坏云' });
  await expect(page).toHaveURL(/\/clouds\/wizard\/identity$/);
  await expect(page.locator('.fielderr')).toContainText(/云标识必须小写字母开头/);
  await expect(page.locator('form[action="/clouds/wizard/identity"] input[name="id"]')).toHaveValue('Bad_ID');
  await goto(page, '/clouds', '云登记');
  await expect(page.locator('tbody')).not.toContainText('坏云');
});

test('向导步2:cap 缺失 / 非法被拦,字段级报错且可恢复', async ({ page }) => {
  await wizardIdentity(page, { id: 'cloudx', display: '坏云' });
  await wizardNetwork(page, { id: 'cloudx', cap: ' ' });
  await expect(page).toHaveURL(/\/clouds\/wizard\/network$/);
  await expect(page.locator('.fielderr')).toContainText(/请填本云 VPC 网段 cap/);

  await page.fill('form[action="/clouds/wizard/network"] input[name="cap"]', 'not-a-cidr');
  await page.click('form[action="/clouds/wizard/network"] button:has-text("下一步")');
  await expect(page).toHaveURL(/\/clouds\/wizard\/network$/);
  await expect(page.locator('.fielderr')).toContainText(/cap 网段不是合法 CIDR: not-a-cidr/);

  // 恢复:改对后能继续走完向导(cap 校验只是拦,不锁死)。
  await page.fill('form[action="/clouds/wizard/network"] input[name="cap"]', '172.20.0.0/16');
  await page.click('form[action="/clouds/wizard/network"] button:has-text("下一步")');
  await page.click('form[action="/clouds/wizard/policy"] button:has-text("下一步")');
  await expect(page.locator('body')).toContainText('确认并出物料');
});

test('登记 cloud3:五步向导走到出物料;重复登记被拒', async ({ page }) => {
  await wizardIdentity(page, { id: 'cloud3', display: '第三云', account: 'acct-3' });
  await wizardNetwork(page, { id: 'cloud3', cap: '192.168.0.0/16', endpoint: '1.2.3.4:443' });
  // 步3 初始白名单默认建议 = cap。
  await expect(page.locator('form[action="/clouds/wizard/policy"] input[name="cidrs"]')).toHaveValue('192.168.0.0/16');
  await wizardPolicy(page, { id: 'cloud3' });
  // 步4 出物料:只读确认前三步 + 出物料表单。
  await expect(page.locator('body')).toContainText('确认并出物料');
  await expect(page.locator('body')).toContainText('第三云');
  await expect(page.locator('body')).toContainText('1.2.3.4:443');
  await shot(page, 'S11-wizard-step4');

  // 重复登记:向导步1 就地报错,不覆盖已有云。
  await wizardIdentity(page, { id: 'cloud3', display: '冒充' });
  await expect(page).toHaveURL(/\/clouds\/wizard\/identity$/);
  await expect(page.locator('.fielderr')).toContainText(/拒绝重复登记/);
  await goto(page, '/clouds/new?cloud=cloud3', '接入新云');
  await expect(page.locator('body')).toContainText('第三云');
});

test('保存云元数据(账号 / endpoint,云详情 → 概览)', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const meta = page.locator('form[action="/agent/cloud1/meta"]');
  await meta.locator('input[name="account"]').fill('acct-1');
  await meta.locator('input[name="endpoint"]').fill('10.9.9.9:8443');
  await meta.locator('button:has-text("保存元数据")').click();
  await expectFlash(page, '云 cloud1 登记信息已更新');
  await expect(page.locator('form[action="/agent/cloud1/meta"] input[name="account"]')).toHaveValue('acct-1');
});

test('endpoint 格式非法被拒', async ({ page }) => {
  await goto(page, '/agent/cloud1', '演示云 · agent 与安装');
  const meta = page.locator('form[action="/agent/cloud1/meta"]');
  await meta.locator('input[name="endpoint"]').fill('不是endpoint');
  await meta.locator('button:has-text("保存元数据")').click();
  await expectFlash(page, /endpoint 格式应为/);
});

test('有未删通道的云:清理页列出阻断项,无输名表单', async ({ page }) => {
  await goto(page, '/clouds/del/cloud1', '清理云 演示云');
  const body = page.locator('body');
  await expect(body).toContainText('未删除通道');
  await expect(body).toContainText('cloud1-rds');
  await expect(body).toContainText('先到「通道」页逐条删除');
  await expect(page.locator('button:has-text("执行清理")')).toHaveCount(0);
  await expect(page.locator('a:has-text("去删通道")')).toBeVisible();
  await shot(page, 'S11-cloud-delete-blocked');
});

test('清理 cloudx(cloudx 走完向导后无通道):输名确认后软删', async ({ page }) => {
  await goto(page, '/clouds/del/cloudx', '清理云 坏云');
  await expect(page.locator('button:has-text("执行清理")')).toBeVisible();
  await page.fill('input[name="confirm"]', 'wrong');
  await page.click('button:has-text("执行清理")');
  await expectFlash(page, /请输入云标识 cloudx 以确认清理/);

  await page.fill('input[name="confirm"]', 'cloudx');
  await page.click('button:has-text("执行清理")');
  await expectFlash(page, /已清理\(软删\)/);
  await expect(page.locator('body')).not.toContainText('坏云');
});

test('清理 cloud3 后标识永久占用,向导重新登记被拒', async ({ page }) => {
  await goto(page, '/clouds/del/cloud3', '清理云 第三云');
  await page.fill('input[name="confirm"]', 'cloud3');
  await page.click('button:has-text("执行清理")');
  await expectFlash(page, /已清理\(软删\)/);
  await expect(page.locator('body')).not.toContainText('第三云');

  await wizardIdentity(page, { id: 'cloud3', display: '复活云' });
  await expect(page).toHaveURL(/\/clouds\/wizard\/identity$/);
  await expect(page.locator('.fielderr')).toContainText(/登记失败/);
  await expect(page.locator('.fielderr')).toContainText(/永久不可复用/);
});
