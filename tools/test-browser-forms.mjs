// Real browser regression using Chromium DevTools over a private pipe. No
// package installation or network dependency; test credentials/data only.
import assert from 'node:assert/strict';
import {spawn} from 'node:child_process';
import {readFile, mkdir} from 'node:fs/promises';
import {join} from 'node:path';
import {setTimeout as delay} from 'node:timers/promises';

const [browser, origin, scratch, opml] = process.argv.slice(2);
assert.match(origin, /^https:\/\/127\.0\.0\.1:\d+$/);
const downloads = join(scratch, 'downloads');
await mkdir(downloads);
const chrome = spawn(browser, [
  '--headless=new', '--no-sandbox', '--disable-dev-shm-usage',
  '--disable-background-networking', '--disable-component-update',
  '--disable-sync', '--no-first-run', '--no-default-browser-check',
  '--no-proxy-server', '--ignore-certificate-errors',
  `--user-data-dir=${join(scratch, 'browser')}`, '--remote-debugging-pipe', 'about:blank',
], {stdio: ['ignore', 'ignore', 'pipe', 'pipe', 'pipe']});
chrome.stderr.resume();
let sequence = 0, received = Buffer.alloc(0), eventError;
const pending = new Map(), listeners = new Map();
const failPending = (error) => {
  eventError ??= error;
  for (const {reject, timer} of pending.values()) { clearTimeout(timer); reject(error); }
  pending.clear();
};
chrome.on('error', failPending);
chrome.on('exit', (code) => failPending(new Error(`browser exited (${code})`)));
chrome.stdio[3].on('error', failPending);
function send(method, params = {}, sessionId) {
  if (eventError) return Promise.reject(eventError);
  const id = ++sequence;
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => { pending.delete(id); reject(new Error(`CDP timeout: ${method}`)); }, 10000);
    pending.set(id, {resolve, reject, timer});
    chrome.stdio[3].write(JSON.stringify({id, method, params, ...(sessionId ? {sessionId} : {})}) + '\0');
  });
}
chrome.stdio[4].on('data', (chunk) => {
  try {
    received = Buffer.concat([received, chunk]);
    assert(received.length <= 4 * 1024 * 1024, 'oversize browser message');
    let end;
    while ((end = received.indexOf(0)) !== -1) {
      const msg = JSON.parse(received.subarray(0, end).toString());
      received = received.subarray(end + 1);
      if (msg.id) {
        const entry = pending.get(msg.id);
        if (!entry) continue;
        pending.delete(msg.id); clearTimeout(entry.timer);
        if (msg.error) entry.reject(new Error(msg.error.message)); else entry.resolve(msg.result);
      } else {
        const listener = listeners.get(msg.method);
        if (listener) Promise.resolve(listener(msg.params, msg.sessionId)).catch(failPending);
      }
    }
  } catch (err) { failPending(err); }
});
try {
  const {targetId} = await send('Target.createTarget', {url: 'about:blank'});
  const {sessionId} = await send('Target.attachToTarget', {targetId, flatten: true});
  const page = (method, params) => send(method, params, sessionId);
  // Never forward synthetic credentials to any other origin; block page
  // requests outside the local test server. Do not synthesize Origin/Cookie.
  const authAttempts = new Map();
  listeners.set('Fetch.requestPaused', async (event, sid) => {
    const method = new URL(event.request.url).origin === origin ? 'Fetch.continueRequest' : 'Fetch.failRequest';
    await send(method, {requestId: event.requestId, ...(method === 'Fetch.failRequest' ? {errorReason: 'BlockedByClient'} : {})}, sid);
  });
  listeners.set('Fetch.authRequired', async (event, sid) => {
    const attempts = (authAttempts.get(event.requestId) || 0) + 1;
    authAttempts.set(event.requestId, attempts);
    const allowed = new URL(event.request.url).origin === origin && event.authChallenge.source === 'Server' && attempts === 1;
    await send('Fetch.continueWithAuth', {requestId: event.requestId, authChallengeResponse: allowed ? {response: 'ProvideCredentials', username: 'test', password: 'synthetic-password-long'} : {response: 'CancelAuth'}}, sid);
  });
  await page('Page.enable');
  await page('Runtime.enable');
  await page('Fetch.enable', {handleAuthRequests: true});
  await send('Browser.setDownloadBehavior', {behavior: 'allow', downloadPath: downloads});
  await page('Emulation.setEmulatedMedia', {features: [{name: 'prefers-color-scheme', value: 'dark'}]});
  async function evaluate(expression) {
    const result = await page('Runtime.evaluate', {expression, returnByValue: true});
    if (result.exceptionDetails) throw new Error('browser evaluation failed');
    return result.result.value;
  }
  async function waitFor(expression, label) {
    for (let i = 0; i < 80; i++) {
      if (eventError) throw eventError;
      try { if (await evaluate(expression)) return; } catch (err) { if (eventError) throw err; }
      await delay(100);
    }
    throw new Error(`browser did not reach ${label}`);
  }
  async function navigate(path, title) {
    const result = await page('Page.navigate', {url: origin + path});
    if (result.errorText) throw new Error(`navigation failed: ${result.errorText}`);
    await waitFor(`location.pathname === ${JSON.stringify(path)} && document.readyState === 'complete' && document.querySelector('h1')?.textContent.trim() === ${JSON.stringify(title)}`, title);
  }
  async function viewport(width) {
    await page('Emulation.setDeviceMetricsOverride', {width, height: 900, deviceScaleFactor: 1, mobile: false});
  }
  await viewport(1440);
  await navigate('/', 'Podcasts');
  const family = await evaluate('getComputedStyle(document.body).fontFamily');
  assert(!family.toLowerCase().includes('times new roman'), 'landing styles absent');
  await evaluate(`document.querySelector('nav a[href="/add"]').click()`);
  await waitFor(`location.pathname === '/add' && document.readyState === 'complete' && document.querySelector('h1')?.textContent.trim() === 'Add Podcast'`, 'Add navigation');
  const layout = () => evaluate(`(() => {const field=document.querySelector('#url');const main=document.querySelector('main');return {family:getComputedStyle(document.body).fontFamily,font:parseFloat(getComputedStyle(field).fontSize),ratio:field.getBoundingClientRect().width/main.getBoundingClientRect().width,overflow:document.documentElement.scrollWidth>innerWidth+1,height:field.getBoundingClientRect().height,tag:field.tagName}})()`);
  for (const width of [1440, 390]) {
    await viewport(width);
    const result = await layout();
    assert.equal(result.family, family, 'inconsistent page styling');
    assert.equal(result.tag, 'TEXTAREA');
    assert(result.font >= 16 && result.ratio >= .75 && result.height >= 100 && !result.overflow, `invalid RSS layout at ${width}: ${JSON.stringify(result)}`);
  }
  await viewport(1440);
  await evaluate(`document.querySelector('#url').value='https://add.invalid/feed?token='+'x'.repeat(400); document.querySelector('form[action="/podcasts"]').requestSubmit(); true`);
  await waitFor(`location.pathname === '/podcasts' && document.body.innerText.includes('Jobs accepted')`, 'RSS form acceptance');
  await navigate('/add', 'Add Podcast');
  await page('DOM.enable');
  const {root} = await page('DOM.getDocument');
  const {nodeId} = await page('DOM.querySelector', {nodeId: root.nodeId, selector: '#opml'});
  assert(nodeId, 'missing OPML field');
  await page('DOM.setFileInputFiles', {nodeId, files: [opml]});
  await evaluate(`document.querySelector('form[action="/opml/import"]').requestSubmit(); true`);
  await waitFor(`location.pathname === '/opml/import' && document.body.innerText.includes('Jobs accepted')`, 'OPML import acceptance');
  await evaluate(`document.querySelector('form[action="/opml/export"]').requestSubmit(); true`);
  let exported = '';
  for (let i = 0; i < 80; i++) {
    try { exported = await readFile(join(downloads, 'podstash-subscriptions.opml'), 'utf8'); if (exported.includes('</opml>')) break; } catch (err) { if (err.code !== 'ENOENT') throw err; }
    await delay(100);
  }
  assert(exported.includes('https://example.invalid/feed') && exported.includes('</opml>'), 'OPML download missing');
  console.log('Real browser: consistent responsive styles, native RSS and OPML form submissions, authenticated OPML download passed.');
} finally {
  // Always reap the local browser; no persistent profile or background service.
  chrome.kill('SIGTERM');
}
