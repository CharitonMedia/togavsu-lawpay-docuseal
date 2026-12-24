'use strict';
// One check in a real browser: the links a staff page draws to a core page, in a frame
// with the core's exact sandbox list, open that page when a person clicks them. The
// frame can't move the window it sits in (the list has no allow-top-navigation), so a
// link with target="_top" does nothing; the link has to open a new tab. Everything is
// local and synthetic: a server in this process stands in for the core and the module.
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const http = require('node:http');
const {spawn} = require('node:child_process');

// staffFrameSandbox in the core's internal/modules/http.go. It has no allow-same-origin
// and no allow-top-navigation.
const coreSandbox = 'allow-scripts allow-forms allow-downloads allow-popups allow-popups-to-escape-sandbox';
const framePath = '/m/lawpay-docuseal/panel';
const corePage = '/modules/lawpay-docuseal/agreements';

// The links under test, cut from the page templates as they are written, with the
// template's values filled in. These are the links on staff pages that go to a core
// page. The client portal's Back links keep target="_top": the core's client frame
// allows that.
const staffLinks = [
  {file: 'web/pages.html', count: 2, name: 'the module settings page', cut: /<a href="\{\{\.SettingsLink\}\}"[^>]*>module settings page<\/a>/g,
    fill: {'{{.SettingsLink}}': '/admin?tab=modules'}, opens: '/admin?tab=modules'},
  {file: 'web/pages.html', count: 1, name: 'Admin > Modules > DocuSeal signing > Settings', cut: /<a href="\{\{\.SettingsLink\}\}"[^>]*>Admin &gt;[^<]*<\/a>/g,
    fill: {'{{.SettingsLink}}': '/admin?tab=modules'}, opens: '/admin?tab=modules'},
  {file: 'web/pages.html', count: 1, name: 'the awaiting the client count', cut: /<a href="\{\{\.Link\}\}sent"[^>]*>[^<]*<\/a>/g,
    fill: {'{{.Link}}': '/modules/lawpay-docuseal/agreements?state=', '{{.Sent}}': '2'}, opens: '/modules/lawpay-docuseal/agreements?state=sent'},
  {file: 'web/pages.html', count: 1, name: 'the awaiting countersignature count', cut: /<a href="\{\{\.Link\}\}client_signed"[^>]*>[^<]*<\/a>/g,
    fill: {'{{.Link}}': '/modules/lawpay-docuseal/agreements?state=', '{{.ClientSigned}}': '1'}, opens: '/modules/lawpay-docuseal/agreements?state=client_signed'},
  {file: 'web/pages.html', count: 1, name: 'a signing exception count', cut: /<a href="\{\{\$\.Link\}\}\{\{\.Kind\}\}"[^>]*>[^<]*<\/a>/g,
    fill: {'{{$.Link}}': '/modules/lawpay-docuseal/agreements?kind=', '{{.Kind}}': 'synthetic_kind', '{{.Count}}': '3', '{{.Title}}': 'Synthetic exceptions'},
    opens: '/modules/lawpay-docuseal/agreements?kind=synthetic_kind'},
  {file: 'web/screens.html', count: 1, name: 'a signature request\'s file', cut: /<a href="\{\{\.Href\}\}"[^>]*>\{\{\.Name\}\}<\/a>/g,
    fill: {'{{.Href}}': '/files/synthetic-file', '{{.Name}}': 'synthetic-agreement.pdf'}, opens: '/files/synthetic-file'},
];

function links() {
  const out = [];
  for (const link of staffLinks) {
    const found = fs.readFileSync(link.file, 'utf8').match(link.cut) || [];
    assert.equal(found.length, link.count, link.file + ' draws ' + link.count + ' of ' + link.name);
    found.forEach((html, i) => {
      for (const [from, to] of Object.entries(link.fill)) html = html.split(from).join(to);
      assert.ok(!html.includes('{{'), 'every template value is filled in: ' + html);
      out.push({name: link.name + (found.length > 1 ? ' (' + (i + 1) + ')' : ''), html, opens: link.opens});
    });
  }
  return out;
}

// No other link on a staff page may try to move the window the frame sits in. The four
// that stay are the client portal's: two Back links, and the message page's rooted
// links, which only a client page passes.
test('only the client portal\'s links use target="_top"', () => {
  const left = file => (fs.readFileSync(file, 'utf8').match(/<a [^>]*target="_top"[^>]*>/g) || []);
  assert.deepEqual(left('web/screens.html'), []);
  assert.deepEqual(left('web/pages.html'), [
    '<a href="{{.Href}}"{{if top .Href}} target="_top"{{end}}>',
    '<a href="{{.Back}}"{{if top .Back}} target="_top"{{end}}>',
    '<a href="{{.Back}}" target="_top">',
    '<a href="{{.Back}}" target="_top">',
  ]);
});

