// 真实 zz 服务端生命周期:init → CLI 播种 → run → 等控制台就绪。
const { spawn, execFileSync } = require('child_process');
const fs = require('fs');
const path = require('path');
const paths = require('./paths');

function run(args, opts = {}) {
  try {
    return execFileSync(paths.serverBin, args, {
      cwd: paths.REPO,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
      ...opts,
    });
  } catch (err) {
    const out = [err.stdout, err.stderr].filter(Boolean).join('\n');
    throw new Error(`命令失败: zz ${args.join(' ')}\n${out}`);
  }
}

function initServer() {
  fs.rmSync(paths.workDir, { recursive: true, force: true });
  fs.mkdirSync(paths.workDir, { recursive: true });
  run([
    'server', 'init',
    '--config', paths.configFile,
    '--keys-dir', path.join(paths.workDir, 'keys'),
    '--data-dir', path.join(paths.workDir, 'data'),
    '--listen', `127.0.0.1:${paths.tunnelPort}`,
    '--admin-user', paths.adminUser,
    '--admin-password', paths.adminPass,
  ]);
  // init 已写空的 console 段;填入控制台监听与物料目录(agent_image 留空 =
  // registry.example 占位,物料里的镜像引用在联合测试中不实际拉取)。
  const yaml = fs.readFileSync(paths.configFile, 'utf8');
  const filled = yaml.replace(
    /console:\n {4}listen: ""\n {4}package_dir: ""\n {4}agent_image: ""/,
    [
      'console:',
      `    listen: "127.0.0.1:${paths.consolePort}"`,
      `    package_dir: "${path.join(paths.workDir, 'packages')}"`,
      '    agent_image: ""',
    ].join('\n'),
  );
  if (filled === yaml) throw new Error('未能在 server.yaml 中写入 console 段');
  fs.writeFileSync(paths.configFile, filled);
}

function admin(...args) {
  return run(['server', 'admin', '--config', paths.configFile, ...args]);
}

function seed() {
  const fp = 'ab'.repeat(32);
  admin('add-cloud', 'cloud1', '演示云', '--cap', '10.0.0.0/8');
  admin('add-cloud', 'cloud2', '备用云', '--cap', '172.16.0.0/12');
  admin('set-policy', 'cloud1', '--cidrs', '10.0.0.0/8', '--ports', '80,3306');
  admin('add-agent', 'cloud1', 'zz-cloud1-01', '10.9.9.9:7443', fp);
  admin('add-channel', 'cloud1', 'ch-cloud1-rds', 'cloud1-rds', 'tcp', '10.0.0.11:3306', '--max', '6', '--idle', '900');
  admin('add-channel', 'cloud1', 'ch-cloud1-web', 'cloud1-web', 'tcp', '10.0.0.12:80');
  admin('add-group', 'ops');
  admin('add-group', 'dev');
  admin('add-user', 'alice', '--password', paths.alicePass);
  admin('add-user', 'bob', '--password', paths.bobPass);
  admin('user-group', 'alice', 'ops');
  admin('grant', 'ops', 'ch-cloud1-rds');
}

function startServer() {
  const logFd = fs.openSync(paths.serverLog, 'a');
  const child = spawn(paths.serverBin, ['server', 'run', '--config', paths.configFile], {
    cwd: paths.REPO,
    detached: true,
    stdio: ['ignore', logFd, logFd],
  });
  child.unref();
  fs.writeFileSync(paths.pidFile, String(child.pid));
  return child.pid;
}

async function waitReady(timeoutMs = 25_000) {
  const deadline = Date.now() + timeoutMs;
  let lastErr = '';
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`${paths.baseURL}/login`, { redirect: 'manual' });
      if (res.status === 200) return;
      lastErr = `HTTP ${res.status}`;
    } catch (err) {
      lastErr = err.message;
    }
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`控制台 ${paths.baseURL} 未就绪: ${lastErr}\n${logTail()}`);
}

function logTail(lines = 40) {
  try {
    return fs.readFileSync(paths.serverLog, 'utf8').split('\n').slice(-lines).join('\n');
  } catch {
    return '(无日志)';
  }
}

async function stopServer() {
  let pid = 0;
  try {
    pid = Number(fs.readFileSync(paths.pidFile, 'utf8'));
  } catch {
    return;
  }
  if (!pid) return;
  try {
    process.kill(pid, 'SIGTERM');
  } catch {
    return;
  }
  for (let i = 0; i < 40; i++) {
    try {
      process.kill(pid, 0);
    } catch {
      return;
    }
    await new Promise((r) => setTimeout(r, 100));
  }
  try {
    process.kill(pid, 'SIGKILL');
  } catch {
    /* 已退出 */
  }
}

module.exports = { initServer, seed, startServer, waitReady, stopServer, logTail, run };