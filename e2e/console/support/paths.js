const path = require('path');
const fs = require('fs');

const REPO = path.resolve(__dirname, '..', '..', '..');

function today() {
  const d = new Date();
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`;
}

const customResultsDir = process.env.ZZ_E2E_RESULTS
  ? path.resolve(REPO, process.env.ZZ_E2E_RESULTS)
  : '';
const resultsDir = customResultsDir || path.join(REPO, 'test-results', today(), 'ui-console');
// Playwright 的 reporter/outputDir 在 globalSetup 之前就会写文件,
// 自定义产物目录必须在模块加载时就建好,否则相对路径会因父目录不存在而失败。
fs.mkdirSync(resultsDir, { recursive: true });

const paths = {
  REPO,
  resultsDir,
  workDir: path.join(resultsDir, 'server'),
  shotsDir: path.join(resultsDir, 'shots'),
  authDir: path.join(resultsDir, '.auth'),
  playwrightOutDir: path.join(resultsDir, 'playwright'),
  htmlReportDir: path.join(resultsDir, 'html-report'),
  jsonReportFile: path.join(resultsDir, 'results.json'),
  stateFile: path.join(resultsDir, '.auth', 'state.json'),
  pidFile: path.join(resultsDir, '.auth', 'server.pid'),
  serverLog: path.join(resultsDir, 'server.log'),
  serverBin: process.env.ZZ_E2E_BIN || path.join(REPO, 'dist', 'e2e', 'zz'),
  agentBin: process.env.ZZ_E2E_AGENT_BIN || path.join(REPO, 'dist', 'e2e', 'zz-agent'),
  configFile: path.join(resultsDir, 'server', 'server.yaml'),
  consolePort: Number(process.env.ZZ_E2E_CONSOLE_PORT || 17801),
  tunnelPort: Number(process.env.ZZ_E2E_TUNNEL_PORT || 17802),
  adminUser: process.env.ZZ_E2E_ADMIN_USER || 'admin',
  adminPass: process.env.ZZ_E2E_ADMIN_PASS || 'E2e-Admin-2026!',
  alicePass: 'E2e-Alice-2026!',
  bobPass: 'E2e-Bob-2026!',
  carolPass: 'E2e-Carol-2026!',
};

paths.baseURL = `http://127.0.0.1:${paths.consolePort}`;

function ensureDirs() {
  for (const d of [paths.workDir, paths.shotsDir, paths.authDir, paths.playwrightOutDir]) {
    fs.mkdirSync(d, { recursive: true });
  }
}

module.exports = Object.assign(paths, { ensureDirs });