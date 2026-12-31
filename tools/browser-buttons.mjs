// Presses every button of the interface with the mouse, as a reader does, in an
// archive that pkg/podcairn/browser_buttons_test.go prepares. That test names
// the buttons after their template and fails for one that is missing here.
import assert from 'node:assert/strict';
import {setTimeout as delay} from 'node:timers/promises';

export async function pressEveryButton({origin, opml, places, page, send, evaluate, waitFor, listeners}) {
  // The server admits 32 requests at once and 8 a second. Stay below that.
  let allowance = 32, counted = Date.now();
  const allow = () => {
    const now = Date.now();
    allowance = Math.min(32, allowance + (now - counted) * 8 / 1000);
    counted = now;
    return allowance;
  };
  // Covers would use up most of that and are no buttons.
  await page('Network.setBlockedURLs', {urls: ['*/cover.jpg*']});
  const requests = new Map();
  listeners.set('Network.requestWillBeSent', event => {
    const url = new URL(event.request.url);
    if (url.origin !== origin || url.pathname.endsWith('/cover.jpg')) return;
    allow(); allowance--;
    // A redirect keeps the ID; the first address is the one of the form.
    if (!requests.has(event.requestId)) requests.set(event.requestId, {method: event.request.method, path: url.pathname, status: 0});
  });
  const received = listeners.get('Network.responseReceived');
  listeners.set('Network.responseReceived', event => {
    received(event);
    const request = requests.get(event.requestId);
    if (request) request.status = event.response.status;
  });
  const downloading = listeners.get('Browser.downloadWillBegin');
  listeners.set('Browser.downloadWillBegin', event => {
    downloading(event);
    const path = new URL(event.url).pathname;
    for (const request of requests.values()) if (request.path === path) request.status ||= 200;
  });
  const calm = async () => { while (allow() < 14) await delay(50); };
  const loaded = `document.readyState==='complete' && document.querySelector('h1')!==null`;
  // The page as last opened by its address. After a press it can be an answer
  // that has none.
  let opened;
  const open = async path => {
    await calm();
    opened = path;
    const result = await page('Page.navigate', {url: origin + path});
    assert(!result.errorText, `navigation failed: ${path}`);
    await waitFor(`location.pathname===${JSON.stringify(path.split(/[?#]/)[0])} && ${loaded}`, path);
  };
  const event = path => evaluate(`fetch(${JSON.stringify('/test/' + path)}).then(r=>{document.documentElement.dataset.testEvent=r.status}); true`)
    .then(() => waitFor(`document.documentElement.dataset.testEvent==='200'`, path))
    .then(() => evaluate(`delete document.documentElement.dataset.testEvent`));
  const button = (name, within) => `[...document.querySelectorAll('[data-test-button]')].find(b => b.dataset.testButton===${JSON.stringify(name)} && !b.hidden && (${JSON.stringify(within || '')}==='' || b.closest(${JSON.stringify(within || 'html')})))`;
  // Work of the archive decides when some buttons and links appear, so the page
  // is opened anew until one does.
  const appears = async (found, name) => {
    for (let i = 0; i < 40; i++) {
      const value = await evaluate(found);
      if (value) return value;
      await delay(500);
      if (opened) await open(opened);
    }
    throw new Error(`never shown: ${name}; the page says: ${await evaluate(`document.querySelector('main').innerText.replace(/\\s+/g, ' ').slice(0, 1500)`)}`);
  };

  // within limits the search to one part of the page; set fills in fields by
  // their name. Boxes that the form requires are ticked like a reader would.
  // busy allows as many answers that ask to try again while the archive works.
  async function press(name, {within, set = {}, busy = 0} = {}) {
    await calm();
    await appears(`!!${button(name, within)}`, name);
    const shown = opened;
    const form = await evaluate(`(() => {
      const button = ${button(name, within)};
      for (let e = button.closest('details'); e; e = e.parentElement.closest('details')) e.open = true;
      const form = button.form, set = ${JSON.stringify(set)};
      if (!form) return {copy: true};
      for (const [name, value] of Object.entries(set)) {
        const fields = [...form.elements].filter(e => e.name === name);
        const field = fields.length > 1 ? fields.find(e => e.value === value) : fields[0];
        if (!field) return {missing: name};
        if (field.type === 'checkbox' || field.type === 'radio') { if (!field.checked) field.click(); continue; }
        field.value = value;
        if (field.value !== value) return {missing: name + '=' + value};
        for (const type of ['input', 'change']) field.dispatchEvent(new Event(type, {bubbles: true}));
      }
      for (const box of form.querySelectorAll('input[type=checkbox][required]')) if (!box.checked) box.click();
      const invalid = [...form.elements].find(e => !e.checkValidity());
      if (invalid) return {missing: 'valid ' + invalid.name};
      return {method: form.getAttribute('method')?.toUpperCase() || 'GET', path: new URL(button.getAttribute('formaction') || form.getAttribute('action'), location.href).pathname};
    })()`);
    assert(!form.missing, `${name}: no field ${form.missing}`);
    const place = `(() => {
      const button = ${button(name, within)};
      button.scrollIntoView({block: 'center', behavior: 'instant'});
      const r = button.getBoundingClientRect(), x = r.left + r.width / 2, y = r.top + r.height / 2;
      return !button.disabled && r.width > 0 && button.contains(document.elementFromPoint(x, y)) ? {x, y} : null;
    })()`;
    await waitFor(`${place}!==null`, `${name}: visible and not covered`);
    const {x, y} = await evaluate(place);
    const before = new Set(requests.keys());
    if (!form.copy) opened = undefined;
    for (const type of ['mousePressed', 'mouseReleased']) await page('Input.dispatchMouseEvent', {type, x, y, button: 'left', clickCount: 1});
    if (form.copy) {
      await waitFor(`document.body.innerText.includes('Copied.')`, `${name}: copied`);
      console.log(`pressed ${name}`);
      return;
    }
    const sent = () => [...requests].filter(([id, r]) => !before.has(id) && r.method === form.method && r.path === form.path).map(([, r]) => r);
    for (let i = 0; i < 100 && !sent().some(r => r.status); i++) await delay(100);
    assert(sent().length, `${name}: nothing was sent`);
    if (sent()[0].status === 409 && busy > 0) {
      await delay(1000);
      await open(shown);
      return press(name, {within, set, busy: busy - 1});
    }
    assert(sent()[0].status >= 200 && sent()[0].status < 400, `${name}: answered with ${sent()[0].status}`);
    await delay(150);
    await waitFor(loaded, `${name}: page after it`);
    console.log(`pressed ${name}`);
  }
  const links = selector => evaluate(`[...document.querySelectorAll(${JSON.stringify(selector)})].map(a => a.getAttribute('href'))`);
  const link = async (selector, path) => {
    if (path) await open(path);
    return appears(`document.querySelector(${JSON.stringify(selector)})?.getAttribute('href')`, selector);
  };
  await send('Browser.grantPermissions', {origin, permissions: ['clipboardReadWrite', 'clipboardSanitizedWrite']});
  const at = name => places[name];
  const card = name => `article:has(a[href="${at(name)}"])`;

  // The list of podcasts and the menu.
  await open('/');
  await press('layout theme: Apply', {set: {theme: 'dark'}});
  await open('/');
  await press('layout export: Export subscriptions (OPML)', {busy: 5});
  await open('/');
  await press('home refresh: Look for new episodes', {within: card('calm')});
  await open('/');
  await press('home verify: Verify files', {within: card('calm')});
  await open('/');
  await press('home resume|pause: Resume|Pause', {within: card('slow')});
  await open('/');
  await press('home stop: Stop now', {within: card('slow')});
  await open('/');
  await press('home unsubscribe: Unsubscribe, keep files', {within: card('empty')});
  await open('/');
  await press('home resubscribe: Subscribe again', {within: card('empty')});

  // One podcast and its settings.
  await open(at('slow'));
  await press('podcast resume|pause: Resume|Pause');
  await open(at('slow'));
  await press('podcast stop: Stop now');
  await open(at('calm'));
  await press('podcast refresh: Look for new episodes');
  await open(at('calm'));
  await press('podcast verify: Verify files');
  for (const [name, set] of [
    ['podcast feed-login: Replace login|Save login', {feed_username: 'reader', feed_password: 'synthetic'}],
    ['podcast feed-login: Remove login'],
    ['podcast poll-interval: Save', {poll_minutes: '180'}],
    ['podcast plain-http: Allow unencrypted fallback'],
    ['podcast plain-http: Use HTTPS only'],
    ['podcast download-after: Save', {date: '2025-11-02'}],
    ['podcast download-after: Clear'],
    ['podcast skip: Add', {pattern: 'trailer'}],
    ['podcast delete: Remove'],
  ]) {
    await open(at('long'));
    await press(name, {set});
  }
  await open(at('formats'));
  await press('podcast audio-format: Save');
  await open(at('versions'));
  await press('podcast other-versions: Archive other versions too');
  await open(at('versions'));
  await press('podcast other-versions: Stop archiving other versions');
  await open(at('empty'));
  await press('podcast unsubscribe: Unsubscribe, keep files');
  await open(at('empty'));
  await press('podcast resubscribe: Subscribe again');
  await open(at('unused'));
  await press('podcast unsubscribe: Unsubscribe, keep files');
  await open(at('unused'));
  await press('podcast remove-empty: Remove subscription');
  await open(at('deleted'));
  await press('podcast delete: Permanently delete podcast and files', {set: {confirm: 'DELETE'}});

  // Audio that the publisher changed.
  await open(at('changed'));
  const [first, second, third] = await links('#choices a[href$="#other-audio"]');
  const choice = () => evaluate(`document.querySelector('#choices input[name=episode]').value`);
  await open(first.split('#')[0]);
  await press('episode audio-changes: Keep new version');
  await open(second.split('#')[0]);
  await press('episode audio-changes: Keep only the original');
  await open(third.split('#')[0]);
  await press('episode verify: Verify file');
  await open(at('changed'));
  await press('podcast audio-changes: Keep the new versions too', {set: {episode: await choice()}});
  await open(at('changed'));
  await press('podcast audio-changes: Keep only the originals', {set: {episode: await choice()}});
  await open(at('changed'));
  await press('podcast audio-changes: Keep only the originals of all');
  await open(first.split('#')[0]);
  await press('episode remove: Remove this version');

  // Problems, repairs and held episodes.
  // The podcasts are listed in no fixed order, so each press names its own.
  const problem = name => `section.issue:has(h3 a[href="${at(name)}"])`;
  await open('/problems');
  await press('problems verify: Verify files', {within: problem('backup')});
  await open('/problems');
  await press('problems problems: Acknowledge', {within: problem('backup')});
  await open('/problems');
  await press('problems problems: Undo (2)', {within: problem('backup')});
  // A recording that is still missing moves to what is only noted.
  await open('/problems');
  await press('problems problems: Try again', {within: problem('gone')});
  await open('/problems');
  await press('problems problems: Undo', {within: `section[aria-labelledby="not-available"] li:has(a[href="${at('gone')}"])`});
  await open('/problems');
  await press('problems refresh: Try now', {within: problem('ended')});
  await open('/problems');
  await press('problems pause: Pause', {within: problem('ended')});
  await open(`/problems?archive=${at('stalled').split('/').pop()}&issue=incomplete`);
  await press('problem_detail verify: Verify files');
  await open('/activity');
  await press('activity refresh: Look for new episodes');
  await open(at('renumbered') + '/leaving');
  await press('leaving leaving: Check now|Check again');
  await open(at('renumbered') + '/leaving');
  await press('leaving verify: Verify files');

  const finished = `['complete','failed','cancelled'].includes(document.querySelector('[data-repair-result]')?.dataset.state)`;
  const repair = async (name, set, plan = 'repair plan: Continue') => {
    await open(name === 'defective' ? await link('main a[href*="/episode/"]', at(name)) : at(name));
    await open((await link('main a[href*="/repair/"]')).split('#')[0]);
    await press(plan, {set});
    await waitFor(finished, `${name}: examined`, 15);
    await press('repair preview: Prepare the replacement');
  };
  await repair('stalled', {mode: 'missing-exact', source: 'upstream'});
  await press('repair cancel: Stop');
  await repair('backup', {mode: 'damaged-exact', source: 'backup'});
  await waitFor(finished, 'replacement from the backup', 15);
  await press('repair cancel: Cancel');
  await repair('publisher', {mode: 'missing-exact', source: 'upstream'});
  await waitFor(finished, 'replacement from the publisher', 15);
  await press('repair confirm: Replace the file|Put the file back');
  await waitFor(`document.querySelector('[data-repair-result]')?.innerText.includes('The file is back')`, 'file put back', 15);
  await repair('defective', {}, 'repair plan: Look for a healthy version');
  await waitFor(finished, 'healthy version', 15);
  await press('repair confirm: Replace the file|Put the file back');
  await waitFor(`document.querySelector('[data-repair-result]')?.innerText.includes('replaced')`, 'file replaced', 15);
  await open(await link('main a[href*="/requalify/"]', at('held')));
  await event('heal');
  await press('requalify : Try again');

  // A feed that numbers its episodes anew, and one that moves.
  const compare = async () => { await open(at('renumbered')); await press('podcast reconciliation: Compare feed and archive'); };
  await compare();
  await press('reconciliation reconciliation: Cancel');
  await compare();
  await press('reconciliation reconciliation: Download');
  await compare();
  await press('reconciliation reconciliation: Download as new episodes');
  await open(at('moving'));
  await press('podcast reconciliation: Preview the suggested address');
  await press('reconciliation reconciliation: Use the new address and the matches|Use the matches');
  await open(at('calm'));
  await press('podcast source: Continue', {set: {url: 'https://media.invalid/feed/calm?from=browser'}});

  // Filters, labels and lists.
  await open(at('long') + '/filters');
  await press('filter_preview filters: Preview', {set: {date_mode: 'set', date: '2026-06-01'}});
  await press('filter_preview filters: More episodes');
  await press('filter_preview apply: Use these filters');
  await open('/labels');
  await press('labels labels: Create label', {set: {name: 'Alpha'}});
  await open(at('calm') + '/labels');
  await evaluate(`document.querySelector('main input[type=checkbox]').click()`);
  await press('labels labels: Save labels');
  await open('/labels');
  await press('labels labels: Rename', {set: {name: 'Beta'}});
  await press('labels labels: Remove label');
  await open('/explorer');
  await press('explorer explorer: Search and filter', {set: {q: 'Part'}});
  await open('/storage');
  await press('storage storage: Sort');

  // Private RSS.
  const rss = at('calm') + '/distribution';
  await open('/settings/distribution');
  await press('distribution : Turn on');
  await open(rss);
  await press('distribution : Turn on for this podcast');
  await press('distribution: Copy feed address');
  await press('distribution : Create login', {set: {credential_type: 'basic', label: 'Phone'}});
  await press('distribution: Copy username');
  await press('distribution: Copy password');
  await open(rss);
  await press('distribution : Create login', {set: {credential_type: 'url', label: 'Tablet'}});
  await press('distribution: Copy private address');
  await event('restored');
  for (const action of ['Approve…', 'Replace…', 'Revoke…']) {
    await open(rss);
    await press(`distribution : ${action}`);
    await press('distribution : Replace now|Revoke now|Approve now|Turn off now');
  }
  await open('/settings/distribution');
  await press('distribution opml: Export addresses (OPML)');
  await open(rss);
  await press('distribution : Turn off for this podcast…');

  // Several podcasts at once.
  await open('/bulk');
  await press('bulk bulk: Filter');
  await press('bulk bulk: Add all podcasts of this filter');
  await press('bulk bulk: Clear selection');
  const some = async () => {
    await evaluate(`(() => { const box=${button('bulk bulk: Add checked podcasts')}.form.querySelector('input[type=checkbox]:not(:disabled)'); if (!box.checked) box.click(); })()`);
    await press('bulk bulk: Add checked podcasts');
  };
  await some();
  await press('bulk bulk: Preview', {set: {action: 'verify'}});
  await press('bulk bulk: Confirm and show the new logins|approval|');
  await open('/bulk');
  await some();
  await press('bulk bulk: Preview (2)', {set: {credential_type: 'basic'}});
  await press('bulk bulk: Confirm and show the new logins|approval|');
  for (const part of ['feed address', 'username', 'password']) await press(`bulk: Copy ${part}`);
  await open('/bulk');
  await some();
  await press('bulk bulk: Preview (2)', {set: {credential_type: 'url'}});
  await press('bulk bulk: Confirm and show the new logins|approval|');
  await press('bulk: Copy private address');
  await open('/bulk');
  await some();
  await evaluate(`${button('bulk bulk: Remove checked podcasts')}.form.querySelector('input[type=checkbox]').click()`);
  await press('bulk bulk: Remove checked podcasts');
  await open('/settings/distribution');
  await press('distribution : Turn off for all…');

  // Settings.
  await open('/settings');
  await press('settings : Save changes', {set: {'change.POLL_INTERVAL': 'save', 'value.POLL_INTERVAL': '3h'}});
  await open('/settings/storage');
  await press('settings : Save', {set: {keep: 'all'}});
  await open('/settings/resources');
  await press('settings resources: Preview', {set: {preset: 'constrained'}});
  await press('settings resources: Save profile');
  await open('/settings/backups');
  await press('backup backups: Save schedule');
  await open('/settings/backups');
  await press('backup backup: Backup now');
  await waitFor(`!document.body.innerText.includes('never')`, 'first backup');
  await event('backup-running');
  await open('/settings/backups');
  await press('backup backup: Cancel backup');
  await event('rules-restored');
  await open('/settings/network');
  await press('network network: Approve restored rules', {set: {'acknowledge-broad': 'yes'}});
  await press('network network: Save rule', {set: {ports: '8443'}});
  await press('network network: Remove rule');
  await press('network network: Add rule', {set: {cidr: '10.0.0.1', hostname: 'media.example'}});
  await open('/settings/notifications');
  await press('notifications notifications: Save settings', {set: {endpoint: 'https://notify.example/message', credential: 'replace', token: 'synthetic', enabled: 'yes'}});
  await press('notifications notifications: Send test notification');

  // New podcasts.
  await open('/add');
  await press('add search: Search', {set: {query: 'stories'}});
  await press('add preview: Preview');
  await press('add confirm: Subscribe');
  await open('/add');
  await press('add podcasts: Preview first', {set: {url: 'https://media.invalid/feed/previewed'}});
  await open('/add');
  await press('add podcasts: Add podcast', {set: {url: 'https://media.invalid/feed/added'}});
  await open('/add');
  const {root} = await page('DOM.getDocument');
  const {nodeId} = await page('DOM.querySelector', {nodeId: root.nodeId, selector: 'form[action="/opml/import"] input[type=file]'});
  await page('DOM.setFileInputFiles', {files: [opml], nodeId});
  await press('add import: Import');

  // The pages that show running work without the page script. A feed that never
  // answers keeps the verification waiting.
  await event('silent');
  await open(at('hangs'));
  await press('podcast refresh: Look for new episodes');
  await page('Emulation.setScriptExecutionDisabled', {value: true});
  for (const name of ['accepted cancel: Cancel verification', 'job cancel: Cancel verification']) {
    await open(at('held'));
    await press('podcast verify: Verify files');
    if (name.startsWith('job')) await open(await link('main a[href^="/jobs/"]'));
    await press(name);
  }
  await page('Emulation.setScriptExecutionDisabled', {value: false});
}
