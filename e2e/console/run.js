#!/usr/bin/env node
// 一键入口:构建 zz / zz-agent → 选空闲端口 → 跑 Playwright。
// 额外参数原样传给 playwright test,例如 `node run.js --grep 通道`。
const { execFileSync, spawnSync } = require('child_process');
const fs = require('fs');
const net = require('net');
const path = require('path');
const paths = require('./support/paths');

function freePort() {
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.unref();
    s.on('error', reject);
    s.listen(0, '127.0.0.1', () => {
      const { port } = s.address();
      s.close(() => resolve(port));
    });
  });
}

function run(cmd, args, opts = {}) {
  console.log(`[zz-e2e] $ ${cmd} ${args.join(' ')}`);
  execFileSync(cmd, args, { cwd: paths.REPO, stdio: 'inherit', ...opts });
}

async function main() {
  const e2eDir = __dirname;
  if (!fs.existsSync(path.join(e2eDir, 'node_modules', '@playwright', 'test'))) {
    console.log('[zz-e2e] 安装 npm 依赖...');
    run('npm', ['ci'], { cwd: e2eDir });
  }

  fs.mkdirSync(path.dirname(paths.serverBin), { recursive: true });
  run('go', ['build', '-trimpath', '-o', paths.serverBin, './cmd/zz'], {
    env: { ...process.env, CGO_ENABLED: '0' },
  });
  run('go', ['build', '-trimpath', '-tags', 'agent', '-o', paths.agentBin, './cmd/zz'], {
    env: { ...process.env, CGO_ENABLED: '0' },
  });

  const env = { ...process.env };
  if (!env.ZZ_E2E_CONSOLE_PORT) env.ZZ_E2E_CONSOLE_PORT = String(await freePort());
  if (!env.ZZ_E2E_TUNNEL_PORT) {
    let p = await freePort();
    while (String(p) === env.ZZ_E2E_CONSOLE_PORT) p = await freePort();
    env.ZZ_E2E_TUNNEL_PORT = String(p);
  }

  const npx = process.platform === 'win32' ? 'npx.cmd' : 'npx';
  const res = spawnSync(npx, ['playwright', 'test', ...process.argv.slice(2)], {
    cwd: e2eDir,
    stdio: 'inherit',
    env,
  });
  if (res.error) throw res.error;
  process.exit(res.status === null ? 1 : res.status);
}

main().catch((err) => {
  console.error('[zz-e2e] 失败:', err.message);
  process.exit(1);
});