// Real browser regression using Chromium DevTools over loopback. No
// package installation or network dependency; test credentials/data only.
import assert from 'node:assert/strict';
import {spawn} from 'node:child_process';
import {createRequire} from 'node:module';
import {readFile, mkdir, lstat, writeFile} from 'node:fs/promises';
import {join, isAbsolute} from 'node:path';
import {setTimeout as delay} from 'node:timers/promises';
import {pressEveryButton} from './browser-buttons.mjs';

const [browser, origin, scratch, opml, detail, episode, deletionPath, mode, provider] = process.argv.slice(2);
const WebSocket = globalThis.WebSocket ?? createRequire(import.meta.url)('undici').WebSocket;
assert.match(origin, /^https:\/\/127\.0\.0\.1:\d+$/);
if (mode === 'oidc') assert.match(provider, /^https:\/\/localhost:\d+$/);
const downloads = join(scratch, 'downloads');
await mkdir(downloads);
const profile = join(scratch, 'browser');
const chrome = spawn(browser, [
  '--headless=new', '--no-sandbox', '--disable-dev-shm-usage',
  '--disable-background-networking', '--disable-component-update',
  '--disable-sync', '--no-first-run', '--no-default-browser-check',
  '--no-proxy-server', '--ignore-certificate-errors',
  `--user-data-dir=${profile}`, '--remote-debugging-address=127.0.0.1',
  '--remote-debugging-port=0', 'about:blank',
], {stdio: ['ignore', 'ignore', 'pipe'], detached: true});
// Never log raw Chrome diagnostics. Report bounded startup state instead.
let stderrBytes = 0, exited = false, exitCode, eventError, socket, sequence = 0;
const responseStatuses = [];
let exportDownloadID, exportDownloadState = 'not-started';
chrome.stderr.on('data', chunk => { stderrBytes += chunk.length; });
const pending = new Map(), listeners = new Map();
const failPending = (error) => {
  eventError ??= error;
  for (const {reject, timer} of pending.values()) { clearTimeout(timer); reject(error); }
  pending.clear();
};
chrome.on('error', () => failPending(new Error('browser spawn failed')));
chrome.on('exit', (code, signal) => {
  exited = true; exitCode = code ?? signal;
  failPending(new Error(`browser exited (${exitCode})`));
});
function send(method, params = {}, sessionId) {
  if (eventError) return Promise.reject(eventError);
  const id = ++sequence;
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => { pending.delete(id); reject(new Error(`CDP timeout: ${method}`)); }, 10000);
    pending.set(id, {method, resolve, reject, timer});
    try { socket.send(JSON.stringify({id, method, params, ...(sessionId ? {sessionId} : {})})); }
    catch { failPending(new Error(`CDP send failed: ${method}`)); }
  });
}
function receive(event) {
  try {
    assert(typeof event.data === 'string' && event.data.length <= 4 * 1024 * 1024, 'oversize or invalid browser message');
    const msg = JSON.parse(event.data);
    if (msg.id) {
      const entry = pending.get(msg.id);
      if (!entry) return;
      pending.delete(msg.id); clearTimeout(entry.timer);
      // The page may cancel its own request, for example by leaving, while the
      // answer to its interception is on the way. There is nothing left to answer.
      const cancelled = entry.method.startsWith('Fetch.') && msg.error?.message === 'Invalid InterceptionId.';
      if (msg.error && !cancelled) entry.reject(new Error(`CDP command rejected: ${entry.method} (${msg.error.code}) ${String(msg.error.message).slice(0, 200)}`)); else entry.resolve(msg.result);
    } else {
      const listener = listeners.get(msg.method);
      if (listener) Promise.resolve(listener(msg.params, msg.sessionId)).catch(failPending);
    }
  } catch (err) { failPending(err); }
}
function killGroup(signal) {
  if (chrome.pid) { try { process.kill(-chrome.pid, signal); } catch (err) { if (err.code !== 'ESRCH') throw err; } }
}
process.once('SIGTERM', () => {
  failPending(new Error('browser test cancelled'));
  socket?.close();
  killGroup('SIGTERM');
});
try {
  // The first start on a fresh machine reads the browser from a cold disk, so
  // both waits are long; each test has its own limit above them.
  // A browser-owned ephemeral port avoids fixed-port races and shell wrapper
  // issues with inherited descriptors. Never connect to a non-loopback host.
  let endpoint;
  for (let i = 0; i < 250; i++) {
    if (eventError) throw eventError;
    try {
      const [port, path] = (await readFile(join(profile, 'DevToolsActivePort'), 'utf8')).trim().split('\n');
      if (/^[0-9]{1,5}$/.test(port) && Number(port) > 0 && Number(port) <= 65535 && /^\/devtools\/browser\/[a-f0-9-]+$/.test(path)) {
        endpoint = `ws://127.0.0.1:${port}${path}`; break;
      }
    } catch (err) { if (err.code !== 'ENOENT') throw new Error('browser readiness file unavailable'); }
    await delay(100);
  }
  assert(endpoint, 'browser did not publish a valid DevTools endpoint');
  socket = new WebSocket(endpoint);
  await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('CDP handshake timeout')), 20000);
    socket.addEventListener('open', () => { clearTimeout(timer); resolve(); }, {once: true});
    socket.addEventListener('error', () => { clearTimeout(timer); reject(new Error('CDP handshake failed')); }, {once: true});
  });
  socket.addEventListener('message', receive);
  socket.addEventListener('error', () => failPending(new Error('CDP transport error')));
  socket.addEventListener('close', () => failPending(new Error('CDP connection closed')));
  const version = await send('Browser.getVersion');
  assert(typeof version.product === 'string' && typeof version.protocolVersion === 'string', 'browser identity unavailable');
  console.log('DevTools handshake succeeded; browser protocol ready.');
  const {targetInfos} = await send('Target.getTargets');
  const targetId = targetInfos.find(t => t.type === 'page' && t.url === 'about:blank')?.targetId;
  assert(targetId, 'browser startup page missing');
  const {sessionId} = await send('Target.attachToTarget', {targetId, flatten: true});
  const page = (method, params) => send(method, params, sessionId);
  // Never forward synthetic credentials to any other origin; block page
  // requests outside the local test server. Do not synthesize Origin/Cookie.
  const authAttempts = new Map();
  // Keep request interception transparent: delaying individual paused
  // navigation requests can interfere with a native download. Pace user
  // actions instead, after the document and its local assets have settled.
  listeners.set('Fetch.requestPaused', async (event, sid) => {
    const requestOrigin = new URL(event.request.url).origin;
    const method = requestOrigin === origin || mode === 'oidc' && requestOrigin === provider ? 'Fetch.continueRequest' : 'Fetch.failRequest';
    await send(method, {requestId: event.requestId, ...(method === 'Fetch.failRequest' ? {errorReason: 'BlockedByClient'} : {})}, sid);
  });
  // Record only bounded status codes and fixed resource classes, never
  // URLs, headers, response bodies, form data or browser credentials.
  listeners.set('Network.responseReceived', event => {
    if (new URL(event.response.url).origin !== origin) return;
    if (event.type === 'Script') {
      assert.notEqual(new URL(event.response.url).pathname, '/static/oat.min.js', 'unused script requested');
      assert(event.response.status < 400, 'local script failed to load');
    }
    const kind = ['Document','Fetch','XHR','Script','Image','Other'].includes(event.type) ? event.type : 'Other';
    responseStatuses.push(`${kind}:${event.response.status}`);
    if (responseStatuses.length > 32) responseStatuses.shift();
  });
  listeners.set('Fetch.authRequired', async (event, sid) => {
    const attempts = (authAttempts.get(event.requestId) || 0) + 1;
    authAttempts.set(event.requestId, attempts);
    const allowed = mode !== 'oidc' && new URL(event.request.url).origin === origin && event.authChallenge.source === 'Server' && attempts === 1;
    await send('Fetch.continueWithAuth', {requestId: event.requestId, authChallengeResponse: allowed ? {response: 'ProvideCredentials', username: 'test', password: 'synthetic-password-long'} : {response: 'CancelAuth'}}, sid);
  });
  await page('Page.enable');
  listeners.set('Runtime.exceptionThrown', event => {
    const detail = event.exceptionDetails;
    const sources = [detail.url, ...(detail.stackTrace?.callFrames || []).map(frame => frame.url)];
    if (sources.includes(origin + '/static/management.js')) throw new Error('uncaught management script exception');
  });
  // Nothing in the interface may ask for what its own page policy refuses.
  listeners.set('Log.entryAdded', ({entry}) => {
    if (entry.source === 'security') throw new Error(`refused by the page policy: ${entry.text.slice(0,300)}`);
  });
  await page('Runtime.enable');
  await page('Log.enable');
  await page('Network.enable');
  await page('Fetch.enable', {handleAuthRequests: true});
  listeners.set('Browser.downloadWillBegin', event => {
    const url = new URL(event.url);
    if (url.origin === origin && url.pathname === '/opml/export' && event.suggestedFilename === 'podcairn-subscriptions.opml') {
      exportDownloadID = event.guid;
      exportDownloadState = 'started';
    }
  });
  listeners.set('Browser.downloadProgress', event => {
    if (event.guid === exportDownloadID && ['inProgress','completed','canceled'].includes(event.state)) exportDownloadState = event.state;
  });
  await send('Browser.setDownloadBehavior', {behavior: 'allow', downloadPath: downloads, eventsEnabled: true});
  await page('Emulation.setEmulatedMedia', {features: [{name: 'prefers-color-scheme', value: 'dark'}]});
  async function evaluate(expression) {
    const result = await page('Runtime.evaluate', {expression, returnByValue: true});
    if (result.exceptionDetails) throw new Error('browser evaluation failed');
    return result.result.value;
  }
  async function waitFor(expression, label, seconds = 8) {
    for (let i = 0; i < 10 * seconds; i++) {
      if (eventError) throw eventError;
      try { if (await evaluate(expression)) return; } catch (err) { if (eventError) throw err; }
      await delay(100);
    }
    throw new Error(`browser did not reach ${label}`);
  }
  async function settle() {
    await waitFor(`document.readyState==='complete' && [...document.images].every(img=>img.complete)`, 'document and artwork settled');
    // Human-paced actions, not a synthetic request flood. Do not defer
    // individual network requests or retry any submitted POST.
    await delay(600);
    await waitFor(`[...document.images].every(img=>img.complete)`, 'updated artwork settled');
  }
  async function navigate(path, title) {
    await settle();
    const result = await page('Page.navigate', {url: origin + path});
    if (result.errorText) throw new Error(`navigation failed: ${result.errorText}`);
    await waitFor(`location.pathname+location.search === ${JSON.stringify(path)} && document.readyState === 'complete' && document.querySelector('h1')?.textContent.trim() === ${JSON.stringify(title)}`, title);
  }
  async function viewport(width) {
    await page('Emulation.setDeviceMetricsOverride', {width, height: 900, deviceScaleFactor: 1, mobile: false});
  }
  // Opt-in captures are local files only, from this synthetic fixture. Never
  // enable them in a public CI workflow or point them at a shared directory.
  const captureRoot = process.env.PODCAIRN_PRIVATE_SCREENSHOTS;
  let captureDir, captureIndex = 0;
  const captions = [];
  if (captureRoot) {
    assert(!process.env.CI && isAbsolute(captureRoot), 'private capture requires a local absolute directory');
    const info = await lstat(captureRoot);
    assert(info.isDirectory() && info.uid === process.getuid() && (info.mode & 0o777) === 0o700, 'private capture directory must be owned and mode 0700');
    captureDir = join(captureRoot, mode || 'forms');
    await mkdir(captureDir, {mode:0o700});
  }
  async function capture(label) {
    if (!captureDir) return;
    await waitFor(`location.origin===${JSON.stringify(origin)} && document.readyState==='complete' && [...document.images].every(img=>img.complete)`, 'private fixture capture ready');
    // Capture the named interaction, not merely the top of a long document.
    // These are synthetic fixture selectors; preserve the operator's viewport.
    const target = label.startsWith('Deletion confirmation before approval') ? '#delete-confirmation summary' :
      label.startsWith('Episode inspection and associated material') ? '#associated-material h2' :
      label.startsWith('Episode pagination') ? '.episode-pagination' :
      label === 'directory results mobile' ? '#directory-results' :
      label === 'directory preview mobile' ? '#feed-preview h3' :
      label.startsWith('network edit') ? '.network-rule details[open] summary' :
      label.startsWith('notification test result') || label.startsWith('notification test rejected') ? '#notification-test-result' :
      label.startsWith('notification disabled and credential cleared') ? '#notification-credential-label' :
      label.startsWith('notification destination disabled') ? '#notification-destination-status' :
      label.startsWith('notification active incident') || label.startsWith('notification recovered incident') ? '#notification-current-incidents' :
      label.startsWith('notification operational acceptance') ? '#notification-operational-result' : null;
    // A theme change fades the colours; wait for its end. Endless animations stay.
    await waitFor(`document.getAnimations().every(a=>a.playState!=='running'||a.effect?.getComputedTiming().endTime===Infinity)`, 'capture settled');
    const scroll = target ? await evaluate(`({x:scrollX,y:scrollY})`) : null;
    if (target) {
      assert(await evaluate(`(() => {const e=document.querySelector(${JSON.stringify(target)});if(!e)return false;e.scrollIntoView({block:'start'});return true;})()`), `${label}: capture target absent`);
      await waitFor(`(() => {const e=document.querySelector(${JSON.stringify(target)});const r=e.getBoundingClientRect();return r.height>0&&r.top>=-1&&r.bottom<=innerHeight+1&&e.contains(document.elementFromPoint(r.left+r.width/2,r.top+Math.min(r.height/2,8)));})()`, `${label}: capture target unobscured`);
    }
    const view = await evaluate(`({theme:document.documentElement.dataset.theme||'system',scheme:matchMedia('(prefers-color-scheme: dark)').matches?'dark':'light',width:innerWidth,height:innerHeight})`);
    const name=String(++captureIndex).padStart(3,'0')+'.png';
    const screenshot=await page('Page.captureScreenshot',{format:'png',captureBeyondViewport:false});
    await writeFile(join(captureDir,name),Buffer.from(screenshot.data,'base64'),{flag:'wx',mode:0o600});
    if (scroll) await evaluate(`scrollTo(${scroll.x},${scroll.y}); true`);
    captions.push({file:name,caption:label,...view});
    await writeFile(join(captureDir,'captions.json'),JSON.stringify(captions,null,2)+'\n',{mode:0o600});
  }
  await viewport(1440);
  if (mode === 'buttons') {
    await pressEveryButton({origin, opml, places: JSON.parse(detail), page, send, evaluate, waitFor, listeners});
    console.log('Real browser: every button of every page pressed.');
  } else if (mode === 'oidc') {
    // Native links/forms only. Browser owns the cross-site flow and cookies.
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await navigate('/', 'PodCairn');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) {
        await viewport(width);
        assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1 && !!document.querySelector('a[href="/auth/oidc/login"]')`),'OIDC sign-in layout');
        assert(await evaluate(`(() => {const icon=document.querySelector('.sign-in-panel .brand-icon svg');const r=icon?.getBoundingClientRect();return !!icon&&r.width===32&&r.height===32&&!!icon.querySelector('path')&&!document.querySelector('.sign-in-panel .brand img');})()`), 'sign-in uses visible embedded branding without authentication');
        await capture(`OIDC sign-in ${scheme} ${width}`);
      }
    }
    await settle();
    await evaluate(`document.querySelector('a[href="/auth/oidc/login"]').click(); true`);
    await waitFor(`location.origin===${JSON.stringify(origin)} && location.pathname==='/' && document.readyState==='complete' && document.querySelector('h1')?.textContent.trim()==='Podcasts'`, 'OIDC authenticated landing');
    await navigate('/settings','General settings');
    await evaluate(`document.querySelector('[name="change.POLL_INTERVAL"]').value='save';document.querySelector('[name="value.POLL_INTERVAL"]').value='3h';document.querySelector('input[name=action][value=patch]').form.requestSubmit();true`);
    await waitFor(`document.querySelector('#settings-pending')?.innerText.includes('Restart required')`,'OIDC settings save');
    await navigate('/labels','Labels');
    await evaluate(`document.querySelector('input[name=name]').value='Synthetic OIDC browser'; document.querySelector('input[name=action][value=create]').form.requestSubmit(); true`);
    await waitFor(`document.body.innerText.includes('Synthetic OIDC browser')`, 'OIDC authorized native form');
    await settle();
    await evaluate(`document.getElementById('management-tools').open=true; document.querySelector('#theme-preference').value='dark'; document.querySelector('form[action="/theme"]').requestSubmit(); true`);
    await waitFor(`location.pathname==='/labels' && document.documentElement.dataset.theme==='dark' && document.readyState==='complete'`, 'OIDC theme selection');
    await settle();
    await evaluate(`document.getElementById('management-tools').open=true; document.querySelector('form[action="/auth/oidc/logout"]').requestSubmit(); true`);
    await waitFor(`location.pathname==='/auth/oidc/sign-in' && document.documentElement.dataset.theme==='dark' && !!document.querySelector('a[href="/auth/oidc/login"]')`, 'OIDC signed out with theme retained');
    await navigate('/', 'PodCairn');
    console.log('Real browser: cross-site OIDC sign-in, native authenticated form, responsive login, and logout passed.');
  } else {
  await navigate('/', 'Podcasts');
  const family = await evaluate('getComputedStyle(document.body).fontFamily');
  assert(!family.toLowerCase().includes('times new roman'), 'landing styles absent');
  assert(await evaluate(`(() => {const ctx=document.createElement('canvas').getContext('2d');ctx.font='16px '+getComputedStyle(document.body).fontFamily;return ctx.measureText('WWWWWW').width > ctx.measureText('iiiiii').width*1.5;})()`), 'body font must be proportional');
  async function typography(label) {
    const result = await evaluate(`(() => {const controls=[...document.querySelectorAll('button,input:not([type=hidden]),textarea,select')]; const file=document.querySelector('input[type=file]'); const overflow=document.documentElement.scrollWidth>innerWidth+1; const innerOverflow=[]; const textOverflow=[]; if(overflow){ for(const e of document.querySelectorAll('body *')) {if(e.clientWidth>0 && e.scrollWidth>e.clientWidth+1 && innerOverflow.length<12) innerOverflow.push([e.tagName,e.clientWidth,e.scrollWidth,getComputedStyle(e).overflowX]);} const walker=document.createTreeWalker(document.body,NodeFilter.SHOW_TEXT); const range=document.createRange(); for(let n; (n=walker.nextNode())&&textOverflow.length<12;){if(!n.parentElement || ['STYLE','SCRIPT'].includes(n.parentElement.tagName))continue; range.selectNodeContents(n); for(const r of range.getClientRects()){if(r.width>0 && (r.right>innerWidth+1 || r.left< -1)){textOverflow.push([n.parentElement.tagName,Math.round(r.left),Math.round(r.right)]);break;}}}} return {font:getComputedStyle(document.body).fontFamily,controls:controls.filter(e=>e.getClientRects().length).map(e=>getComputedStyle(e).fontFamily),exportFont:getComputedStyle(document.querySelector('form[action="/opml/export"] button')).fontFamily,fileFont:file?getComputedStyle(file,'::file-selector-button').fontFamily:null,overflow,innerOverflow,textOverflow,viewport:[innerWidth,document.documentElement.scrollWidth],offenders:[...document.querySelectorAll("body *")].filter(e=>{const r=e.getBoundingClientRect();return r.width>0&&(r.right>innerWidth+1||r.left< -1)}).slice(0,12).map(e=>{const r=e.getBoundingClientRect();return [e.tagName,Math.round(r.left),Math.round(r.right)]}),icon:document.querySelector('link[rel=icon]')?.getAttribute('href')}})()`);
    assert.equal(result.font, family, `${label}: inconsistent document font`);
    assert.equal(result.exportFont, family, `${label}: export font differs`);
    assert(result.controls.every(f => f === family), `${label}: inconsistent control font`);
    if (result.fileFont) assert.equal(result.fileFont, family, `${label}: file selector font differs`);
    assert.equal(result.icon, '/static/favicon.svg');
    assert(!result.overflow, `${label}: horizontal overflow ${JSON.stringify({viewport:result.viewport,offenders:result.offenders,innerOverflow:result.innerOverflow,textOverflow:result.textOverflow})}`);
    // A native disclosure separates deliberate sensitive export from routine navigation.
    assert(await evaluate(`(() => {const tools=document.getElementById('management-tools');return !tools.open && !tools.querySelector('form[action="/opml/export"] button').getClientRects().length;})()`), `${label}: sensitive export must not occupy the default header`);
    await evaluate(`document.querySelector('#management-tools summary').click(); true`);
    assert(await evaluate(`(() => {
      const button = document.querySelector('form[action="/opml/export"] button');
      const warning = document.getElementById(button.getAttribute('aria-describedby'));
      if (!warning || button.hasAttribute('data-tooltip') || button.hasAttribute('title')) return false;
      const box = warning.getBoundingClientRect();
      return warning.textContent.includes('private feed addresses') &&
        getComputedStyle(warning).visibility === 'visible' && box.width > 0 && box.height > 0 &&
        box.left >= 0 && box.right <= innerWidth && warning.scrollWidth <= warning.clientWidth + 1;
    })()`), `${label}: sensitive export warning must remain visible and within the viewport`);
    assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1`), `${label}: open tools overflow`);
    await evaluate(`document.querySelector('#management-tools summary').click(); true`);
    await capture(label);
  }
  if (mode === 'theme') {
    assert.match(provider, /^[a-f0-9]{32}$/);
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    const choose = async (choice, path) => {
      await settle();
      await evaluate(`document.getElementById('management-tools').open=true; document.querySelector('#theme-preference').value=${JSON.stringify(choice)}; document.querySelector('form[action="/theme"]').requestSubmit(); true`);
      await waitFor(`document.readyState==='complete' && document.documentElement.dataset.theme===${JSON.stringify(choice)} && location.pathname+location.search===${JSON.stringify(path)}`, `theme ${choice}`);
    };
    // Native details must remain keyboard-operable when scripts are disabled.
    await evaluate(`document.querySelector('#management-tools summary').focus(); true`);
    const enter = {key:'Enter',code:'Enter',windowsVirtualKeyCode:13,nativeVirtualKeyCode:13};
    for (const open of [true,false]) {
      await page('Input.dispatchKeyEvent',{type:'keyDown',...enter,text:'\r',unmodifiedText:'\r'});
      await page('Input.dispatchKeyEvent',{type:'keyUp',...enter});
      await waitFor(`document.getElementById('management-tools').open===${open}`, 'native tools disclosure');
    }
    const background = () => evaluate('getComputedStyle(document.body).backgroundColor');
    const storage = '/storage?sort=audio';
    await navigate(storage, 'Storage');
    assert.equal(await evaluate('document.documentElement.dataset.theme'), 'system');
    const dark = await background();
    await choose('light', storage);
    const light = await background();
    assert.notEqual(light,dark,'explicit light must override dark OS');
    await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:'light'}]});
    await choose('dark',storage);
    assert.equal(await background(),dark,'explicit dark must override light OS');
    await navigate(storage,'Storage');
    assert.equal(await evaluate('document.documentElement.dataset.theme'),'dark','preference not persisted after navigation');
    await choose('system',storage);
    assert.equal(await background(),light,'system must follow light OS');
    await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:'dark'}]});
    assert.equal(await background(),dark,'system must follow dark OS');
    // Resolve real CSS tokens in the browser, including their light-dark()
    // branches. Use actual opaque foreground/background pairs.
    const contrast = async () => {
      const pairs = await evaluate(`(() => {const e=document.createElement('span');document.body.append(e);const result=[];for(const [fg,bg] of [['foreground','background'],['foreground','card'],['primary','card'],['primary','accent'],['primary-foreground','primary'],['secondary-foreground','secondary'],['muted-foreground','muted'],['danger','card'],['success','card'],['warning','card'],['danger-foreground','danger'],['success-foreground','success'],['warning-foreground','warning']]){e.style.color='var(--'+fg+')';e.style.backgroundColor='var(--'+bg+')';const style=getComputedStyle(e);result.push([fg,bg,style.color,style.backgroundColor]);}e.remove();for(const kind of ['success','warning','danger']){const badge=document.createElement('span');badge.className='badge '+kind;document.body.append(badge);const style=getComputedStyle(badge);result.push([kind,'badge',style.color,style.backgroundColor]);badge.remove();}const button=document.createElement('button');document.body.append(button);const style=getComputedStyle(button);const probe=document.createElement('span');probe.style.backgroundColor='var(--_hov)';button.append(probe);result.push(['primary-foreground','button hover',style.color,getComputedStyle(probe).backgroundColor]);button.remove();return result})()`);
      const luminance = color => {
        const m = /^rgb\((\d+), (\d+), (\d+)\)$/.exec(color);
        assert(m,'non-opaque palette color');
        const c = m.slice(1).map(v=>Number(v)/255).map(v=>v<=0.04045?v/12.92:((v+0.055)/1.055)**2.4);
        return c[0]*0.2126+c[1]*0.7152+c[2]*0.0722;
      };
      for(const [fg,bg,a,b] of pairs){const x=luminance(a),y=luminance(b);assert((Math.max(x,y)+0.05)/(Math.min(x,y)+0.05)>=4.5,`contrast: ${fg} on ${bg}`);}
      const boundaries = await evaluate(`(() => {const e=document.createElement('span');document.body.append(e);const result=[];for(const [fg,bg] of [['input','card'],['input','background'],['ring','card'],['ring','background']]){e.style.color='var(--'+fg+')';e.style.backgroundColor='var(--'+bg+')';const style=getComputedStyle(e);result.push([fg,bg,style.color,style.backgroundColor]);}e.remove();return result;})()`);
      for(const [fg,bg,a,b] of boundaries){const x=luminance(a),y=luminance(b);assert((Math.max(x,y)+0.05)/(Math.min(x,y)+0.05)>=3,`control boundary contrast: ${fg} on ${bg}`);}
    };
    const home = '/?label='+provider;
    await navigate(home,'Podcasts');
    for (const scheme of ['light','dark']) {
      await choose(scheme,home);
      await contrast();
      for(const width of [1440,375]) {await viewport(width);await typography(`filtered home ${scheme} ${width}`);}
      await page('Input.dispatchKeyEvent',{type:'keyDown',key:'Tab',code:'Tab',windowsVirtualKeyCode:9});
      await page('Input.dispatchKeyEvent',{type:'keyUp',key:'Tab',code:'Tab',windowsVirtualKeyCode:9});
      assert(await evaluate(`document.activeElement!==document.body && document.activeElement.matches(':focus-visible') && parseFloat(getComputedStyle(document.activeElement).outlineWidth)>=2`),'keyboard focus outline missing');
    }
    await page('Emulation.setScriptExecutionDisabled',{value:false});
    await navigate(home,'Podcasts');
    const exactScope = `location.search===${JSON.stringify('?label='+provider)} && document.querySelectorAll('[data-podcast]').length===1 && document.querySelector('[data-podcast]')?.dataset.podcast===${JSON.stringify(detail.split('/').pop())}`;
    const action = suffix => `document.querySelector('form[action="'+${JSON.stringify(detail)}+${JSON.stringify(suffix)}+'"]')`;
    assert(await evaluate(exactScope),'initial scope not filtered');
    await settle();
    await evaluate(`${action('/pause')}.requestSubmit(); true`);
    await waitFor(`${exactScope} && !!${action('/resume')}`,'filtered inline pause');
    await settle();
    await evaluate(`${action('/resume')}.requestSubmit(); true`);
    await waitFor(`${exactScope} && !!${action('/pause')}`,'filtered inline resume');
    const problems='/problems?issue=missing&label='+provider;
    await navigate(problems,'Problems');
    assert(await evaluate(`document.querySelector('#restore-review-heading')?.textContent==='Check your restored archive before you resume' && document.body.innerText.includes('can’t check mounted folders outside it') && !!document.querySelector('a[href="/settings/network"]')`),'restored archive review checklist or safe links missing');
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    for (const scheme of ['light','dark']) {
      await choose(scheme,problems);
      assert(await evaluate(`document.querySelector('#restore-review-heading')?.textContent==='Check your restored archive before you resume' && document.querySelector('section[aria-labelledby=restore-review-heading] a[href="/settings/network"]')?.innerText.includes('Check the restored rules for private addresses') && !document.querySelector('section[aria-labelledby=restore-review-heading] a[href="/settings/notifications"]')`),'restore tasks are not scoped to applicable flags');
      for (const width of [1440,375]) { await viewport(width); await typography(`restore review ${scheme} ${width}`); }
    }
    await page('Emulation.setScriptExecutionDisabled',{value:false});
    // Re-load after the no-script render checks so the client-side form handlers
    // are active for the final scoped verification interaction.
    await navigate(problems,'Problems');
    await viewport(1440);
    assert(await evaluate(`!!${action('/verify')}`),'missing-audio problem not listed');
    await settle();
    await evaluate(`${action('/verify')}.requestSubmit(); true`);
    await waitFor(`location.pathname+location.search===${JSON.stringify(problems)} && document.querySelector('[data-view-region=problems]')?.innerText.includes('Nothing found here.')`,'resolved problem refreshed in scope');
    console.log('Real browser: explicit and system themes, palette contrast, no-script preference, filtered pause/resume and resolved problem refresh passed.');
  } else if (mode === 'network') {
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await evaluate(`document.querySelector('nav[data-topnav] a[href="/settings"]').click(); true`);
    await waitFor(`location.pathname==='/settings' && document.readyState==='complete'`, 'settings navigation');
    await settle();
    await evaluate(`document.querySelector('.settings-nav a[href="/settings/network"]').click(); true`);
    await waitFor(`location.pathname==='/settings/network' && document.readyState==='complete' && document.querySelector('h1')?.textContent==='Network settings'`, 'network settings navigation');
    assert(await evaluate(`document.querySelector('#network-review-status').textContent.includes('awaiting review')`),'restored network status missing');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) { await viewport(width); await typography(`network review ${scheme} ${width}`); }
    }
    await settle();
    await evaluate(`(() => {const f=document.querySelector('input[name=action][value=review]').form;f.elements.confirm.checked=true;f.elements['acknowledge-broad'].checked=true;f.requestSubmit();return true;})()`);
    await waitFor(`document.readyState==='complete' && document.querySelector('#network-review-status')?.textContent.includes('apply to every new request') && !document.querySelector('input[name=action][value=review]')`,'restored network review');
    await settle();
    await evaluate(`(() => {const f=document.querySelector('#network-add');f.elements.name.value='Synthetic host';f.elements.cidr.value='fd00::1';f.elements.hostname.value='media.example';f.elements.ports.value='8443,443';f.elements.enabled.checked=true;f.elements.confirm.checked=true;f.requestSubmit();return true;})()`);
    await waitFor(`document.readyState==='complete' && document.querySelectorAll('.network-rule').length===2 && document.querySelector('#network-add').elements.name.value===''`, 'network rule saved');
    const hostRule = `Array.from(document.querySelectorAll('.network-rule')).find(e=>e.querySelector('h3').textContent==='Synthetic host')`;
    assert(await evaluate(`(${hostRule}).innerText.includes('fd00::1/128') && (${hostRule}).innerText.includes('443,8443')`),'canonical network rule missing');
    await evaluate(`(${hostRule}).querySelector('details').open=true; true`);
    for (const scheme of ['light','dark']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) { await viewport(width); await typography(`network edit ${scheme} ${width}`); }
    }
    await settle();
    await evaluate(`(() => {const f=(${hostRule}).querySelector('input[name=action][value=edit]').form;f.elements.enabled.checked=false;f.elements.confirm.checked=true;f.requestSubmit();return true;})()`);
    await waitFor(`document.readyState==='complete' && (${hostRule})?.querySelector('dl').textContent.includes('Disabled')`, 'network rule disabled');
    await settle();
    await evaluate(`(() => {const rule=(${hostRule});rule.querySelector('details').open=true;const f=rule.querySelector('input[name=action][value=remove]').form;f.elements.confirm.checked=true;f.requestSubmit();return true;})()`);
    await waitFor(`document.readyState==='complete' && document.querySelectorAll('.network-rule').length===1 && !(${hostRule})`, 'network rule removed');
    console.log('Real browser: restored trust review, canonical add/edit/remove, responsive forms and no-script operation passed.');
  } else if (mode === 'notifications') {
    const captureStates = async (label) => {
      if (!captureDir) return;
      for (const scheme of ['dark','light']) {
        await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
        for (const width of [1440,375]) {
          await viewport(width); await settle();
          assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1`),`${label}: overflow`);
          if (scheme==='light' && width===375 && ['notification test result','notification test rejected','notification disabled and credential cleared'].includes(label)) continue;
          await capture(scheme==='light' && width===375 ? label : `${label} ${scheme} ${width}`);
        }
      }
    };
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await navigate('/settings/notifications','Notifications');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) { await viewport(width); if (captureDir) await settle(); await typography(`notification settings ${scheme} ${width}`); }
    }
    await settle();
    assert(await evaluate(`!document.querySelector('input[name=action][value=test]')`),'unconfigured test admitted');
    // The page policy admits no picture from the stylesheet, so a tick must be a shape.
    assert(await evaluate(`(() => {const box=document.querySelector('input[name=enabled]'), was=box.checked; box.checked=true; const tick=getComputedStyle(box,'::after'); const drawn=tick.maskImage==='none' && tick.clipPath.startsWith('polygon'); box.checked=was; return drawn;})()`),'checked box shows no tick');
    await evaluate(`(() => {const f=document.querySelector('input[name=action][value=save]').form; f.elements.provider.value='gotify'; f.elements.endpoint.value='https://notify.example.invalid/message'; f.elements.credential.value='replace'; f.elements.token.value='synthetic-browser-notification'; f.elements.confirm.checked=true; f.requestSubmit(); return true;})()`);
    await waitFor(`document.readyState==='complete' && document.querySelector('input[name=action][value=test]') && document.querySelector('#notification-token').value===''`,'saved test destination');
    assert(await evaluate(`!document.documentElement.outerHTML.includes('synthetic-browser-notification')`),'saved token reflected');
    await settle();
    await evaluate(`document.querySelector('input[name=action][value=test]').form.requestSubmit(); true`);
    await waitFor(`document.readyState==='complete' && document.body.innerText.includes('Last test:') && (document.body.innerText.includes('pending')||document.body.innerText.includes('accepted'))`,'explicit test admitted');
    for(let i=0;i<8;i++){if(await evaluate(`document.body.innerText.includes('— accepted')`))break;await navigate('/settings/notifications','Notifications');}
    assert(await evaluate(`document.body.innerText.includes('— accepted') && document.body.innerText.includes('Notifications are off.') && !document.documentElement.outerHTML.includes('synthetic-browser-notification')`),'independent test result missing or token exposed');
    if (captureDir) await settle();
    await typography('notification test result');
    await captureStates('notification test result');
    const revision = await evaluate(`document.querySelector('input[name=action][value=save]').form.elements.revision.value`);
    // Repeat immediately; the native form must refuse without starting a second delivery.
    await settle();
    await evaluate(`document.querySelector('input[name=action][value=test]').form.requestSubmit(); true`);
    await waitFor(`document.readyState==='complete' && document.body.innerText.includes('A test is on its way or was sent a moment ago')`,'test rate refusal');
    assert(responseStatuses.includes('Document:429'),'test rate refusal status');
    assert(await evaluate(`!document.querySelector('input[name=action][value=test]') && !!document.querySelector('a[href="/settings/notifications"]') && !document.documentElement.outerHTML.includes('synthetic-browser-notification')`),'refusal retained action authority or secret');
    await captureStates('Notification test rate refusal');
    await navigate('/settings/notifications','Notifications');
    // The test clock is real; never bypass the persisted 30-second admission limit.
    await delay(31000);
    await evaluate(`document.querySelector('input[name=action][value=test]').form.requestSubmit(); true`);
    await waitFor(`document.readyState==='complete' && (document.body.innerText.includes('— on its way')||document.body.innerText.includes('— the receiver refused the token'))`,'second explicit test');
    for(let i=0;i<8;i++){if(await evaluate(`document.body.innerText.includes('— the receiver refused the token')`))break;await navigate('/settings/notifications','Notifications');}
    assert(await evaluate(`document.body.innerText.includes('— the receiver refused the token') && document.body.innerText.includes('Notifications are off.')`),'failed explicit test missing or enabled delivery');
    if (captureDir) await settle();
    await typography('notification test rejected');
    await captureStates('notification test rejected');
    const save = async (change, condition, label) => {
      await settle();
      await evaluate(`(() => {const f=document.querySelector('input[name=action][value=save]').form; ${change}; f.elements.confirm.checked=true; f.requestSubmit(); return true;})()`);
      await waitFor(`document.readyState==='complete' && (${condition})`,label);
    };
    await save('f.elements.enabled.checked=true',`document.body.innerText.includes('Notifications are on.')`,'explicit enable');
    if (captureDir) {
      const accepted = `document.querySelector('#notification-last-acceptance')?.textContent.trim()!=='never'`;
      for(let i=0;i<30;i++){if(await evaluate(accepted))break;await navigate('/settings/notifications','Notifications');}
      assert(await evaluate(`${accepted} && document.body.innerText.includes('Archived files are damaged or missing')`),'active incident and real receiver acceptance missing');
      await captureStates('notification active incident');
      await captureStates('notification operational acceptance');
      await navigate('/problems?issue=cover','Problems');
      assert(await evaluate(`document.body.innerText.includes('The cover image is damaged or missing.')`),'recorded cover problem missing');
      await evaluate(`document.querySelector('form[action$="/verify"]').requestSubmit(); true`);
      await waitFor(`location.pathname!='/problems' && document.readyState==='complete'`,'native cover verification');
      await navigate('/settings/notifications','Notifications');
      for(let i=0;i<35;i++){if(await evaluate(`document.body.innerText.includes('Nothing recorded.')`))break;await navigate('/settings/notifications','Notifications');}
      assert(await evaluate(`${accepted} && document.body.innerText.includes('Nothing recorded.')`),'verified incident did not recover');
      await captureStates('notification recovered incident');
    }
    await save(`f.elements.enabled.checked=false; f.elements.revision.value=${JSON.stringify(revision)}`,`document.body.innerText.includes('The settings changed or have to be checked first')`,'stale settings refusal');
    assert(responseStatuses.includes('Document:409'),'stale settings refusal status');
    await captureStates('Stale notification settings refusal');
    await navigate('/settings/notifications','Notifications');
    assert(await evaluate(`document.body.innerText.includes('Notifications are on.')`),'stale save mutated settings');
    await save('f.elements.enabled.checked=false; f.elements.credential.value="clear"; f.elements.provider.value="webhook"; f.elements.endpoint.value="https://notify.example.invalid/hook"',`document.body.innerText.includes('Notifications are off.') && document.body.innerText.includes('Token (none saved)')`,'disable and clear saved destination');
    if (captureDir) await settle();
    await typography('notification disabled and credential cleared');
    await captureStates('notification disabled and credential cleared');
    await captureStates('notification destination disabled');
    assert(await evaluate(`!document.documentElement.outerHTML.includes('synthetic-browser-notification')`),'credential reflected after clear');
    console.log('Real browser: no-script save, explicit tests, independent rejection and rate refusal, enable, stale revision, disable and credential clearing.');
  } else if (mode === 'input') {
    // The page's own waits pass twenty times faster here, so that the timed
    // refresh comes within the test.
    const {identifier: fast} = await page('Page.addScriptToEvaluateOnNewDocument', {source: `(() => {const wait=window.setTimeout.bind(window); window.setTimeout=(f,ms,...a)=>wait(f,ms>=1000&&ms<=20000?ms/20:ms,...a);})()`});
    // What was typed, chosen or ticked but not sent stays: on the timed refresh, on
    // coming back to the page and when another action asks for the current state.
    const fields = `[...document.querySelectorAll('main input, main select, main textarea')].filter(f=>!['hidden','submit','file'].includes(f.type)&&!f.disabled)`;
    const entered = `JSON.stringify(${fields}.map(f=>[f.name,f.type==='checkbox'||f.type==='radio'?f.checked:f.value]))`;
    async function fillIn() {
      await evaluate(`(() => {for(const d of document.querySelectorAll('main details'))d.open=true; return true;})()`);
      const kinds = await evaluate(`${fields}.map(f=>f.type)`);
      for (const [i, kind] of kinds.entries()) {
        await evaluate(`${fields}[${i}].focus(); true`);
        if (kind === 'checkbox' || kind === 'radio') await evaluate(`${fields}[${i}].click(); true`);
        else if (kind.startsWith('select')) await evaluate(`(() => {const f=${fields}[${i}]; f.selectedIndex=(f.selectedIndex+1)%f.options.length; for(const t of ['input','change'])f.dispatchEvent(new Event(t,{bubbles:true})); return true;})()`);
        else if (['date','time','number'].includes(kind)) await evaluate(`(() => {const f=${fields}[${i}]; f.value={date:'2024-02-03',time:'04:05',number:'7'}[f.type]; for(const t of ['input','change'])f.dispatchEvent(new Event(t,{bubbles:true})); return true;})()`);
        else await page('Input.insertText', {text: 'unsent'});
      }
      await evaluate(`document.activeElement.blur(); true`);
      return kinds.length;
    }
    for (const [path, heading] of [[detail,'Example'],['/settings/resources','Resources settings'],['/settings','General settings'],['/settings/storage','Free space settings'],['/settings/backups','Backups'],['/settings/notifications','Notifications'],['/settings/network',null],['/storage','Storage'],['/explorer','Episodes'],['/add','Add podcast'],['/labels',null],['/bulk','Several podcasts at once'],[detail+'/distribution',null],[detail+'/labels',null],[detail+'/episode/'+episode,'Synthetic episode'],[detail+'/leaving','Ready to leave?'],['/','Podcasts'],['/problems','Problems'],['/activity','Activity']]) {
      await settle();
      await page('Page.navigate', {url: origin + path});
      await waitFor(`location.pathname===${JSON.stringify(path)} && document.readyState==='complete'`, `${path} opened`);
      if (heading) assert.equal(await evaluate(`document.querySelector('h1').textContent.trim()`), heading);
      const count = await fillIn(), before = await evaluate(entered);
      await evaluate(`(() => {const ask=window.fetch.bind(window); window.answers=0; window.fetch=(...a)=>ask(...a).then(r=>{setTimeout(()=>window.answers++,300);return r;}); return true;})()`);
      const refreshes = await evaluate(`!!document.querySelector('[data-live], [data-activity-live]')`);
      if (refreshes) {
        await waitFor(`window.answers>0`, `${path} refreshed by its timer`);
        assert.equal(await evaluate(entered), before, `${path}: the timed refresh lost input`);
        const asked = await evaluate(`window.answers`);
        await evaluate(`document.dispatchEvent(new Event('visibilitychange')); true`);
        await waitFor(`window.answers>${asked}`, `${path} answered on return`);
        assert.equal(await evaluate(entered), before, `${path}: coming back lost input`);
      } else {
        await delay(1200);
        assert.equal(await evaluate(entered), before, `${path}: input lost`);
      }
      if (path === detail) {
        // Another change, as from a second window: the section says that it
        // waits, and follows once the entry is undone.
        const post = (action, state) => `fetch('${detail}/${action}',{method:'POST',headers:{Accept:'application/json'},body:new URLSearchParams(new FormData(document.querySelector('.overview-actions form[action$="/${action}"]')))}).then(r=>{window.${state}=r.ok;}); true`;
        await evaluate(post('pause', 'elsewhere'));
        await waitFor(`window.elsewhere===true`, 'pause from elsewhere');
        const waiting = `document.querySelector('[data-view-region=filters] [data-live-paused]')`;
        await waitFor(`(document.dispatchEvent(new Event('visibilitychange')), ${waiting}!==null)`, 'note in a section with unsent input');
        assert.equal(await evaluate(entered), before, 'a change from elsewhere lost input');
        await evaluate(`(() => {const region=document.querySelector('[data-view-region=filters]'); for(const f of region.querySelectorAll('input:not([type=hidden])')){f.value=f.defaultValue; f.dispatchEvent(new Event('change',{bubbles:true}));} return true;})()`);
        await waitFor(`${waiting}===null`, 'section follows after the entry was undone');
        // An action on this page takes the other entries over into the state it
        // leads to. What agrees to something has to be confirmed again.
        await evaluate(`document.querySelector('.overview-actions form[action$="/resume"]').requestSubmit(); true`);
        await waitFor(`!!document.querySelector('.overview-actions form[action$="/pause"]') && !document.querySelector('[data-live-paused]')`, 'resume followed in place');
        assert(await evaluate(`document.querySelector('#source-url').value==='unsent' && document.querySelector('#feed-login-password').value==='unsent' && document.querySelector('#poll-interval-choice').selectedIndex===1 && document.querySelector('#delete-confirm').value==='' && !document.querySelector('.source-change-form [name=confirm]').checked`), 'entries after another action');
        // Saving one setting leaves the entries in the others alone, twice in a row.
        for (const choice of [2, 3]) {
          await evaluate(`(() => {const f=document.querySelector('#poll-interval-choice'); f.selectedIndex=${choice}; f.form.querySelector('button').click(); return true;})()`);
          await waitFor(`document.querySelector('#poll-interval-choice').options[${choice}].defaultSelected && document.querySelector('#management-feedback').innerText.includes('Save: saved')`, 'setting saved in place');
          assert(await evaluate(`document.querySelector('#source-url').value==='unsent' && document.querySelector('#feed-login-username').value==='unsent' && document.querySelector('#feed-login-password').value==='unsent'`), 'saving one setting lost another entry');
        }
        // A save based on an old state is refused, shows the current one and
        // keeps the entry, so that it can be saved after a second look.
        await evaluate(`(() => {const f=document.querySelector('#poll-interval-choice'); f.selectedIndex=1; f.form.elements.generation.value='1'; f.form.querySelector('button').click(); return true;})()`);
        await waitFor(`document.querySelector('#management-feedback').innerText.includes('Save: not done. The settings changed in the meantime. This page now shows the current state. What you entered is still here.')`, 'outdated save refused in place');
        await waitFor(`document.querySelector('#poll-interval-choice').form.elements.generation.value!=='1' && document.querySelector('#poll-interval-choice').selectedIndex===1 && document.querySelector('#feed-login-password').value==='unsent'`, 'entry kept in the current state');
        await evaluate(`document.querySelector('#poll-interval-choice').form.requestSubmit(); true`);
        await waitFor(`document.querySelector('#poll-interval-choice').options[1].defaultSelected`, 'second try saved');
      }
      if (['/settings/resources','/settings/notifications','/settings/backups',detail].includes(path)) assert(count>0, `${path}: no field tried`);
    }
    await page('Page.removeScriptToEvaluateOnNewDocument', {identifier: fast});
    // A refused save keeps every entry on the page, also a secret, which the
    // server never sends back.
    await navigate('/settings/storage','Free space settings');
    await evaluate(`(() => {window.sameDocument=true; const f=document.querySelector('[name="value.DISK_RESERVE_BYTES"]').form; f.elements['change.DISK_RESERVE_BYTES'].value='save'; f.elements['value.DISK_RESERVE_BYTES'].value='3 G'; f.requestSubmit(); return true;})()`);
    await waitFor(`document.querySelector('#management-feedback').innerText.includes('write the size with a unit') && document.querySelector('#management-feedback').innerText.includes('What you entered is still here.')`, 'refused size shown in place');
    assert(await evaluate(`window.sameDocument && document.querySelector('[name="value.DISK_RESERVE_BYTES"]').value==='3 G' && document.querySelector('[name="change.DISK_RESERVE_BYTES"]').value==='save'`), 'refused save lost the entry');
    await evaluate(`(() => {const f=document.querySelector('[name="value.DISK_RESERVE_BYTES"]'); f.value='3 GiB'; document.querySelector('#versions-newest').value='9'; f.form.requestSubmit(); return true;})()`);
    await waitFor(`document.querySelector('[name="value.DISK_RESERVE_BYTES"]').defaultValue==='3 GiB' && document.querySelector('#settings-pending').innerText.includes('Restart required')`, 'corrected size saved in place');
    assert(await evaluate(`window.sameDocument && document.querySelector('#versions-newest').value==='9'`), 'saving one form lost the entry of another');
    // Where only a reload helps, the note warns that it removes the entry.
    await evaluate(`(() => {const f=document.querySelector('#versions-newest').form; f.elements.csrf.value='outdated'; f.requestSubmit(); return true;})()`);
    await waitFor(`document.querySelector('#management-feedback').innerText.includes('but reloading removes it. Copy it first.') && document.querySelector('#versions-newest').value==='9'`, 'entry kept when only a reload helps');
    await navigate('/settings/notifications','Notifications');
    await evaluate(`(() => {window.sameDocument=true; const f=document.querySelector('#notification-provider').form; f.elements.endpoint.type='text'; f.elements.endpoint.value='http://plain.invalid/hook'; f.elements.token.value='unsent-secret'; f.elements.confirm.checked=true; f.requestSubmit(); return true;})()`);
    await waitFor(`document.querySelector('#management-feedback').innerText.includes('What you entered is still here.')`, 'refused receiver shown in place');
    assert(await evaluate(`window.sameDocument && document.querySelector('[name=endpoint]').value==='http://plain.invalid/hook' && document.querySelector('[name=token]').value==='unsent-secret' && !document.documentElement.outerHTML.includes('unsent-secret')`), 'refused save lost the token or wrote it into the page');
    // These pages used to ask for a reload.
    const job = `/jobs/${await (async () => {
      await evaluate(`(() => {window.started=''; fetch('${detail}/verify',{method:'POST',headers:{Accept:'application/json'},body:new URLSearchParams({csrf:document.querySelector('input[name=csrf]').value})}).then(r=>r.json()).then(r=>{window.started=r.jobs[0];}); return true;})()`);
      await waitFor(`window.started!==''`, 'verification admitted');
      return evaluate(`window.started`);
    })()}`;
    for (const [path, heading] of [[job,'Action status'],['/settings/notifications','Notifications'],[detail+'/distribution',null]]) {
      await settle();
      await page('Page.navigate', {url: origin + path});
      await waitFor(`location.pathname===${JSON.stringify(path)} && document.readyState==='complete' && document.querySelector('[data-live]')!==null`, `${path} opened`);
      if (heading) assert.equal(await evaluate(`document.querySelector('h1').textContent.trim()`), heading);
      await evaluate(`document.querySelector('[data-live]').append('synthetic outdated status'); true`);
      await waitFor(`!document.body.innerText.includes('synthetic outdated')`, `${path} follows without a reload`, 25);
    }
    console.log('Real browser: unsent input survives the timed refresh, coming back and other actions on every page.');
  } else if (mode === 'settings') {
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await navigate('/settings','General settings');
    assert(await evaluate(`!document.querySelector('[name="value.LOG_FORMAT"]') && document.body.innerText.includes('Set in the container’s environment')`),'locked preference editable');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for(const width of [1440,375]) {await viewport(width);await typography(`settings ${scheme} ${width}`);await capture(`General settings ${scheme} ${width}`);}
    }
    await viewport(1440);
    const stale = await evaluate(`document.querySelector('input[name=revision]').value`);
    await evaluate(`document.querySelector('[name="value.POLL_INTERVAL"]').focus();true`);
    await page('Input.dispatchKeyEvent',{type:'keyDown',key:'Tab',code:'Tab',windowsVirtualKeyCode:9});
    await page('Input.dispatchKeyEvent',{type:'keyUp',key:'Tab',code:'Tab',windowsVirtualKeyCode:9});
    assert(await evaluate(`document.activeElement.name==='change.POLL_INTERVAL'`),'keyboard focus order');
    await evaluate(`document.querySelector('[name="change.POLL_INTERVAL"]').value='save';document.querySelector('[name="value.POLL_INTERVAL"]').value='2h';document.querySelector('input[name=action][value=patch]').form.requestSubmit();true`);
    await waitFor(`document.querySelector('#settings-pending')?.innerText.includes('Restart required')`,'pending restart');
    await capture('Pending restart');
    await evaluate(`document.querySelector('input[name=revision]').value=${JSON.stringify(stale)};document.querySelector('input[name=action][value=patch]').form.requestSubmit();true`);
    await waitFor(`document.querySelector('h1')?.innerText==='This was not done'`,'stale settings refusal');
    await capture('Stale settings refusal');
    await navigate('/settings/resources','Resources settings');
    await evaluate(`document.querySelector('#preset').value='constrained';document.querySelector('form[method=GET]').requestSubmit();true`);
    await waitFor(`document.body.innerText.includes('Cannot apply this profile')`,'locked preset conflict');
    await navigate('/settings/resources?preset=performance','Resources settings');
    await waitFor(`document.querySelector('input[name=preset][value=performance]')`,'preset preview');
    for(const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for(const width of [1440,375]) {await viewport(width);await typography(`resource settings ${scheme} ${width}`);await capture(`Resource preset ${scheme} ${width}`);}
    }
    await evaluate(`document.querySelector('input[name=action][value=preset]').form.requestSubmit();true`);
    await waitFor(`document.body.innerText.includes('Profile after a restart') && document.body.innerText.includes('performance') && location.search===''`,'atomic resource preset');
    assert(await evaluate(`document.body.innerText.includes('64 MiB (67,108,864 bytes)')`),'locked byte setting not shown in readable units');
    await navigate('/settings/storage','Free space settings');
    await typography('storage settings');
    await capture('Storage reserves');
    assert(await evaluate(`/^[0-9.]+ [KMGT]iB$/.test(document.querySelector('[name="value.DISK_RESERVE_BYTES"]').value)`),'size input not readable');
    await evaluate(`document.querySelector('[name="change.DISK_RESERVE_BYTES"]').value='save';document.querySelector('[name="value.DISK_RESERVE_BYTES"]').value='3 GiB';document.querySelector('input[name=action][value=patch]').form.requestSubmit();true`);
    await waitFor(`location.pathname==='/settings/storage' && document.readyState==='complete' && document.querySelector('h1')?.textContent==='Free space settings' && document.body.innerText.includes('3 GiB (3,221,225,472 bytes)') && document.querySelector('[name="value.DISK_RESERVE_BYTES"]').value==='3 GiB'`,'readable size save and reload');
    await evaluate(`document.querySelector('[name="change.DISK_RESERVE_BYTES"]').value='save';document.querySelector('[name="value.DISK_RESERVE_BYTES"]').value='3 G';document.querySelector('input[name=action][value=patch]').form.requestSubmit();true`);
    await waitFor(`document.querySelector('h1')?.innerText==='This was not done' && document.body.innerText.includes('write the size with a unit')`,'ambiguous size refusal');
    console.log('Real browser: local settings, keyboard, locks, stale refusal, pending revision, preset preview and save, readable size entry, both themes and widths.');
  } else if (mode === 'backup') {
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await navigate('/settings/backups', 'Backups');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) { await viewport(width); await typography(`backup ${scheme} ${width}`); }
    }
    await settle();
    await evaluate(`document.querySelector('#backup-zone').value='Europe/Berlin'; document.querySelector('#backup-clock').value='03:30'; document.querySelector('#backup-keep').value='0'; document.querySelector('input[name=enabled]').checked=true; document.querySelector('input[name=action][value=settings]').form.requestSubmit(); true`);
    await waitFor(`document.readyState==='complete' && document.querySelector('#backup-zone')?.defaultValue==='Europe/Berlin' && document.querySelector('#backup-keep')?.defaultValue==='0' && !document.querySelector('input[name=enabled]').checked`, 'native zero-retention policy');
    await settle();
    const written = `document.querySelector('#backup-result')?.textContent.trim()==='Backup written and verified'`;
    await evaluate(`document.querySelector('input[name=action][value=now]').form.requestSubmit(); true`);
    await waitFor(`document.readyState==='complete' && location.pathname==='/settings/backups' && document.querySelector('#backup-result')?.textContent.trim()!=='No backup attempted yet'`, 'native manual backup accepted');
    for(let i=0;i<8;i++) {
      if(await evaluate(written))break;
      await navigate('/backup', 'Backups');
    }
    assert(await evaluate(written),'manual backup completion not observed');
    // Status follows a second backup without a reload; a half-typed setting,
    // an opened section and the focused field stay as they are.
    await page('Emulation.setScriptExecutionDisabled',{value:false});
    await navigate('/settings/backups', 'Backups');
    await settle();
    // Requests that the page cancels at any moment must not disturb the test.
    await evaluate(`(() => {for (let i=0; i<20; i++) {const c=new AbortController(); fetch('/static/style.css?'+i,{signal:c.signal}).catch(()=>{}); setTimeout(()=>c.abort(),i%4);} return true;})()`);
    await delay(500);
    const observed = await evaluate(`(() => {window.sameDocument=true; const zone=document.querySelector('#backup-zone'); zone.focus(); zone.value='Europe/Unfinis'; zone.dispatchEvent(new Event('input',{bubbles:true})); document.querySelector('#move-archive').open=true; return document.querySelector('[data-view-region=backup-status] [data-observed] time').dateTime;})()`);
    await evaluate(`fetch('/settings/backups',{method:'POST',body:new URLSearchParams({csrf:document.querySelector('input[name=csrf]').value,action:'now',confirm:'yes'})}).then(r => r.ok)`);
    await delay(1100);
    await evaluate(`document.dispatchEvent(new Event('visibilitychange')); true`);
    await waitFor(`document.querySelector('[data-view-region=backup-status] [data-observed] time').dateTime!==${JSON.stringify(observed)}`, 'status refreshed in place');
    await waitFor(written, 'second backup observed without a reload');
    assert(await evaluate(`window.sameDocument===true && document.activeElement===document.querySelector('#backup-zone') && document.activeElement.value==='Europe/Unfinis' && document.querySelector('#move-archive').open`), 'live refresh disturbed the form');
    // A link that merely has the focus, as after a click, keeps it and does not
    // hold its section back.
    await evaluate(`(() => {const region=document.querySelector('[data-view-region=backup-status]'); region.append('synthetic outdated status'); region.querySelector('a[href=""]').focus(); return true;})()`);
    await waitFor(`(document.dispatchEvent(new Event('visibilitychange')), !document.body.innerText.includes('synthetic outdated status'))`, 'section with a focused link follows');
    assert(await evaluate(`document.activeElement===document.querySelector('[data-view-region=backup-status] a[href=""]')`), 'live refresh lost the focus');
    // A page in view follows for as long as it is open, here 31 hours by its
    // clock. One that was out of view asks for nothing, and catches up at once.
    const outdated = 'synthetic outdated status';
    const makeOutdated = `document.querySelector('[data-view-region=backup-status]').append('${outdated}'); true`;
    const upToDate = `!document.body.innerText.includes('${outdated}')`;
    const view = state => `(() => {Object.defineProperty(document,'hidden',{configurable:true,value:${state==='hidden'}}); document.dispatchEvent(new Event('visibilitychange')); return true;})()`;
    await evaluate(`(() => {const real=Date.now.bind(Date), fetching=window.fetch.bind(window); window.asked=0; window.refuse=false; Date.now=()=>real()+31*3600*1000; window.fetch=(...a)=>{window.asked++; return window.refuse?Promise.reject(new TypeError('synthetic failure')):fetching(...a);}; return true;})()`);
    await evaluate(makeOutdated);
    await evaluate(view('visible'));
    await waitFor(upToDate, 'refresh after a long time in view');
    await delay(300);
    await evaluate(view('hidden'));
    await evaluate(makeOutdated);
    const askedBefore = await evaluate(`window.asked`);
    await delay(6000);
    assert.equal(await evaluate(`window.asked`), askedBefore, 'a page out of view asked the server');
    await evaluate(view('visible'));
    await waitFor(upToDate, 'refresh at once on return');
    // Failures are shown and never end the refresh.
    await evaluate(`window.refuse=true`);
    for (let i = 0; i < 7; i++) { await delay(120); await evaluate(view('visible')); }
    await waitFor(`document.querySelector('[data-live-note]').textContent.startsWith('No answer from PodCairn')`, 'failure note');
    await evaluate(`window.refuse=false`);
    await evaluate(makeOutdated);
    await evaluate(view('visible'));
    await waitFor(`${upToDate} && document.querySelector('[data-live-note]').textContent===''`, 'recovery after failures');
    await navigate('/activity', 'Activity');
    await settle();
    await evaluate(`(() => {const real=Date.now.bind(Date); Date.now=()=>real()+31*3600*1000; document.querySelector('[data-activity-live]').append('${outdated}'); return true;})()`);
    await evaluate(view('hidden'));
    await evaluate(view('visible'));
    await waitFor(upToDate, 'activity refresh after a long time');
    console.log('Real browser: backup policy, zero retention, manual publication, responsive forms and no-script operation passed.');
  } else if (mode === 'directory') {
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await navigate('/add', 'Add podcast');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) { await viewport(width); await typography(`directory ${scheme} ${width}`); }
    }
    await settle();
    await evaluate(`document.querySelector('#directory-query').value='Field Notes'; document.querySelector('#directory-country').value='DE'; document.querySelector('form[action="/add/search"]').requestSubmit(); true`);
    await waitFor(`location.pathname==='/add/search' && document.readyState==='complete' && document.body.innerText.includes('Directory fixture title') && !!document.querySelector('form[action="/add/preview"]')`, 'directory search result');
    assert(await evaluate(`!document.documentElement.outerHTML.includes('https://publisher.example/rss')`),'raw directory locator exposed');
    await typography('directory results mobile');
    await settle();
    await evaluate(`document.querySelector('form[action="/add/preview"]').requestSubmit(); true`);
    await waitFor(`location.pathname==='/add/preview' && document.readyState==='complete' && document.body.innerText.includes('Original publisher title') && !!document.querySelector('form[action="/add/confirm"]')`, 'independent original feed preview');
    await typography('directory preview mobile');
    await settle();
    await evaluate(`document.querySelector('form[action="/add/confirm"]').requestSubmit(); true`);
    await waitFor(`location.pathname==='/add/confirm' && document.readyState==='complete' && document.body.innerText.includes('PodCairn is working on it.')`, 'explicit subscription confirmation');
    // A directly entered public feed uses the same preview, also with the
    // inline management script active (the preview button navigates).
    await page('Emulation.setScriptExecutionDisabled',{value:false});
    await navigate('/add', 'Add podcast');
    await evaluate(`document.querySelector('#url').value='https://publisher.example/direct'; document.querySelector('button[formaction="/add/rss-preview"]').click(); true`);
    await waitFor(`location.pathname==='/add/rss-preview' && document.readyState==='complete' && document.querySelector('#feed-preview h3')?.textContent==='Direct fixture title' && document.body.innerText.includes('Fixture Narrator') && document.body.innerText.includes('1 Feb 2024 to 1 Mar 2024') && !!document.querySelector('form[action="/add/confirm"]')`, 'direct feed preview');
    assert(await evaluate(`!document.documentElement.outerHTML.includes('publisher.example/cover') && ![...document.images].some(i => !i.src.startsWith(location.origin))`),'preview embedded a remote resource');
    // Several formats: the best is recommended and preselected, the choice is
    // keyboard-reachable form state submitted with the confirmation.
    assert(await evaluate(`(() => {const f=document.querySelector('fieldset.audio-format-choice');if(!f)return false;const checked=f.querySelector('input[name=audio_format]:checked');return checked?.value==='flac' && checked.closest('label').innerText.includes('recommended') && f.querySelectorAll('input[name=audio_format]').length===3;})()`),'audio format choice missing or not preselected');
    for (const width of [1440,375]) { await viewport(width); await typography(`direct preview ${width}`); }
    await settle();
    await evaluate(`document.querySelector('form[action="/add/confirm"]').requestSubmit(); true`);
    await waitFor(`location.pathname==='/add/confirm' && document.readyState==='complete' && document.body.innerText.includes('PodCairn is working on it.')`, 'direct preview confirmation');
    console.log('Real browser: directory results, independent feed preview, direct feed preview, confirmation, responsive forms and no-script operation passed.');
  } else if (mode === 'reconciliation') {
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    const title = 'Synthetic reconciliation';
    const preview = `document.readyState==='complete' && document.querySelector('h1')?.textContent.trim()==='Compare feed and archive'`;
    const back = `document.readyState==='complete' && location.pathname===${JSON.stringify(detail)} && document.querySelector('h1')?.textContent.trim()===${JSON.stringify(title)}`;
    const submit = async (selector, condition, label) => {
      await settle();
      await evaluate(`(() => {const button=document.querySelector(${JSON.stringify(selector)});if(!button)return false;const confirm=button.form.querySelector('input[name=confirm]');if(confirm)confirm.checked=true;button.click();return true;})()`);
      await waitFor(condition,label);
    };
    const openSettings = async () => {
      await evaluate(`document.getElementById('feed-address').open=true; true`);
    };
    const currentPreview = async () => {
      await openSettings();
      await submit('#feed-address form[action$="/reconciliation"] button',preview,'current-source preview');
    };
    const sourcePreview = async (path, condition, label) => {
      await openSettings();
      await evaluate(`document.querySelector('#source-url').value=${JSON.stringify('https://example.invalid/'+path)}; true`);
      await submit('#feed-address .source-change-form button',condition,label);
    };
    const action = value => `button[name=action][value="${value}"]`;
    const failure = value => `document.readyState==='complete' && document.body.innerText.includes(${JSON.stringify(value)})`;
    const safe = () => evaluate(`!document.documentElement.outerHTML.includes('private-identity-marker') && !document.documentElement.outerHTML.includes('https://example.invalid/') && !document.documentElement.outerHTML.includes('synthetic-source-marker')`);
    const refusal = async label => {
      assert(await safe(),`${label}: private evidence leaked`);
      assert(await evaluate(`!!document.querySelector('#refusal-reason') && !document.querySelector('form') && document.querySelector('link[rel=icon]')?.getAttribute('href')==='/static/favicon.svg'`),`${label}: missing read-only themed document`);
      for (const scheme of ['dark','light']) {
        await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
        for (const width of [1440,390]) {
          await viewport(width);
          assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1 && !!document.querySelector('main a[href="/problems"]')`),`${label}: overflow or missing recovery link`);
          assert.equal(await evaluate('getComputedStyle(document.body).fontFamily'),family,`${label}: inconsistent font`);
          if (captureDir) await settle();
          await capture(`${label} ${scheme} ${width}`);
        }
      }
      await viewport(1440);
      await settle();
      await evaluate(`document.querySelector('main a[href="/problems"]').focus(); true`);
      await page('Input.dispatchKeyEvent',{type:'keyDown',key:'Enter',code:'Enter',windowsVirtualKeyCode:13,nativeVirtualKeyCode:13,text:'\r',unmodifiedText:'\r'});
      await page('Input.dispatchKeyEvent',{type:'keyUp',key:'Enter',code:'Enter',windowsVirtualKeyCode:13,nativeVirtualKeyCode:13});
      await waitFor(`location.pathname==='/problems' && document.readyState==='complete'`,'keyboard recovery navigation');
    };
    await navigate(detail,title);
    await currentPreview();
    assert(await safe(),'preview leaked private publisher evidence');
    const cancelled = await evaluate('location.pathname');
    assert.equal(await evaluate(`document.querySelectorAll('tbody tr').length`),50,'first page not bounded');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,390]) {await viewport(width);await typography(`reconciliation ${scheme} ${width}`);}
    }
    await viewport(1440);
    await settle();
    await evaluate(`document.querySelector('a[href="?page=1"]').click(); true`);
    await waitFor(`location.search==='?page=1' && document.readyState==='complete' && document.querySelectorAll('tbody tr').length===5`,'bounded second page');
    await settle();
    // Native keyboard cancellation on the second page, without page scripts.
    await evaluate(`document.querySelector('button[value=cancel]').focus(); true`);
    const enter = {key:'Enter',code:'Enter',windowsVirtualKeyCode:13,nativeVirtualKeyCode:13};
    await page('Input.dispatchKeyEvent',{type:'keyDown',...enter,text:'\r',unmodifiedText:'\r'});
    await page('Input.dispatchKeyEvent',{type:'keyUp',...enter});
    await waitFor(back,'keyboard cancellation');
    await page('Page.navigate',{url:origin+cancelled});
    await waitFor(failure('This preview has expired. Start it again.'),'cancelled preview cannot replay');
    await refusal('Expired reconciliation preview');
    await navigate(detail,title);
    await sourcePreview('unavailable',failure('The new feed address could not be read.'),'refused prospective source');
    await refusal('Prospective source refused');
    await navigate(detail,title);
    await sourcePreview('stale',preview,'prospective preview');
    await submit(action('apply'),failure('The feed changed or can’t be read. Start the preview again.'),'stale confirmation refused');
    await refusal('Stale reconciliation confirmation');
    await navigate(detail,title);
    await currentPreview();
    await submit(action('apply'),back,'current-source mapping confirmation');
    await currentPreview();
    await submit(action('distinct-all'),back,'explicit distinct acquisition authorization');
    await sourcePreview('rotated?token=synthetic-source-marker',preview,'explicit rotation preview');
    assert(await safe(),'rotation preview leaked private evidence');
    const applied = await evaluate('location.pathname');
    await submit(action('apply'),back,'source and mapping confirmation');
    await openSettings();
    assert(await evaluate(`!!document.querySelector('form[action$="/reconciliation-resources"]')`),'changed resource qualification missing');
    await submit('form[action$="/reconciliation-resources"] button',back+` && !document.querySelector('form[action$="/reconciliation-resources"]')`,'explicit resource qualification');
    await page('Page.navigate',{url:origin+applied});
    await waitFor(failure('This preview has expired. Start it again.'),'confirmed preview cannot replay');
    await page('Emulation.setScriptExecutionDisabled',{value:false});
    console.log('Real browser: reconciliation paging, cancellation, stale/refused/replay, explicit current/rotated mappings, distinct acquisition and changed-resource release with native forms.');
  } else if (mode === 'rss') {
    const dist = detail + '/distribution';
    const click = async (selector, condition, label) => {
      await settle();
      await evaluate(`document.querySelector(${JSON.stringify(selector)}).click(); true`);
      await waitFor(condition, label);
    };
    const text = value => `document.readyState==='complete' && document.body.innerText.includes(${JSON.stringify(value)})`;
    const rows = n => `document.readyState==='complete' && document.querySelectorAll('.credential-row').length===${n}`;
    const action = value => `button[name=action][value="${value}"]`;
    await navigate('/settings/distribution', 'Private RSS settings');
    await click(action('enable'), text('Turn off for all…'), 'global enable');
    await navigate(dist, 'Example');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,390]) {
        await viewport(width); await typography(`distribution ${scheme} ${width}`);
        assert(await evaluate(`getComputedStyle(document.querySelector('.badge.success')).backgroundColor!==getComputedStyle(document.querySelector('.badge.warning')).backgroundColor`),'status colors indistinguishable');
      }
    }
    await viewport(1440);
    await click(action('enable'),text('Turn off for this podcast…'),'archive enable');
    const create = async () => {
      await evaluate(`document.querySelector('#client-label').value='Phone'; true`);
      await click(action('create'),text('Save this login now'),'one-time credential');
      assert(await evaluate(`document.querySelectorAll('.credential-result .copy-field code').length===2`),'one-time fields missing');
    };
    await create();
    // Synthetic credentials never leave the browser or appear in logs.
    await send('Browser.grantPermissions',{origin,permissions:['clipboardReadWrite','clipboardSanitizedWrite']});
    await page('Page.bringToFront');
    const pressCopy = async selector => {
      await settle();
      const target = await evaluate(`(() => {const button=document.querySelector(${JSON.stringify(selector)}); if(!button || button.hidden) return null; button.scrollIntoView({block:'center'}); const rect=button.getBoundingClientRect();return {x:rect.x+rect.width/2,y:rect.y+rect.height/2};})()`);
      assert(target,'clipboard action unavailable in qualified HTTPS browser');
      await page('Input.dispatchMouseEvent',{type:'mousePressed',...target,button:'left',clickCount:1});
      await page('Input.dispatchMouseEvent',{type:'mouseReleased',...target,button:'left',clickCount:1});
    };
    for (const i of [0,1]) {
      await pressCopy(`.credential-result .copy-field:nth-of-type(${i+1}) [data-copy-value]`);
      await waitFor(`!!document.querySelectorAll('.credential-result .copy-status')[${i}]?.textContent`,'credential copy result');
      assert(await evaluate(`document.querySelectorAll('.credential-result .copy-status')[${i}].textContent==='Copied.'`),'qualified browser refused clipboard write');
      const copied=await page('Runtime.evaluate',{expression:`navigator.clipboard.readText().then(s=>s===document.querySelectorAll('.credential-result code')[${i}].textContent)`,awaitPromise:true,returnByValue:true});
      assert(copied.result.value===true,'clipboard value mismatch');
    }
    await navigate(dist,'Example');
    await pressCopy('.copy-field:has(#archive-feed-url) button');
    await waitFor(text('Copied.'),'feed URL copy');
    const feedCopy=await page('Runtime.evaluate',{expression:`navigator.clipboard.readText().then(s=>s===document.querySelector('#archive-feed-url').textContent)`,awaitPromise:true,returnByValue:true});
    assert(feedCopy.result.value===true,'feed clipboard mismatch');
    assert(!await evaluate(`!!document.querySelector('.credential-result')`),'secret redisplayed');
    await create(); await navigate(dist,'Example');
    assert(await evaluate(rows(2)),'two grants absent');
    await click(action('prepare-rotate'),text('Replace login?'),'rotate confirmation');
    await click('.confirmation-panel a',rows(2),'cancel confirmation');
    await click(action('prepare-rotate'),text('Replace login?'),'rotate confirmation');
    await click(action('rotate'),text('Save this login now'),'rotate credential');
    await navigate(dist,'Example');
    await navigate(deletionPath+'/distribution','Synthetic archive');
    assert(await evaluate(rows(0)),'other archive credential leaked');
    await navigate(dist,'Example');
    await click(action('prepare-revoke'),text('Revoke login?'),'revoke confirmation');
    await click(action('revoke'),rows(1),'revoke credential');
    await evaluate(`document.querySelector('#client-label').value='URL client';document.querySelector('#credential-type').value='url';true`);
    await click(action('create'),text('Save this private address now'),'one-time private URL');
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,390]) {await viewport(width);await typography(`private URL ${scheme} ${width}`);}
    }
    await pressCopy('.credential-result [data-copy-value]');
    await waitFor(text('Copied.'),'private URL copy');
    const urlCopy=await page('Runtime.evaluate',{expression:`navigator.clipboard.readText().then(s=>s===document.querySelector('.credential-result code').textContent && s.includes('/url/'))`,awaitPromise:true,returnByValue:true});
    assert(urlCopy.result.value===true,'private URL clipboard mismatch');
    await navigate(dist,'Example');
    assert(await evaluate(rows(2)),'mixed grant types absent');
    assert(!await evaluate(`!!document.querySelector('.credential-result')`),'private URL redisplayed');
    await click('.credential-row[data-kind="url"] '+action('prepare-rotate'),text('Replace login?'),'private URL rotation confirmation');
    await click(action('rotate'),text('Save this private address now'),'private URL rotation');
    await navigate(dist,'Example');
    await click('.credential-row[data-kind="url"] '+action('prepare-revoke'),text('Revoke login?'),'private URL revocation confirmation');
    await click(action('revoke'),rows(1),'private URL revoked');
    const unsupported=await page('Page.addScriptToEvaluateOnNewDocument',{source:`Object.defineProperty(navigator,'clipboard',{value:undefined});`});
    await navigate(dist,'Example');
    assert(await evaluate(`document.querySelector('[data-copy-value]').hidden && !!document.querySelector('#archive-feed-url').textContent`),'unsupported clipboard fallback missing');
    await page('Page.removeScriptToEvaluateOnNewDocument',{identifier:unsupported.identifier});
    await page('Emulation.setScriptExecutionDisabled',{value:true});
    await navigate(dist,'Example');
    assert(await evaluate(`document.querySelector('[data-copy-value]').hidden && !!document.querySelector('#archive-feed-url').textContent`),'manual copy unavailable');
    await page('DOM.enable');
    const keyboardSubmit = async value => {
      await settle();
      const selector=action(value);
      const root=(await page('DOM.getDocument')).root;
      const nodeId=(await page('DOM.querySelector',{nodeId:root.nodeId,selector})).nodeId;
      assert(nodeId,'keyboard target missing');
      await page('DOM.focus',{nodeId});
      assert(await evaluate(`document.activeElement===document.querySelector(${JSON.stringify(selector)})`),'keyboard focus missing');
      // Enter requires the character event as well as the physical key. A
      // rawKeyDown alone does not activate a native submit button in Chromium.
      const key={key:'Enter',code:'Enter',windowsVirtualKeyCode:13,nativeVirtualKeyCode:13};
      await page('Input.dispatchKeyEvent',{type:'keyDown',...key,text:'\r',unmodifiedText:'\r'});
      await page('Input.dispatchKeyEvent',{type:'keyUp',...key});
    };
    await keyboardSubmit('prepare-disable');
    await waitFor(text('Turn off private RSS of this podcast?'),'no-JS keyboard confirmation');
    await keyboardSubmit('disable');
    await waitFor(text('Turn on for this podcast'),'no-JS disable');
    await page('Emulation.setScriptExecutionDisabled',{value:false});
    await navigate(detail+'/requalify/'+episode,'Try this episode again');
    await viewport(390);await typography('requalification mobile');
    assert(await evaluate(`document.body.innerText.includes('Example') && document.body.innerText.includes('Episode 0') && document.querySelector('a[href$="#episodes"]')!==null`),'missing selected episode context');
    await evaluate(`document.querySelector('input[name=confirm]').checked=true; true`);
    await click('form[action$="/'+episode+'"] button[type=submit]',text('Trying the episode again'),'episode recheck admission');
    console.log('Real browser: scoped RSS lifecycle, clipboard, keyboard/no-JS, light/dark, responsive controls and recheck admission passed.');
  } else {
  await waitFor(`(() => { const covers=[...document.querySelectorAll('img[src*="/cover.jpg"]')]; return covers.length >= 2 && covers.every(img=>img.complete && img.naturalWidth>0); })()`, 'parallel home covers rendered');
  for (const width of [1440,390]) { await viewport(width); await typography(`home at ${width}`); }
  await viewport(1440);
  await navigate(detail, 'Example');
  await evaluate(`document.querySelector('#feed-address').open=true; true`);
  for (const width of [1440,390]) {
    await viewport(width);
    await typography(`detail at ${width}`);
    const sourceLayout = await evaluate(`(() => {
      const form = document.querySelector('#feed-address .source-change-form');
      const bounds = selector => { const r = form.querySelector(selector).getBoundingClientRect(); return {left:r.left,right:r.right,top:r.top,bottom:r.bottom,width:r.width,height:r.height}; };
      return {url:bounds('#source-url'),mode:bounds('#source-mode'),confirmation:bounds('.source-change-confirm'),save:bounds('button[type=submit]'),row:bounds('.source-change-actions')};
    })()`);
    const {url,mode,confirmation,save,row} = sourceLayout;
    assert(url.height > 0 && mode.top > url.bottom && confirmation.top > mode.bottom && save.top >= confirmation.bottom + 4, `source change controls overlap at ${width}: ${JSON.stringify(sourceLayout)}`);
    assert(save.height > 0 && save.left >= row.left - 1 && Math.abs(save.right - row.right) <= 1, `source save alignment at ${width}`);
    if (width <= 480) assert(Math.abs(save.width - row.width) <= 1, 'mobile save must fill its action row');
  }
  await viewport(1440);
  await navigate(detail+'/repair/'+episode, 'Repair episode');
  for (const scheme of ['dark','light']) {
    await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
    for (const width of [1440,390]) {
      await viewport(width); await typography(`repair ${scheme} at ${width}`);
      assert(await evaluate(`(() => {const form=document.querySelector('.repair-page form[action$="/plan"]'); const fields=[...form.querySelectorAll('fieldset')]; const choices=[...form.querySelectorAll('input[type=radio]')]; const data=new FormData(form); return fields.length===2 && choices.length===4 && data.get('mode')==='missing-exact' && data.get('source')==='backup' && choices.every(e=>{const label=e.closest('label'); const text=label.querySelector('span'); const r=label.getBoundingClientRect(); const t=text.getBoundingClientRect(); return r.width>0 && r.left>=0 && r.right<=innerWidth+1 && t.width>0 && t.right<=innerWidth+1 && text.scrollWidth<=text.clientWidth+1 && !e.disabled;});})()`), 'repair choices must be visible, wrapped and preserve defaults');
    }
  }
  await evaluate(`document.querySelector('.repair-page input[name=mode]:checked').focus(); true`);
  const arrow = {key:'ArrowDown',code:'ArrowDown',windowsVirtualKeyCode:40,nativeVirtualKeyCode:40};
  await page('Input.dispatchKeyEvent',{type:'keyDown',...arrow});
  await page('Input.dispatchKeyEvent',{type:'keyUp',...arrow});
  assert(await evaluate(`new FormData(document.querySelector('.repair-page form[action$="/plan"]')).get('mode')==='damaged-exact'`), 'repair choice keyboard selection');
  await evaluate(`document.querySelector('.repair-page form[action$="/plan"]').reset(); true`);
  await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:'dark'}]});
  await viewport(1440);
  await settle();
  await navigate('/', 'Podcasts');
  await evaluate(`document.querySelector('.page-heading a[href="/add"]').click()`);
  await waitFor(`location.pathname === '/add' && document.readyState === 'complete' && document.querySelector('h1')?.textContent.trim() === 'Add podcast'`, 'Add navigation');
  const layout = () => evaluate(`(() => {const field=document.querySelector('#url');const main=document.querySelector('main');return {family:getComputedStyle(document.body).fontFamily,font:parseFloat(getComputedStyle(field).fontSize),ratio:field.getBoundingClientRect().width/main.getBoundingClientRect().width,overflow:document.documentElement.scrollWidth>innerWidth+1,height:field.getBoundingClientRect().height,tag:field.tagName}})()`);
  await evaluate(`document.querySelector('#url').value='https://add.invalid/feed?token='+'x'.repeat(400); true`);
  for (const width of [1440, 390]) {
    await viewport(width);
    const result = await layout();
    await typography(`add at ${width}`);
    assert.equal(result.family, family, 'inconsistent page styling');
    assert.equal(result.tag, 'TEXTAREA');
    assert(result.font >= 16 && result.ratio >= .75 && result.height >= 100 && !result.overflow, `invalid RSS layout at ${width}: ${JSON.stringify(result)}`);
  }
  await viewport(1440);
  await settle();
  await evaluate(`document.querySelector('#url').value='https://add.invalid/feed?token='+'x'.repeat(400); document.querySelector('form[action="/podcasts"]').removeAttribute('data-inline'); document.querySelector('form[action="/podcasts"]').requestSubmit(); true`);
  await waitFor(`location.pathname === '/podcasts' && document.readyState === 'complete' && document.body.innerText.includes('PodCairn is working on it.')`, 'RSS form acceptance');
  await typography('accepted RSS');
  assert(!await evaluate(`document.body.innerText.includes('x'.repeat(300))`), 'private locator echoed');
  const jobPath = await evaluate(`document.querySelector('a[href^="/jobs/"]').getAttribute('href')`);
  assert.match(jobPath, /^\/jobs\/[a-f0-9]{32}$/);
  await navigate(jobPath, 'Action status');
  for (const width of [1440,390]) { await viewport(width); await typography(`job at ${width}`); }
  await viewport(1440);
  await navigate('/add', 'Add podcast');
  await page('DOM.enable');
  const {root} = await page('DOM.getDocument');
  const {nodeId} = await page('DOM.querySelector', {nodeId: root.nodeId, selector: '#opml'});
  assert(nodeId, 'missing OPML field');
  await page('DOM.setFileInputFiles', {nodeId, files: [opml]});
  await settle();
  await evaluate(`document.querySelector('form[action="/opml/import"]').removeAttribute('data-inline'); document.querySelector('form[action="/opml/import"]').requestSubmit(); true`);
  await waitFor(`location.pathname === '/opml/import' && document.readyState === 'complete' && document.body.innerText.includes('PodCairn is working on it.')`, 'OPML import acceptance');
  await typography('accepted OPML');
  await settle();
  await evaluate(`document.querySelector('#management-tools summary').click(); document.querySelector('form[action="/opml/export"] button').click(); true`);
  let exported = '';
  for (let i = 0; i < 80; i++) {
    try { exported = await readFile(join(downloads, 'podcairn-subscriptions.opml'), 'utf8'); if (exported.includes('</opml>')) break; } catch (err) { if (err.code !== 'ENOENT') throw err; }
    if (exportDownloadState === 'canceled') throw new Error('Chrome canceled OPML download');
    await delay(100);
  }
  // The downloaded bytes, not the availability of diagnostic CDP events,
  // determine whether the export succeeded.
  assert(exported.includes('https://example.invalid/feed') && exported.includes('</opml>'), 'OPML download missing');
  // Real browser-generated invalid forms: the authenticated document is
  // loaded normally; only the specified protection is invalidated.
  async function rejectForm(label, prepare, message) {
    await navigate('/add', 'Add podcast');
    await settle();
    await prepare();
    await evaluate(`document.querySelector('#url').value='https://denied.invalid/feed'; document.querySelector('form[action="/podcasts"]').removeAttribute('data-inline'); document.querySelector('form[action="/podcasts"]').requestSubmit(); true`);
    await waitFor(`location.pathname === '/podcasts' && document.body.innerText.includes(${JSON.stringify(message)})`, label);
  }
  await rejectForm('wrong CSRF', () => evaluate(`document.querySelector('form[action="/podcasts"] input[name=csrf]').value='wrong'; true`), 'This page was opened too long ago');
  await rejectForm('missing session', () => page('Network.deleteCookies', {name: '__Host-podcairn-session', url: origin+'/'}), 'Your session has ended');
  await rejectForm('null origin', () => evaluate(`(() => {const m=document.createElement('meta');m.name='referrer';m.content='no-referrer';document.head.append(m);return true})()`), 'Open PodCairn at the HTTPS address');
  // Progressive enhancement uses the same real browser-generated CSRF,
  // Origin and authenticated cookies, without navigating on ordinary actions.
  await navigate('/', 'Podcasts');
  const feedbackText = message => `document.querySelector('#management-feedback')?.textContent.includes(${JSON.stringify(message)})`;
  const inline = async (suffix, selector = 'button[type=submit]') => {
    await settle();
    return evaluate(`(() => { const f=[...document.querySelectorAll('form[data-inline]')].find(x=>x.getAttribute('action').endsWith(${JSON.stringify(suffix)})); if(!f) throw Error('inline form missing'); const button=f.querySelector(${JSON.stringify(selector)}); if(!button || button.disabled) throw Error('inline submit unavailable'); f.requestSubmit(button); return true; })()`);
  };
  const pausePath = detail + '/pause';
  const resumePath = detail + '/resume';
  const pauseButton = `document.querySelector('form[action="'+${JSON.stringify(pausePath)}+'"] button')`;
  const resumeButton = `document.querySelector('form[action="'+${JSON.stringify(resumePath)}+'"] button')`;
  assert(await evaluate(`${pauseButton}?.textContent.trim()==='Pause'`), 'home pause fixture must start active');
  await inline(pausePath);
  await waitFor(`location.pathname==='/' && ${resumeButton}?.textContent.trim()==='Resume' && ${feedbackText('saved')}`, 'inline home pause');
  await waitFor(`[...document.images].every(img=>img.complete)`, 'home pause updated artwork settled');
  await inline(resumePath);
  await waitFor(`location.pathname==='/' && ${pauseButton}?.textContent.trim()==='Pause' && ${feedbackText('saved')}`, 'inline home resume');
  await waitFor(`[...document.images].every(img=>img.complete)`, 'home resume updated artwork settled');
  await navigate(detail, 'Example');
  await evaluate(`document.querySelector('#filters').open=true; document.querySelector('#feed-address').open=true; document.querySelector('#source-url').value='https://draft.invalid/feed'; document.querySelector('#source-url').dispatchEvent(new Event('input',{bubbles:true})); document.querySelector('input[name=date]').value='2026-01-01'; true`);
  // Submit a setting without losing the unsubmitted private source draft.
  await inline('/download-after');
  await waitFor(`location.pathname===${JSON.stringify(detail)} && ${feedbackText('saved')}`, 'inline filter saved');
  await waitFor(`document.querySelector('#filters').open && document.querySelector('#feed-address').open && document.querySelector('#source-url').value==='https://draft.invalid/feed' && document.querySelector('input[name=date]').value==='2026-01-01' && document.querySelector('[data-view-region=source] [data-live-paused]')===null`, 'expanded details and unsaved draft retained');
  await navigate('/', 'Podcasts');
  await navigate(detail, 'Example');
  await evaluate(`document.querySelector('#filters').open=true; document.querySelector('input[name=date]').value='2026-01-02'; true`);
  await inline('/download-after');
  await waitFor(`location.pathname===${JSON.stringify(detail)} && document.querySelector('#filters').open && document.querySelector('input[name=date]').value==='2026-01-02' && ${feedbackText('saved')}`, 'filter updated in place');
  await inline('/verify');
  await waitFor(`location.pathname===${JSON.stringify(detail)} && ${feedbackText('Waiting to start')} && [...document.querySelectorAll('#management-feedback button')].some(b=>b.textContent==='Cancel')`, 'queued inline verification');
  await settle();
  await evaluate(`[...document.querySelectorAll('#management-feedback button')].find(b=>b.textContent==='Cancel').click(); true`);
  await waitFor(feedbackText('Cancelled'), 'inline verification cancelled');
  await settle();
  await inline('/verify');
  await waitFor(`location.pathname===${JSON.stringify(detail)} && ${feedbackText('missing')} && document.querySelector('.episodes').innerText.includes('File is missing')`, 'completed verification updates episode row');
  await inline('/unsubscribe');
  await waitFor(`location.pathname===${JSON.stringify(detail)} && document.querySelector('form[action$="/resubscribe"]')!==null`, 'in-place unsubscribe');
  await inline('/resubscribe');
  await waitFor(`location.pathname===${JSON.stringify(detail)} && document.querySelector('form[action$="/unsubscribe"]')!==null`, 'in-place resubscribe');
  assert(await evaluate(`document.querySelector('#delete-confirmation summary')?.textContent.includes('Delete podcast') && document.querySelector('form[action$="/delete"] input[name=mode]')?.value==='retire-delete'`), 'direct deletion choice missing');
  await navigate(deletionPath, 'Synthetic archive');
  assert(await evaluate(`document.querySelectorAll('.episodes tbody tr').length===1 && document.querySelector('.episodes tbody tr').cells[1].textContent.trim()==='1 Jan 2026'`), 'refresh fixture must start with one episode');
  await inline('/refresh');
  // An existing completion notice must not cover an open destructive warning.
  // Use the real refresh notice and confirmation at a narrow viewport.
  await waitFor(`location.pathname===${JSON.stringify(deletionPath)} && ${feedbackText('the feed was read')} && document.querySelectorAll('.episodes tbody tr').length===2`, 'refreshed deletion confirmation ready');
  const deletionView = await evaluate(`({width:innerWidth,x:scrollX,y:scrollY})`);
  await viewport(375);
  assert(await evaluate(`(() => {const d=document.getElementById('delete-confirmation'),f=document.getElementById('management-feedback');if(!d||!f.children.length||getComputedStyle(f).position!=='sticky')return false;d.open=true;const s=d.querySelector('summary');s.scrollIntoView({block:'start'});const r=s.getBoundingClientRect();return getComputedStyle(f).position==='static'&&r.top>=-1&&r.bottom<=innerHeight+1&&s.contains(document.elementFromPoint(r.left+r.width/2,r.top+r.height/2));})()`), 'destructive confirmation unobscured by completion notice');
  await evaluate(`document.getElementById('delete-confirmation').open=false; true`);
  await viewport(deletionView.width);
  await evaluate(`scrollTo(${deletionView.x},${deletionView.y}); true`);
  // Ordinary numeric path components must not suppress episode titles.
  await waitFor(`location.pathname===${JSON.stringify(deletionPath)} && ${feedbackText('the feed was read')}`, 'refresh completes without navigation');
  await waitFor(`location.pathname===${JSON.stringify(deletionPath)} && (()=>{const rows=[...document.querySelectorAll('.episodes tbody tr')];return rows.length===2 && rows[0].cells[0].textContent.trim()==='Episode 2' && rows[0].cells[1].textContent.trim()==='2 Jan 2026' && rows[0].cells[2].textContent.trim()==='Waiting to download' && rows[1].cells[1].textContent.trim()==='1 Jan 2026'})()`, 'refreshed view contains new pending episode with descriptive title');
  await evaluate(`document.querySelector('#delete-confirmation').open=true; true`);
  assert(!await evaluate(`document.querySelector('form[action$="/delete"]').checkValidity()`), 'deletion lacks explicit confirmation');
  await evaluate(`document.querySelector('#delete-confirm').value='DELETE'; true`);
  await inline('/delete');
  // The server first waits for the catalogue itself.
  await waitFor(`location.pathname===${JSON.stringify(deletionPath)} && ${feedbackText('no answer yet; checking again')}`, 'temporary deletion status failure retains live monitoring', 20);
  await waitFor(`location.pathname===${JSON.stringify(deletionPath)} && ${feedbackText('Being deleted')}`, 'deletion monitoring resumes after contention');
  await waitFor(`location.pathname==='/' && document.querySelector('h1')?.textContent.trim()==='Podcasts' && !document.querySelector('article[data-podcast="'+${JSON.stringify(deletionPath.slice('/podcasts/'.length))}+'"]')`, 'completed direct deletion returns to list');
  await navigate('/add', 'Add podcast');
  await evaluate(`document.querySelector('#url').value='https://inline.invalid/feed?token=synthetic-secret'; true`);
  await inline('/podcasts');
  await waitFor(`location.pathname==='/add' && document.querySelector('#url').value==='' && ${feedbackText('Waiting to start')}`, 'inline subscription submission');
  assert(!await evaluate(`document.body.innerText.includes('synthetic-secret')`), 'private input reflected in feedback');
  await page('DOM.enable');
  const inlineRoot = (await page('DOM.getDocument')).root;
  const inlineFile = (await page('DOM.querySelector', {nodeId:inlineRoot.nodeId, selector:'#opml'})).nodeId;
  assert(inlineFile);
  await page('DOM.setFileInputFiles', {nodeId:inlineFile,files:[opml]});
  await inline('/opml/import');
  await waitFor(`location.pathname==='/add' && document.querySelector('#opml').files.length===0 && ${feedbackText('Waiting to start')}`, 'inline OPML admission');
  await evaluate(`document.querySelector('form[action="/podcasts"] input[name=csrf]').value='wrong'; document.querySelector('#url').value='https://denied.invalid/feed'; true`);
  await inline('/podcasts');
  await waitFor(`location.pathname==='/add' && ${feedbackText('This page was opened too long ago')}`, 'inline protected denial');
  await navigate('/explorer?phase=pending', 'Episodes');
  assert(await evaluate(`document.getElementById('explorer-advanced').open && document.querySelector('select[name=phase]').value==='pending'`), 'applied advanced filter must be visible');
  await navigate('/explorer', 'Episodes');
  assert(await evaluate(`!document.getElementById('explorer-advanced').open`), 'unused advanced filters should remain compact');
  // The preview is a real server-rendered form, not a second acquisition path.
  await navigate(detail + '/filters', 'Preview filters');
  await evaluate(`document.querySelector('#pattern-mode').value='add'; document.querySelector('#preview-pattern').value='synthetic-preview-pattern'; document.querySelector('form[action$="/filters"]').requestSubmit(); true`);
  await waitFor(`document.body.innerText.includes('What would change') && document.body.innerText.includes('Use these filters')`, 'native acquisition preview');
  if (captureDir) { await viewport(1440); await capture('Acquisition filter preview 1440'); }
  assert(!await evaluate(`document.body.innerText.includes('synthetic-preview-pattern')`), 'private proposed pattern reflected');
  await evaluate(`document.querySelector('form[action$="/filters/apply"]').requestSubmit(); true`);
  await waitFor(`location.pathname===${JSON.stringify(detail)} && document.querySelector('#filters')!==null`, 'native filter preview apply');
  // Explorer and inspection use ordinary GET navigation and server-rendered results.
  await navigate('/explorer', 'Episodes');
  await evaluate(`document.querySelector('input[name=q]').value='Synthetic episode'; document.querySelector('form[action="/explorer"]').requestSubmit(); true`);
  await waitFor(`location.pathname==='/explorer' && location.search.includes('q=') && !!document.querySelector('a[href^="${detail}/episode/${episode}"]')`, 'explorer search results');
  if (captureDir) { await viewport(1440); await capture('Archive explorer results 1440'); }
  await evaluate(`document.querySelector('a[href^="${detail}/episode/${episode}"]').click(); true`);
  await waitFor(`location.pathname===${JSON.stringify(detail+'/episode/'+episode)} && document.body.innerText.includes('Extras')`, 'episode inspection');
  if (captureDir) await capture('Episode inspection and associated material 1440');
  await evaluate(`document.querySelector('[data-view-region="episode"]').dataset.beforeVerify='yes'; true`);
  await inline('/verify');
  await waitFor(`location.pathname===${JSON.stringify(detail+'/episode/'+episode)} && ${feedbackText('missing')} && document.querySelector('[data-view-region="episode"]')?.dataset.beforeVerify===undefined && document.querySelector('[data-view-region="episode"]').innerText.includes('File is missing')`, 'completed verification refreshes episode evidence');
  await viewport(375);
  assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1`), 'narrow inspection overflows document');
  await evaluate(`Array.from(document.links).find(a=>a.textContent.includes('Back to the list')).click(); true`);
  await waitFor(`location.pathname==='/explorer' && document.querySelector('input[name=q]').value==='Synthetic episode'`, 'restored explorer filters');
  assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1`), 'narrow explorer overflows document');
  // Every page that shows a state follows it without a reload, also while a
  // link in it has the focus from an earlier click.
  for (const [path, heading] of [['/problems','Problems'],['/explorer','Episodes'],['/storage','Storage'],['/activity','Activity'],[detail,'Example'],[detail+'/episode/'+episode,'Synthetic episode'],[detail+'/leaving','Ready to leave?'],['/bulk','Several podcasts at once']]) {
    await navigate(path, heading);
    await settle();
    await evaluate(`(() => {for (const region of document.querySelectorAll('[data-live], [data-activity-live]')) {region.append('synthetic outdated status'); region.querySelector('a[href]')?.focus();} for (const d of document.querySelectorAll('main details')) d.open=true; document.querySelector('[data-topnav] a[href="/problems"]').append('synthetic outdated count'); return true;})()`);
    await waitFor(`(document.dispatchEvent(new Event('visibilitychange')), !!document.querySelector('[data-live]') && !document.body.innerText.includes('synthetic outdated'))`, `${path} follows without a reload`);
  }
  await navigate('/problems', 'Problems');
  assert(await evaluate(`document.querySelector('[aria-label="Filter by kind"]')!==null && document.documentElement.scrollWidth<=innerWidth+1`), 'narrow problems layout');
  // Press the buttons as a reader does; the script sends the forms.
  const problemButton = action => `document.querySelector('form[action$="/problems"]:has(input[name=action][value=${action}]) button')`;
  assert(await evaluate(`${problemButton('acknowledge')}!==null && document.querySelector('#acknowledged')===null`), 'problem fixture must start open');
  await settle();
  await evaluate(`${problemButton('acknowledge')}.click(); true`);
  await waitFor(`location.pathname==='/problems' && ${feedbackText('saved')} && document.querySelector('#acknowledged')!==null && ${problemButton('undo')}!==null && ${problemButton('acknowledge')}===null`, 'problem acknowledged in place');
  await settle();
  await evaluate(`${problemButton('undo')}.click(); true`);
  await waitFor(`location.pathname==='/problems' && document.querySelector('#acknowledged')===null && ${problemButton('acknowledge')}!==null`, 'acknowledgement undone in place');
  if (captureDir) { await viewport(1440); await capture('Current problems 1440'); await viewport(375); }
  await navigate('/activity', 'Activity');
  assert(await evaluate(`!!document.querySelector('[data-activity-live]') && document.documentElement.scrollWidth<=innerWidth+1`), 'narrow activity layout');
  await waitFor(`document.querySelector('#activity-poll-status').textContent.includes('updates by itself')`, 'read-only activity observation poll');
  for (const scheme of ['dark','light']) {
    await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
    for (const width of [1440,375]) { await viewport(width); await typography(`activity ${scheme} ${width}`); }
  }
  await page('Emulation.setScriptExecutionDisabled',{value:true});
  await navigate('/activity', 'Activity');
  assert(await evaluate(`!!document.querySelector('[data-activity-live]') && !!document.querySelector('a[href="/activity"]')`), 'activity manual reload unavailable');
  await navigate('/storage', 'Storage');
  assert(await evaluate(`!!document.querySelector('[aria-label="Disk space"]') && document.documentElement.scrollWidth<=innerWidth+1`), 'narrow storage layout');
  await evaluate(`document.querySelector('#storage-sort').value='companions'; document.querySelector('form[action="/storage"]').requestSubmit(); true`);
  await waitFor(`location.search.includes('sort=companions') && document.querySelector('#storage-sort').value==='companions'`, 'native storage sorting');
  await page('Emulation.setScriptExecutionDisabled',{value:false});
  for (const scheme of ['dark','light']) {
    await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
    for (const width of [1440,375]) { await viewport(width); await typography(`storage ${scheme} ${width}`); }
  }
  // Private grouping and confirmed bulk pause work without script assistance.
  await page('Emulation.setScriptExecutionDisabled',{value:true});
  await navigate('/labels', 'Labels');
  await evaluate(`document.querySelector('input[name=name]').value='Synthetic group'; document.querySelector('input[name=action][value=create]').form.requestSubmit(); true`);
  await waitFor(`!!document.querySelector('a[href^="/?label="]')`, 'label created');
  const labelID = await evaluate(`new URL(document.querySelector('a[href^="/?label="]').href).searchParams.get('label')`);
  await settle();
  await page('Page.navigate',{url:origin+detail+'/labels'});
  await waitFor(`location.pathname===${JSON.stringify(detail+'/labels')} && !!document.querySelector('input[name=label][type=checkbox]')`, 'label assignments');
  await evaluate(`document.querySelector('input[name=label][type=checkbox]').checked=true; document.querySelector('input[name=action][value=assign]').form.requestSubmit(); true`);
  await waitFor(`!!document.querySelector('input[name=old]') && document.querySelector('input[name=label][type=checkbox]').checked`, 'label assignment saved');
  for (const [path,heading] of [['/','Podcasts'],['/explorer','Episodes'],['/problems','Problems'],['/bulk','Several podcasts at once']]) {
    await settle();
    const next = await page('Page.navigate',{url:origin+path+'?label='+labelID});
    if(next.errorText)throw new Error(`navigation failed: ${next.errorText}`);
    await waitFor(`location.pathname===${JSON.stringify(path)} && document.querySelector('h1')?.textContent.trim()===${JSON.stringify(heading)} && (document.querySelector('select[name=label]')?.value===${JSON.stringify(labelID)} || document.querySelector('nav[aria-label="Filter by label"] a[aria-current=true]')?.href.includes(${JSON.stringify(labelID)}))`, 'label filter '+path);
    assert(await evaluate(`document.documentElement.scrollWidth<=innerWidth+1`), 'narrow label filter overflows '+path);
  }
  await evaluate(`document.querySelector('input[name=target]').checked=true; document.querySelector('input[name=operation][value=add]').form.requestSubmit(); true`);
  await waitFor(`document.body.innerText.includes('Selected (1)')`, 'bulk selection');
  await evaluate(`document.querySelector('select[name=action]').value='pause'; document.querySelector('input[name=operation][value=preview]').form.requestSubmit(); true`);
  await waitFor(`document.body.innerText.includes('Confirm pausing downloads') && document.body.innerText.includes('Ready')`, 'bulk preview');
  await evaluate(`document.querySelector('input[name=operation][value=apply]').form.requestSubmit(); true`);
  await waitFor(`document.body.innerText.includes('Saved') && document.body.innerText.includes('Results for pausing downloads')`, 'bulk pause outcome');
  await page('Emulation.setScriptExecutionDisabled',{value:false});
  // A label filter and the focused menu survive the refresh of the list.
  const card = `document.getElementById('archive-tools-'+${JSON.stringify(detail.slice('/podcasts/'.length))})`;
  const labelled = `document.querySelector('nav[aria-label="Filter by label"] a[aria-current=true]')?.href.includes(${JSON.stringify(labelID)})`;
  await navigate('/', 'Podcasts');
  await evaluate(`document.querySelector('nav[aria-label="Filter by label"] a[href*="'+${JSON.stringify(labelID)}+'"]').click(); true`);
  await waitFor(`document.readyState==='complete' && location.search.includes('label='+${JSON.stringify(labelID)}) && ${labelled}`, 'label filter applied');
  await evaluate(`(() => {${card}.open=true;document.querySelector('[data-view-region="home"]').dataset.beforeVerify='yes';return true;})()`);
  await inline(detail+'/verify');
  await waitFor(`location.pathname==='/' && location.search.includes('label='+${JSON.stringify(labelID)}) && ${feedbackText('missing')} && document.querySelector('[data-view-region="home"]')?.dataset.beforeVerify===undefined && ${labelled} && !${card}.open && document.activeElement===${card}.querySelector('summary')`, 'label filter and menu focus survive home refresh');
  // Menus close with Escape and hand the focus back.
  await evaluate(`${card}.open=true; ${card}.querySelector('.menu-panel button').focus(); true`);
  await page('Input.dispatchKeyEvent',{type:'keyDown',key:'Escape',code:'Escape',windowsVirtualKeyCode:27});
  await page('Input.dispatchKeyEvent',{type:'keyUp',key:'Escape',code:'Escape',windowsVirtualKeyCode:27});
  assert(await evaluate(`!${card}.open && document.activeElement===${card}.querySelector('summary')`), 'Escape must close the menu and restore the focus');
  assert(await evaluate(`[...document.querySelectorAll('time[datetime*="T"]')].every(t=>/ UTC$/.test(t.title) && !t.textContent.includes('UTC'))`), 'times are not shown in the reader\'s zone with a UTC tooltip');
  await navigate('/bulk', 'Several podcasts at once');
  for (const scheme of ['dark','light']) {
    await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
    for (const width of [1440,375]) { await viewport(width); await typography(`bulk ${scheme} ${width}`); }
    await navigate('/labels', 'Labels');
    for (const width of [1440,375]) { await viewport(width); await typography(`labels ${scheme} ${width}`); }
    await navigate('/bulk', 'Several podcasts at once');
  }
  // The ordinary native navigation must traverse the complete history in
  // both directions, including a date tie and undated records across pages.
  assert.match(provider, /^\/podcasts\/p-[a-f0-9]{32}$/);
  await page('Emulation.setScriptExecutionDisabled',{value:true});
  await navigate(provider, 'Pagination example');
  const pageIDs = () => evaluate(`[...document.querySelectorAll('.episodes tbody tr td:first-child a')].map(a=>a.getAttribute('href'))`);
  async function episodePage(count, links, label) {
    const expected = (label==='latest'?'Newest ':'')+count+' of 205';
    const state = await evaluate(`(() => {const navs=[...document.querySelectorAll('.episode-pagination')];return {navs:navs.map(n=>({label:n.querySelector('span').textContent.trim(),links:[...n.querySelectorAll('a')].map(a=>a.textContent.trim())})),rows:document.querySelectorAll('.episodes tbody tr').length};})()`);
    assert.equal(state.rows,count,label+' row count');
    assert.equal(state.navs.length,1,label+' navigation count');
    for (const n of state.navs) {assert.equal(n.label,expected);assert.deepEqual(n.links,links);}
    for (const scheme of ['dark','light']) {
      await page('Emulation.setEmulatedMedia',{features:[{name:'prefers-color-scheme',value:scheme}]});
      for (const width of [1440,375]) {
        await viewport(width);
        assert(await evaluate(`(() => {const nav=document.querySelector('.episode-pagination');return document.documentElement.scrollWidth<=innerWidth+1&&[...nav.children].every(e=>{const r=e.getBoundingClientRect();return r.width>0&&r.left>=0&&r.right<=innerWidth+1;});})()`), label+' pagination overflows at '+width);
        await capture(`Episode pagination ${label} ${scheme} ${width}`);
      }
    }
    return pageIDs();
  }
  async function turnEpisodePage(label, count) {
    const target = await evaluate(`(() => {const a=[...document.querySelector('.episode-pagination').querySelectorAll('a')].find(a=>a.textContent.trim()===${JSON.stringify(label)});return a&&new URL(a.href).pathname;})()`);
    assert(target,label+' link missing');
    await settle();
    await evaluate(`([...document.querySelector('.episode-pagination').querySelectorAll('a')].find(a=>a.textContent.trim()===${JSON.stringify(label)})).click(); true`);
    await waitFor(`location.pathname===${JSON.stringify(target)} && location.hash==='#episodes' && document.readyState==='complete' && document.querySelectorAll('.episodes tbody tr').length===${count}`, label+' episode page');
  }
  const latest = await episodePage(100,['Older episodes'],'latest');
  await turnEpisodePage('Older episodes',100);
  const middle = await episodePage(100,['Newest episodes','Older episodes'],'middle');
  await turnEpisodePage('Older episodes',5);
  const oldest = await episodePage(5,['Newest episodes','Newer episodes'],'oldest');
  assert.equal(new Set([...latest,...middle,...oldest]).size,205,'episode history overlaps or is incomplete');
  await turnEpisodePage('Newer episodes',100);
  assert.deepEqual(await pageIDs(),middle,'reverse middle page differs');
  await turnEpisodePage('Newest episodes',100);
  assert.deepEqual(await pageIDs(),latest,'reverse latest page differs');
  await turnEpisodePage('Older episodes',100);
  await turnEpisodePage('Older episodes',5);
  await turnEpisodePage('Newest episodes',100);
  assert.deepEqual(await pageIDs(),latest,'latest link differs');
  console.log('Real browser: all episode pages, exact row counts, reverse navigation, latest link and responsive no-script pagination passed.');
  await viewport(1440);
  console.log('Real browser: native fallback plus in-place pause, settings, verification, cancellation, subscription and import, with preserved drafts and authentication denials.');
  console.log('Real browser: responsive typography, native RSS and OPML forms, authenticated download, and session/origin/CSRF denials passed.');
  }
  }
} catch (err) {
  console.error(`Browser diagnostic: exited=${exited}, status=${exitCode ?? 'running'}, stderrBytes=${stderrBytes}, commands=${sequence}, export download=${exportDownloadState}, recent HTTP statuses=${responseStatuses.join(',')}`);
  throw err;
} finally {
  // Terminate the isolated process group (including wrapper children), and
  // bound cleanup even when a browser command or startup has failed.
  socket?.close();
  killGroup('SIGTERM');
  for (let i=0; !exited && i<20; i++) await delay(100);
  if (!exited) killGroup('SIGKILL');
}