function browserPath() {
  for (const named of [process.env.CHROME_BIN, process.env.CHROME_PATH]) {
    if (named && fs.existsSync(named)) return named;
  }
  for (const dir of (process.env.PATH || '').split(path.delimiter)) {
    for (const name of ['google-chrome', 'google-chrome-stable', 'chromium', 'chromium-browser']) {
      const candidate = path.join(dir, name);
      if (dir && fs.existsSync(candidate)) return candidate;
    }
  }
  throw new Error('No Chrome or Chromium was found. Set CHROME_BIN to one.');
}

// The DevTools protocol over the browser's own pipe: JSON messages ended by a zero byte.
class Browser {
  constructor(child) {
    this.child = child;
    this.next = 1;
    this.pending = new Map();
    this.events = [];
    let buffered = '';
    child.stdio[4].setEncoding('utf8');
    child.stdio[4].on('data', chunk => {
      buffered += chunk;
      for (let end = buffered.indexOf('\0'); end >= 0; end = buffered.indexOf('\0')) {
        const message = JSON.parse(buffered.slice(0, end));
        buffered = buffered.slice(end + 1);
        if (message.id) {
          const waiting = this.pending.get(message.id);
          this.pending.delete(message.id);
          if (message.error) waiting.reject(new Error(waiting.method + ': ' + message.error.message));
          else waiting.resolve(message.result);
        } else {
          this.events.push(message);
          if (this.onEvent) this.onEvent(message);
        }
      }
    });
  }
  send(method, params = {}, sessionId) {
    const id = this.next++;
    const message = {id, method, params};
    if (sessionId) message.sessionId = sessionId;
    this.child.stdio[3].write(JSON.stringify(message) + '\0');
    return new Promise((resolve, reject) => this.pending.set(id, {resolve, reject, method}));
  }
}

const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
// Waits for check to give a value. While it gives none, again runs about once a
// second: a click sent before the browser has drawn the frame reaches nothing, so
// the click is repeated until it lands. On a timeout, state says what the page held.
async function until(what, check, {again, state} = {}) {
  for (let waited = 0; waited < 30000; waited += 50) {
    const value = await check();
    if (value !== undefined && value !== false && value !== null) return value;
    if (again && waited > 0 && waited % 1000 === 0) await again();
    await pause(50);
  }
  throw new Error('Timed out waiting for ' + what + (state ? '. ' + await state() : ''));
}

