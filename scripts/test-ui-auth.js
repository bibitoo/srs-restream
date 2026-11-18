// 前端「访问密钥」流程回归测试（无需浏览器）
//
// 背景（线上问题）：不带密钥直接打开网页入口（http://host:1986/）时，要反复输入密钥
// 好几次才生效；而捷兔桌面打开入口时一次就进去了。
//
// 原因：首屏 loadAll 是 7 个并发请求，服务端每个都回 401，旧实现让每个 401 各自弹窗 ——
// 一次进页面弹 7 个输入框；中间点一次取消，Promise.all 整体 reject，首屏什么都不渲染，
// 5 秒后的自动刷新再来一轮。桌面打开时 URL 带 ?key=<口令>，首屏就有密钥，所以从不触发。
//
// 本测试验证：
//   1) 无密钥首屏：只弹 1 次输入框，且首屏能渲染出来
//   2) 无密钥首屏点「取消」：只弹 1 次，挂出横幅，不刷屏
//   3) 密钥错误：同一密钥只问一次，之后静默失败并挂横幅
//   4) 后台 5 秒轮询：401 一律不弹框
//   5) 桌面入口带 ?key=<正确口令>：一次都不弹，直接进入
//
// 用法：node scripts/test-ui-auth.js
const fs = require('fs');
const path = require('path');
const vm = require('vm');

const htmlPath = path.join(__dirname, '..', 'control', 'web', 'index.html');
const html = fs.readFileSync(htmlPath, 'utf8');
const m = html.match(/<script>([\s\S]*)<\/script>/);
if (!m) { console.error('未找到 <script> 块'); process.exit(1); }
const js = m[1];

const GOOD_KEY = 'goodkey';

// ---------------- 最小 DOM stub ----------------
function boot({ href = 'http://127.0.0.1:19861/', storedKey = '', answer = GOOD_KEY } = {}) {
  const writes = {};
  const els = {};
  const bump = (id) => { writes[id] = (writes[id] || 0) + 1; };
  const mkEl = (id) => {
    if (els[id]) return els[id];
    els[id] = {
      id, _html: '', textContent: '', style: {}, dataset: {}, className: '', tagName: 'DIV',
      set innerHTML(v) { this._html = v; bump(id); },
      get innerHTML() { return this._html; },
      contains() { return false; },
      addEventListener() {}, appendChild() {}, removeChild() {}, focus() {},
      querySelector() { return null; },
      querySelectorAll() { return []; },
    };
    return els[id];
  };

  const stats = { promptCount: 0, promptValues: [], authed: 0, rejected: 0 };

  const store = { _d: storedKey ? { jetstream_key: storedKey } : {} };

  const sandbox = {
    console, Date, Math, JSON, Number, String, Array, Object, Set, Promise,
    isNaN, parseInt, parseFloat, encodeURIComponent, decodeURIComponent,
    URL, URLSearchParams,
    history: { replaceState() {} },
    localStorage: {
      getItem(k) { return Object.prototype.hasOwnProperty.call(store._d, k) ? store._d[k] : null; },
      setItem(k, v) { store._d[k] = String(v); },
      removeItem(k) { delete store._d[k]; },
    },
    // 定时器全部禁掉：测试自己手动触发轮询，避免 5 秒后台循环干扰
    setTimeout: (fn) => { return 0; },
    clearTimeout: () => {}, setInterval: () => 0, clearInterval: () => {},
    navigator: {},
    document: {
      hidden: false, cookie: '',
      activeElement: { tagName: 'BODY' },
      getElementById: mkEl,
      querySelectorAll: () => [],
      createElement: () => ({ style: {}, appendChild() {}, select() {}, value: '', remove() {}, setAttribute() {}, click() {} }),
      body: { appendChild() {}, removeChild() {} },
    },
    location: { origin: 'http://127.0.0.1:19861', hostname: '127.0.0.1', href },
    // 服务端鉴权模型：X-Access-Key 等于 GOOD_KEY 才 200，否则 401
    fetch: async (url, opts = {}) => {
      const headers = opts.headers || {};
      const key = headers['X-Access-Key'] || '';
      if (key !== GOOD_KEY) {
        stats.rejected++;
        return { ok: false, status: 401, json: async () => ({ error: '访问密钥无效' }) };
      }
      stats.authed++;
      let data = {};
      if (url.indexOf('/api/recordings') === 0) data.recordings = [];
      else if (url.indexOf('/api/streams') === 0) data.streams = [];
      else if (url.indexOf('/api/jobs') === 0) data.jobs = [];
      else if (url.indexOf('/api/targets') === 0) data.targets = [];
      else if (url.indexOf('/api/overview') === 0) data = { srs_version: '8.0.74', streams_active: 0, jobs_running: 0 };
      else if (url.indexOf('/api/settings') === 0) data = {};
      else if (url.indexOf('/api/layouts') === 0) data.layouts = [];
      return { ok: true, status: 200, json: async () => data };
    },
    alert: () => {}, confirm: () => true,
    prompt: (msg, def) => { stats.promptCount++; stats.promptValues.push(def); return answer; },
  };
  sandbox.window = sandbox;
  sandbox.globalThis = sandbox;

  vm.createContext(sandbox);
  vm.runInContext(js, sandbox, { filename: 'ui-under-test.js' });
  return { sandbox, writes, els, stats, store };
}

