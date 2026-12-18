const { app, BrowserWindow } = require('electron');
const { spawn } = require('child_process');
const path = require('path');
const os = require('os');
const fs = require('fs');
const http = require('http');

let engine = null, win = null, killing = false;

function enginePath() {
  const name = process.platform === 'win32' ? 'freeai-node.exe' : 'freeai-node';
  return path.join(process.resourcesPath, 'bin', name);
}

function guiPort() {
  try {
    const p = path.join(os.homedir(), '.freeai', 'gui_port');
    if (fs.existsSync(p)) return parseInt(fs.readFileSync(p, 'utf8').trim(), 10) || 41143;
  } catch (e) {}
  return 41143;
}

function waitAndLoad(tries) {
  if (!win) return;
  const port = guiPort();
  const req = http.get({ host: '127.0.0.1', port, path: '/local/state', timeout: 2000 }, res => {
    res.resume();
    win.loadURL('http://127.0.0.1:' + port);
  });
  req.on('error', () => { if (tries > 0) setTimeout(() => waitAndLoad(tries - 1), 500); });
  req.on('timeout', () => { req.destroy(); if (tries > 0) setTimeout(() => waitAndLoad(tries - 1), 500); });
}

function startEngine() {
  engine = spawn(enginePath(), ['gui'], {
    stdio: 'ignore',
    env: Object.assign({}, process.env, { FREEAI_NO_BROWSER: '1' }),
  });
  engine.on('exit', (code, sig) => {
    engine = null;
    if (killing) return;
    console.log('engine exited (' + (sig || code) + '), respawning in 2s');
    setTimeout(() => {
      if (!killing) { startEngine(); waitAndLoad(20); }
    }, 2000);
  });
}

app.whenReady().then(() => {
  if (process.platform === 'darwin' && app.dock && !app.dock.isVisible()) app.dock.show();
  startEngine();
  win = new BrowserWindow({
    width: 440,
    height: 780,
    resizable: false,
    fullscreenable: false,
    maximizable: false,
    backgroundColor: '#000000',
    title: 'FREE.AI',
    autoHideMenuBar: true,
    show: false,
    icon: path.join(process.resourcesPath, 'app', 'icon.png'),
    webPreferences: { nodeIntegration: false, contextIsolation: true },
  });
  win.once('ready-to-show', () => win.show());
  waitAndLoad(120);
});

app.on('window-all-closed', () => {
  killing = true;
  if (engine) engine.kill();
  app.quit();
});