for (const link of links()) {
  test('in the core\'s sandboxed frame, clicking ' + link.name + ' opens the page in a new tab', async t => {
    const server = http.createServer((req, res) => {
      const url = new URL(req.url, 'http://127.0.0.1');
      if (req.method === 'GET' && url.pathname === corePage) {
        res.writeHead(200, {'Content-Type': 'text/html; charset=utf-8'});
        res.end('<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Synthetic core page</title></head><body style="margin:0">' +
          '<iframe title="DocuSeal signing" src="' + framePath + '" sandbox="' + coreSandbox + '" referrerpolicy="no-referrer" style="border:0;display:block;width:800px;height:600px"></iframe></body></html>');
      } else if (req.method === 'GET' && url.pathname === framePath) {
        res.writeHead(200, {'Content-Type': 'text/html; charset=utf-8'});
        res.end('<!doctype html><html lang="en"><head><meta charset="utf-8"><title>DocuSeal signing</title></head><body><main><p id="cell">' + link.html + '</p></main></body></html>');
      } else if (req.method === 'GET' && url.pathname + url.search === link.opens) {
        res.writeHead(200, {'Content-Type': 'text/html; charset=utf-8'});
        res.end('<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Synthetic core record</title></head><body><h1>Synthetic core record</h1></body></html>');
      } else {
        res.writeHead(404);
        res.end();
      }
    });
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
    t.after(() => server.close());
    const origin = 'http://127.0.0.1:' + server.address().port;

    const profile = fs.mkdtempSync(path.join(os.tmpdir(), 'frame-link-'));
    const args = ['--headless=new', '--remote-debugging-pipe', '--no-first-run', '--no-default-browser-check', '--disable-gpu', '--user-data-dir=' + profile];
    // Chrome's own process sandbox needs kernel features a CI runner withholds. This is
    // not the frame's sandbox attribute, which is what the check is about.
    if (process.platform === 'linux') args.push('--no-sandbox');
    const child = spawn(browserPath(), [...args, 'about:blank'], {stdio: ['ignore', 'ignore', 'ignore', 'pipe', 'pipe']});
    const browser = new Browser(child);
    t.after(async () => {
      await Promise.race([browser.send('Browser.close').catch(() => {}), pause(3000)]);
      child.kill();
      await pause(200);
      fs.rmSync(profile, {recursive: true, force: true, maxRetries: 5, retryDelay: 200});
    });

    // Every script world the page and its frames make, wherever the browser runs them.
    const worlds = [];
    browser.onEvent = event => {
      if (event.method === 'Runtime.executionContextCreated') worlds.push({sessionId: event.sessionId, id: event.params.context.id});
      if (event.method === 'Target.attachedToTarget') {
        const session = event.params.sessionId;
        browser.send('Runtime.enable', {}, session).catch(() => {});
        browser.send('Target.setAutoAttach', {autoAttach: true, waitForDebuggerOnStart: false, flatten: true}, session).catch(() => {});
      }
    };
    // Runs an expression in the module's frame and returns its value, or undefined
    // while the frame isn't there.
    const inFrame = async expression => {
      for (const world of [...worlds].reverse()) {
        try {
          const reply = await browser.send('Runtime.evaluate', {contextId: world.id, returnByValue: true,
            expression: 'location.pathname === ' + JSON.stringify(framePath) + ' ? (' + expression + ') : undefined'}, world.sessionId);
          if (!reply.exceptionDetails && reply.result.value !== undefined) return reply.result.value;
        } catch { /* a world that has gone away */ }
      }
      return undefined;
    };
    const click = async (session, point) => {
      for (const type of ['mousePressed', 'mouseReleased']) {
        await browser.send('Input.dispatchMouseEvent', {type, x: point.x, y: point.y, button: 'left', clickCount: 1}, session);
      }
    };
    const pages = () => {
      const seen = new Map();
      for (const event of browser.events) {
        if ((event.method === 'Target.targetCreated' || event.method === 'Target.targetInfoChanged') && event.params.targetInfo.type === 'page') {
          seen.set(event.params.targetInfo.targetId, event.params.targetInfo.url);
        }
        if (event.method === 'Target.targetDestroyed') seen.delete(event.params.targetId);
      }
      return seen;
    };

    await browser.send('Target.setDiscoverTargets', {discover: true});
    const {targetId} = await browser.send('Target.createTarget', {url: 'about:blank'});
    const {sessionId} = await browser.send('Target.attachToTarget', {targetId, flatten: true});
    await browser.send('Emulation.setDeviceMetricsOverride', {width: 1000, height: 800, deviceScaleFactor: 1, mobile: false}, sessionId);
    await browser.send('Page.enable', {}, sessionId);
    await browser.send('Runtime.enable', {}, sessionId);
    await browser.send('Target.setAutoAttach', {autoAttach: true, waitForDebuggerOnStart: false, flatten: true}, sessionId);
    await browser.send('Page.navigate', {url: origin + corePage}, sessionId);

    // The frame sits at the page's top left corner, so a point in it is a point on the page.
    const centre = '(() => { const el = document.querySelector("#cell a"); if (!el || document.readyState !== "complete") return undefined;' +
      ' const r = el.getBoundingClientRect(); return JSON.stringify({x: r.left + r.width / 2, y: r.top + r.height / 2, origin: window.origin}); })()';
    const state = async () => {
      const version = await browser.send('Browser.getVersion').catch(() => ({}));
      return 'Browser ' + version.product + '. The link: ' + link.html + '. Pages: ' + JSON.stringify([...pages()]);
    };
    const at = JSON.parse(await until('the link in the frame', () => inFrame(centre), {state}));
    assert.equal(at.origin, 'null', 'the frame must run without allow-same-origin, as the core frames it');
    const before = pages().size;

    await click(sessionId, at);
    await until('a new tab at ' + link.opens, () => [...pages()].some(([id, url]) => id !== targetId && url === origin + link.opens),
      {state, again: () => pages().size === before ? click(sessionId, at) : undefined});
    assert.equal(pages().get(targetId), origin + corePage, 'the core page stays where it was');
    assert.ok(await inFrame('document.querySelector("#cell a") !== null'), 'the module frame stays where it was');
  });
}
