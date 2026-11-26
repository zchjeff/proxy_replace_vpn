// 各用例共用的 UI 动作与断言。
const fs = require('fs');
const path = require('path');
const { expect } = require('@playwright/test');
const paths = require('./paths');

async function shot(page, name) {
  fs.mkdirSync(paths.shotsDir, { recursive: true });
  await page.screenshot({
    path: path.join(paths.shotsDir, `${name}.png`),
    fullPage: true,
  });
}

function flash(page) {
  return page.locator('.flash');
}

async function expectFlash(page, re) {
  await expect(flash(page)).toContainText(re);
}

async function goto(page, url, title) {
  const res = await page.goto(url);
  expect(res.status(), `${url} 应返回 200`).toBe(200);
  if (title) await expect(page.locator('h1')).toContainText(title);
}

async function postForm(page, action, fields = {}) {
  await page.evaluate(
    ({ action, fields }) => {
      const f = document.createElement('form');
      f.method = 'post';
      f.action = action;
      for (const [k, v] of Object.entries(fields)) {
        const el = document.createElement('input');
        el.type = 'hidden';
        el.name = k;
        el.value = v;
        f.appendChild(el);
      }
      document.body.appendChild(f);
      f.submit();
    },
    { action, fields },
  );
  await page.waitForLoadState('load');
}

module.exports = { shot, flash, expectFlash, goto, postForm };