const realSleep = (ms) => new Promise((r) => global.setTimeout(r, ms));
let pass = 0, fail = 0;
function check(name, cond, extra) {
  if (cond) { pass++; console.log(`  ✅ ${name}`); }
  else { fail++; console.log(`  ❌ ${name}${extra ? ' — ' + extra : ''}`); }
}

(async () => {
  console.log('== 1) 无密钥直接打开网页入口，输入正确密钥 ==');
  {
    const t = boot({ answer: GOOD_KEY });
    await realSleep(120);
    check('只弹 1 次输入框（不是 7 次）', t.stats.promptCount === 1, `弹框次数=${t.stats.promptCount}`);
    check('首屏渲染出直播流表格', (t.writes['streams-box'] || 0) >= 1, `渲染次数=${t.writes['streams-box'] || 0}`);
    check('密钥已存 localStorage', t.store._d.jetstream_key === GOOD_KEY, `存的值=${t.store._d.jetstream_key}`);
    check('横幅未显示', (t.els['keybar'] || {}).className !== 'on', `className=${(t.els['keybar'] || {}).className}`);
  }

  console.log('== 2) 无密钥打开入口，但用户点了「取消」 ==');
  {
    const t = boot({ answer: null });
    await realSleep(120);
    check('只弹 1 次输入框', t.stats.promptCount === 1, `弹框次数=${t.stats.promptCount}`);
    check('挂出「需要访问密钥」横幅', (t.els['keybar'] || {}).className === 'on', `className=${(t.els['keybar'] || {}).className}`);
    check('首屏没有渲染数据（确实未授权）', (t.writes['streams-box'] || 0) === 0, `渲染次数=${t.writes['streams-box'] || 0}`);
  }

  console.log('== 3) 输入了错误密钥 ==');
  {
    const t = boot({ answer: 'wrongkey' });
    await realSleep(120);
    check('同一密钥只问 1 次，不连弹', t.stats.promptCount === 1, `弹框次数=${t.stats.promptCount}`);
    check('挂出横幅', (t.els['keybar'] || {}).className === 'on', `className=${(t.els['keybar'] || {}).className}`);
  }

  console.log('== 4) 后台 5 秒轮询遇 401 不弹框 ==');
  {
    const t = boot({ answer: GOOD_KEY });
    await realSleep(120);
    const before = t.stats.promptCount;
    t.sandbox.setAccessKey('expired');          // 模拟服务端口令被桌面改掉
    await t.sandbox.loadAll('auto');
    check('轮询不弹输入框', t.stats.promptCount === before, `弹框次数=${t.stats.promptCount - before}`);
    check('轮询失败挂横幅', (t.els['keybar'] || {}).className === 'on', `className=${(t.els['keybar'] || {}).className}`);
    // 用户主动点「刷新」时才应该再问一次
    const p = t.sandbox.changeKey();
    await p;
    await realSleep(20);
    check('用户主动改密钥时才弹框', t.stats.promptCount === before + 1, `弹框次数=${t.stats.promptCount - before}`);
  }

  console.log('== 5) 捷兔桌面入口带 ?key=<正确口令> ==');
  {
    const t = boot({ href: 'http://127.0.0.1:19861/?key=' + GOOD_KEY, answer: GOOD_KEY });
    await realSleep(120);
    check('一次都不弹输入框', t.stats.promptCount === 0, `弹框次数=${t.stats.promptCount}`);
    check('首屏直接渲染', (t.writes['streams-box'] || 0) >= 1, `渲染次数=${t.writes['streams-box'] || 0}`);
  }

  console.log(`\n通过 ${pass} 项，失败 ${fail} 项`);
  console.log(fail === 0 ? 'RESULT_OK' : 'RESULT_FAILED');
  process.exit(fail === 0 ? 0 : 1);
})();
