/* Progressive enhancement of authenticated management forms. All authority,
 * admission, confirmations and integrity decisions remain on the server. */
(() => {
  'use strict';
  // The server writes every time in UTC. Show it in the reader's zone, and
  // keep the UTC form as the tooltip. The page is English in every locale.
  const clock = new Intl.DateTimeFormat('en-GB', {hour: '2-digit', minute: '2-digit'});
  const day = new Intl.DateTimeFormat('en-GB', {day: 'numeric', month: 'short', year: 'numeric'});
  function timeText(at) {
    const now = new Date(), minutes = Math.round((now - at) / 60000), size = Math.abs(minutes);
    if (size < 1) return 'just now';
    if (size < 60) {
      const text = size === 1 ? '1 minute' : `${size} minutes`;
      return minutes > 0 ? `${text} ago` : `in ${text}`;
    }
    const dayOf = d => Date.UTC(d.getFullYear(), d.getMonth(), d.getDate()) / 86400000;
    const name = {'-1': 'yesterday', 0: 'today', 1: 'tomorrow'}[dayOf(at) - dayOf(now)] || day.format(at);
    return `${name} at ${clock.format(at)}`;
  }
  function localTimes() {
    for (const node of document.querySelectorAll('time[datetime*="T"]')) {
      const at = new Date(node.dateTime);
      if (Number.isNaN(at.getTime())) continue;
      if (!node.title) node.title = node.textContent;
      const text = timeText(at);
      if (node.textContent !== text) node.textContent = text;
    }
  }
  localTimes();
  setInterval(() => { if (!document.hidden) localTimes(); }, 60000);
  // Menus are native disclosures. They also close like other menus do.
  const closeMenus = except => {
    for (const menu of document.querySelectorAll('.menu[open]')) if (menu !== except) menu.open = false;
  };
  document.addEventListener('click', event => closeMenus(event.target.closest?.('.menu')));
  document.addEventListener('keydown', event => {
    const menu = event.key === 'Escape' && document.querySelector('.menu[open]');
    if (!menu) return;
    if (menu.contains(document.activeElement)) menu.querySelector('summary').focus();
    menu.open = false;
  });
  // A link to a folded section opens it.
  const openTarget = () => {
    const target = location.hash.length > 1 && document.getElementById(location.hash.slice(1));
    if (target instanceof HTMLDetailsElement && !target.open) { target.open = true; target.scrollIntoView(); }
  };
  addEventListener('hashchange', openTarget);
  openTarget();
  const feedback = document.getElementById('management-feedback');
  if (!feedback || !window.fetch || !window.AbortController) return;
  const maxJobs = 200, maxFollowMs = 24 * 60 * 60 * 1000;
  const jobs = new Map();
  let submitting = false, polling = false, timer = 0, refreshNeeded = false, keepEntries = false, revision = 0;
  const pagePath = location.pathname;
  const pageView = pagePath + location.search;
  const idPattern = /^[a-f0-9]{32}$/;
  const active = state => state === 'queued' || state === 'running' || state.startsWith('Being deleted');
  const good = state => state === 'complete' || state === 'verified';
  function element(tag, text) {
    const node = document.createElement(tag);
    if (text !== undefined) node.textContent = text;
    return node;
  }
  function notice(message, warning = false) {
    // Only completed notifications may be displaced by newer ones.
    const completed = [...feedback.children].filter(n => n.dataset.finished === 'yes');
    if (completed.length >= maxJobs) completed[0].remove();
    const row = element('div');
    row.className = 'management-notice';
    if (warning) row.dataset.warning = 'yes';
    const text = element('span', message);
    const actions = element('div'); actions.className = 'management-notice-actions';
    row.append(text, actions); feedback.append(row);
    return {row, text, actions};
  }
  function button(text, fn) {
    const b = element('button', text); b.type = 'button'; b.dataset.variant = 'secondary';
    b.addEventListener('click', fn); return b;
  }
  function finishNote(note, message, warning, keep = false) {
    note.text.textContent = message;
    note.row.dataset.finished = 'yes';
    if (warning) note.row.dataset.warning = 'yes';
    note.actions.append(button('Dismiss', () => note.row.remove()));
    if (!warning && !keep) setTimeout(() => note.row.remove(), 8000);
  }
  function link(label, path) {
    const a = element('a', label); a.href = path; return a;
  }
  async function send(path, options = {}, view = false) {
    const url = new URL(path, location.origin);
    if (url.origin !== location.origin || url.hash || url.username || url.password) throw Error('This address is not part of PodCairn.');
    if (view) {
      // Only refresh the exact currently displayed read-only management URL.
      // The server independently validates its route and query vocabulary.
      if (options.method || options.headers?.Accept !== 'text/html' || url.pathname !== location.pathname || url.search !== location.search || url.search.length > 8193) throw Error('This page can’t be refreshed. Reload it.');
    } else if (url.search) throw Error('This address is not part of PodCairn.');
    const controller = new AbortController();
    // The server gives every answer up after 22 seconds. Giving up earlier here
    // would report a change as not confirmed that only had to wait.
    const deadline = setTimeout(() => controller.abort(), 25000);
    try {
      const response = await fetch(url.pathname + (view ? url.search : ''), {
        credentials: 'same-origin', cache: 'no-store', redirect: 'error',
        signal: controller.signal, ...options,
      });
      if (!response.ok) {
        // Error responses from the management handlers are bounded, fixed
        // diagnostic messages. Never insert response HTML into a notification.
        const contentType = response.headers.get('Content-Type') || '';
        const message = contentType.startsWith('text/plain') ? (await response.text()).trim().slice(0, 300) : '';
        throw Object.assign(Error(message || `PodCairn refused this (HTTP ${response.status}).`), {status: response.status});
      }
      // A form was accepted and leads to a page. Never the answer to a refresh.
      if (response.redirected) return {state: 'moved', to: new URL(response.url)};
      const type = response.headers.get('Content-Type') || '';
      if (options.headers?.Accept === 'application/json') {
        if (!type.startsWith('application/json')) throw Error('The answer could not be read. Reload the page before you try again.');
        return await response.json();
      }
      if (!type.startsWith('text/html')) throw Error('The page could not be read. Reload it.');
      return new DOMParser().parseFromString(await response.text(), 'text/html');
    } finally { clearTimeout(deadline); }
  }
  const json = {Accept: 'application/json'};
  const html = {Accept: 'text/html'};
  const requestRefresh = () => { refreshNeeded = true; schedule(); };
  // An entry differs from what the server sent. This also finds entries that a
  // browser restored on its own, and ends when the entry is undone.
  function edited(field) {
    if (field.type === 'checkbox' || field.type === 'radio') return field.checked !== field.defaultChecked;
    if (field.type === 'file') return field.files.length > 0;
    if (field.tagName === 'SELECT') return field.selectedIndex !== Math.max(0, [...field.options].findIndex(o => o.defaultSelected));
    return field.type !== 'hidden' && (field.value !== field.defaultValue || field.validity.badInput);
  }
  const hasDraft = region => [...region.querySelectorAll('input, select, textarea')].some(edited);
  // A section with unsent entries stays as it is, and says so once the server
  // has something newer.
  function paused(region, on) {
    const note = region.querySelector('[data-live-paused]');
    if (!on) note?.remove();
    else if (!note) {
      const p = element('p', 'This section has changed in the meantime. It is not updated while it holds something you have not sent. Send or undo your entry to see the current state.');
      p.className = 'observation-note'; p.dataset.livePaused = 'yes'; p.setAttribute('role', 'status');
      region.prepend(p);
    }
  }
  // Entries that agree to something belong to the state they were made for.
  const consent = field => ['confirm', 'acknowledge', 'acknowledge-broad', 'review'].includes(field.name);
  const formKey = form => [form.getAttribute('action'), ...['action', 'rule', 'id', 'episode'].map(name => form.querySelector(`input[type=hidden][name="${name}"]`)?.value)].join('\n');
  // Take entries that were not sent over into the new state of their section.
  // They never leave the browser for this. Returns how many no longer fit.
  function carryEntries(old, next) {
    const forms = root => {
      const seen = new Map();
      return [...root.querySelectorAll('form')].map(form => {
        const key = formKey(form), count = (seen.get(key) || 0) + 1;
        seen.set(key, count);
        return {form, key: `${key}\n${count}`};
      });
    };
    const fields = form => [...form.elements].filter(f => f.matches('input:not([type=hidden]), select, textarea'));
    const targets = forms(next);
    let lost = 0;
    for (const {form, key} of forms(old)) {
      const target = targets.find(t => t.key === key)?.form;
      for (const from of fields(form).filter(field => edited(field) && !consent(field))) {
        const toggle = from.type === 'checkbox' || from.type === 'radio';
        const same = field => field.name === from.name && field.type === from.type && (!toggle || field.value === from.value);
        const to = target && fields(target).filter(same)[fields(form).filter(same).indexOf(from)];
        if (!to || to.disabled || to.tagName === 'SELECT' && ![...to.options].some(o => o.value === from.value)) { lost++; continue; }
        if (toggle) to.checked = from.checked;
        else if (from.type === 'file') to.files = from.files;
        else to.value = from.value;
        for (let d = to.closest('details'); d; d = d.parentElement.closest('details')) d.open = true;
      }
    }
    return lost;
  }
  function replaceRegion(old, next, keep = false) {
    const open = new Set([...old.querySelectorAll('details[open][id]')].map(d => d.id));
    for (const d of next.querySelectorAll('details[id]')) d.open = open.has(d.id);
    // Restore focus to a stable id or the same action/episode control.
    const focus = old.contains(document.activeElement) ? document.activeElement : null;
    const focusID = focus?.id, menuID = focus?.tagName === 'SUMMARY' && focus.parentElement.id;
    const form = focus?.closest('form');
    const key = form && formKey(form);
    const name = focus?.getAttribute('name'), value = focus?.getAttribute('value'), href = focus?.getAttribute('href');
    const position = href === undefined || href === null ? 0 : [...old.querySelectorAll('a')].filter(a => a.getAttribute('href') === href).indexOf(focus);
    const replacement = document.importNode(next, true);
    const lost = keep ? carryEntries(old, replacement) : 0;
    // Keep loaded pictures, so that an unchanged cover does not flicker.
    const pictures = [...old.querySelectorAll('img')];
    for (const image of replacement.querySelectorAll('img')) {
      const same = pictures.findIndex(p => p.getAttribute('src') === image.getAttribute('src') && p.className === image.className);
      if (same >= 0) image.replaceWith(pictures.splice(same, 1)[0]);
    }
    old.replaceWith(replacement);
    localTimes();
    let target = focusID ? document.getElementById(focusID) : menuID ? document.getElementById(menuID)?.querySelector('summary') : null;
    if (!target && form) {
      const corresponding = [...replacement.querySelectorAll('form')].find(f => formKey(f) === key);
      target = corresponding && [...corresponding.elements].find(e => e.tagName === focus.tagName && e.getAttribute('name') === name && e.getAttribute('value') === value);
    } else if (!target && href !== undefined && href !== null) {
      // Several links can lead to the same page, for example a picture and a title.
      const same = root => [...root.querySelectorAll('a')].filter(a => a.getAttribute('href') === href);
      target = same(replacement)[position] || same(replacement)[0];
    }
    target?.focus({preventScroll: true});
    return lost;
  }
  // Refresh server-rendered regions, not the document. Never discard an
  // unsubmitted form or silently update its generation/confirmation fields:
  // its section waits. Only after an action of the reader on this page are the
  // other entries taken over into the new state, which is then on display, and
  // have to be confirmed again.
  async function refreshView() {
    if (!refreshNeeded || submitting) return;
    const keep = keepEntries;
    refreshNeeded = keepEntries = false;
    const regions = [...document.querySelectorAll('[data-view-region]')];
    if (!regions.length) return;
    try {
      const viewRevision = revision;
      const fresh = await send(pageView, {headers: html}, true);
      if (submitting || viewRevision !== revision) { refreshNeeded = true; keepEntries ||= keep; return; }
      refreshCount(fresh);
      let lost = 0;
      for (const old of regions) {
        if (!old.isConnected) continue;
        const next = [...fresh.querySelectorAll('[data-view-region]')].find(n => n.dataset.viewRegion === old.dataset.viewRegion);
        if (!next) continue;
        if (hasDraft(old) && !keep) paused(old, comparable(next) !== comparable(old));
        else lost += replaceRegion(old, next, keep);
      }
      if (lost) finishNote(notice(''), 'Something you entered no longer fits, because its part of the page is gone or has changed.', true);
    } catch {
      finishNote(notice(''), 'This page could not refresh. Reload it to see the current state.', true);
    }
  }
  function schedule() {
    if (!timer && !polling && (jobs.size || refreshNeeded)) timer = setTimeout(tick, refreshNeeded && !submitting && !document.hidden ? 0 : 2000);
  }
  function showJob(id, kind, label) {
    if (jobs.has(id)) return;
    const note = notice(`${label}: Waiting to start`);
    const path = `/jobs/${id}`;
    if (jobs.size >= maxJobs) {
      note.actions.append(link('Job details', path));
      finishNote(note, `${label}: Waiting to start. Follow it in the job details.`, true, true);
      return;
    }
    note.actions.append(link('Details', path));
    const item = {id, path, kind, label, note, started: Date.now(), state: 'queued', cancel: null, failures: 0};
    jobs.set(id, item); schedule();
  }
  function stopMonitoring(item, message, warning, keep = false) {
    jobs.delete(item.id);
    item.cancel?.remove(); item.cancel = null;
    finishNote(item.note, message, warning, keep);
  }
  async function cancelJob(item) {
    const token = document.querySelector('input[name=csrf]')?.value;
    if (!token || submitting || item.cancel.disabled) return;
    item.cancel.disabled = true;
    try {
      await send(`${item.path}/cancel`, {method: 'POST', headers: json, body: new URLSearchParams({csrf: token})});
      item.note.text.textContent = `${item.label}: cancellation requested`;
    } catch (error) {
      finishNote(notice(''), `Cancellation not confirmed: ${error.message}`, true);
    } finally { if (item.cancel) item.cancel.disabled = false; }
  }
  async function pollJob(item) {
    // Work can wait for a long download, and a podcast take hours to verify.
    if (Date.now() - item.started > maxFollowMs) {
      stopMonitoring(item, `${item.label}: no longer followed here. See the job details.`, true);
      return;
    }
    let result;
    try { result = await send(item.path, {headers: json}); }
    catch (error) {
      if (++item.failures <= 3) {
        item.note.text.textContent = `${item.label}: no answer yet; checking again`;
        return;
      }
      stopMonitoring(item, `${item.label}: no answer (${error.message}). Look at the podcast before you try again; it may or may not have finished.`, true);
      requestRefresh(); return;
    }
    item.failures = 0;
    if (typeof result.state !== 'string') { stopMonitoring(item, `${item.label}: the answer could not be read. See the job details.`, true); return; }
    const changed = result.state !== item.state;
    item.state = result.state;
    if (active(result.state)) {
      item.note.text.textContent = `${item.label}: ${result.text || result.state}${typeof result.summary === 'string' && result.summary ? ` — ${result.summary}` : ''}`;
      if (result.cancellable && !item.cancel) {
        item.cancel = button('Cancel', () => cancelJob(item)); item.note.actions.append(item.cancel);
      }
      if (changed && item.kind === 'delete') requestRefresh();
      return;
    }
    let message = `${item.label}: ${result.text || result.state}`;
    if (item.kind === 'refresh' && result.state === 'complete') message = `${item.label}: the feed was read. New episodes are downloaded one after another.`;
    if (item.kind === 'verify' && typeof result.summary === 'string' && result.summary) message += `. ${result.summary}`;
    if (item.kind === 'add' && result.state === 'complete' && /^\/podcasts\/p-[a-f0-9]{32}$/.test(result.back || '')) {
      item.note.actions.append(link('Open podcast', result.back));
    }
    // Do not auto-dismiss even successful verification: a completed pass
    // can record missing or damaged media, rather than a healthy archive.
    stopMonitoring(item, message, !good(result.state), item.kind === 'add' || item.kind === 'verify');
    hurry();
    if (item.kind === 'delete' && result.state === 'complete' && pagePath.startsWith('/podcasts/')) {
      location.assign('/'); return;
    }
    requestRefresh();
  }
  async function tick() {
    timer = 0; polling = true;
    try {
      if (!document.hidden && !submitting) {
        // One bounded round at a time, no overlapping requests or per-job
        // interval. Rotate to avoid starving a large import's last entries.
        for (const item of [...jobs.values()].slice(0, 4)) {
          if (submitting) break;
          await pollJob(item);
          if (jobs.delete(item.id)) jobs.set(item.id, item);
        }
        await refreshView();
      }
    } finally { polling = false; schedule(); }
  }
  // An undone entry lets its section follow again at once.
  document.addEventListener('change', e => {
    const region = e.target.closest?.('[data-view-region]');
    if (region?.querySelector('[data-live-paused]') && !hasDraft(region)) catchUp();
  });
  document.addEventListener('submit', async event => {
    const form = event.target;
    if (!(form instanceof HTMLFormElement)) return;
    if (form.method === 'post' && form.closest('main')) hurry();
    if (!form.matches('[data-inline]')) return;
    // A submitter with its own page target (such as a preview) navigates normally.
    if (event.submitter?.hasAttribute('formaction')) return;
    event.preventDefault();
    if (submitting) { finishNote(notice(''), 'Another change is still being saved. Try again in a moment.', true); return; }
    const submitter = event.submitter;
    const data = new FormData(form, submitter || undefined);
    // Not form.action: a field named "action" takes its place there.
    const url = new URL(form.getAttribute('action'), location.href);
    if (url.origin !== location.origin || url.search || url.hash) {
      finishNote(notice(''), 'This action could not be sent. Reload the page and try again.', true);
      return;
    }
    const path = url.pathname;
    const subject = form.closest('article')?.querySelector('h2, h3')?.textContent?.trim() || form.closest('tr')?.firstElementChild?.textContent?.trim();
    const label = [submitter?.textContent?.trim() || 'Change', subject].filter(Boolean).join(' — ');
    const menu = form.closest('.menu');
    if (menu) { menu.querySelector('summary').focus(); menu.open = false; }
    const note = notice(`${label}: sending…`);
    submitting = true; revision++;
    let follow = false;
    const enabled = [...form.elements].filter(e => !e.disabled);
    for (const e of enabled) e.disabled = true;
    try {
      const body = path === '/opml/import' ? data : new URLSearchParams(data);
      const reply = await send(path, {method: 'POST', headers: json, body, redirect: 'follow'});
      if (reply.state === 'moved' && reply.to.pathname !== pagePath) {
        form.reset(); location.assign(reply.to);
      } else if (reply.state === 'saved' || reply.state === 'moved') {
        form.reset();
        if (path.endsWith('/remove-empty')) { location.assign('/'); return; }
        finishNote(note, `${label}: saved`, false);
        follow = true;
      } else if (Array.isArray(reply.jobs) && reply.jobs.length > 0 && reply.jobs.length <= maxJobs && reply.jobs.every(id => typeof id === 'string' && idPattern.test(id)) && ['add','refresh','verify','delete'].includes(reply.kind)) {
        form.reset(); note.row.remove();
        const unique = [...new Set(reply.jobs)];
        unique.forEach((id, i) => showJob(id, reply.kind, unique.length > 1 ? `${label} (${i+1}/${unique.length})` : label));
        if (path.endsWith('/source')) follow = true;
      } else throw Error('unexpected answer; look at the current state before you try again');
    } catch (error) {
      if (error.status >= 400 && error.status < 500) {
        // Refused: nothing was changed, and every entry is still on the page.
        // After a conflict the page shows the current state around them.
        const entered = hasDraft(form);
        follow = error.status === 409;
        const reason = follow ? error.message.replace(/ Reload the page[^.]*\./g, '') : error.message;
        finishNote(note, [`${label}: not done.`, reason, follow && 'This page now shows the current state.', entered && (/reload/i.test(reason) ? 'What you entered is still here, but reloading removes it. Copy it first.' : 'What you entered is still here.')].filter(Boolean).join(' '), true);
      } else finishNote(note, `${label}: not confirmed — ${error.message}`, true);
      // A lost response can follow a committed action. Do not resubmit or
      // imply that nothing changed. Preserve the draft until the user decides.
    } finally {
      for (const e of enabled) e.disabled = false;
      submitting = false;
      if (follow) { keepEntries = true; requestRefresh(); } else schedule();
    }
  });
  // Repair remains a dedicated decision page. Refresh its read-only report
  // while preparing; never replace an already actionable approval form.
  async function repairTick() {
    const result = document.querySelector('[data-repair-result]');
    if (!result || !['queued','running'].includes(result.dataset.state)) return;
    if (!document.hidden) {
      try {
        const fresh = await send(pageView, {headers: html}, true);
        const next = fresh.querySelector('[data-repair-result]');
        if (!next) throw Error('no repair status');
        if (next.dataset.state !== result.dataset.state) { result.replaceWith(document.importNode(next, true)); localTimes(); }
      } catch { finishNote(notice(''), 'The repair status could not be read. Use Refresh to continue.', true); return; }
    }
    setTimeout(repairTick, 3000);
  }
  if (document.querySelector('[data-repair-result]')) setTimeout(repairTick, 3000);
  // Live sections follow the server for as long as the page is in view, and
  // ask for nothing while it is not. Nothing stops them for good: after a
  // failure they try again, less often the longer it lasts.
  const retryWait = (wait, failures) => failures ? Math.min(Math.max(wait, 5000) * 2 ** (failures - 1), 60000) : wait;
  const noAnswer = 'No answer from PodCairn; showing the last known state and trying again.';
  let activityFailures = 0, activityTimer = 0, activityBusy = false;
  async function activityTick() {
    activityTimer = 0;
    const region = document.querySelector('[data-activity-live]');
    const status = document.getElementById('activity-poll-status');
    if (!region || !status || document.hidden) return;
    activityBusy = true;
    try {
      const fresh = await send('/activity/live', {headers: html});
      const next = fresh.querySelector('[data-activity-live]');
      if (!next) throw Error('no activity');
      if (!inUse(region)) replaceRegion(region, next);
      activityFailures = 0;
      status.textContent = 'This page updates by itself. That never starts any work.';
    } catch {
      activityFailures++;
      status.textContent = noAnswer;
    } finally { activityBusy = false; }
    scheduleActivity();
  }
  function scheduleActivity() {
    if (!activityTimer && !document.hidden && document.querySelector('[data-activity-live]')) activityTimer = setTimeout(activityTick, retryWait(5000, activityFailures));
  }

  // Status sections marked by the server follow running work on their own.
  // A section is left alone while anyone types, selects text or presses a
  // button in it. A button or link that merely has the focus, such as after a
  // click, keeps it and doesn't hold the section back. Without this script the
  // same sections show their time and a refresh link.
  const live = () => [...document.querySelectorAll('[data-view-region][data-live]')];
  // For a minute after an action the page follows as if work were running,
  // also the page that the action leads to.
  const hurryKey = 'podcairn-follow-until';
  let hurryUntil = 0;
  try { hurryUntil = Number(sessionStorage.getItem(hurryKey)) || 0; } catch { /* storage is off */ }
  function hurry() {
    hurryUntil = Date.now() + 60000;
    try { sessionStorage.setItem(hurryKey, hurryUntil); } catch { /* storage is off */ }
    if (!liveBusy) { clearTimeout(liveTimer); liveTimer = 0; scheduleLive(); }
  }
  const pace = () => {
    const wait = Math.min(...live().map(r => Number(r.dataset.live)).filter(n => n > 0)) * 1000;
    return Date.now() < hurryUntil && wait < Infinity ? Math.min(wait, 5000) : wait;
  };
  let liveFailures = 0, liveTimer = 0, liveBusy = false, liveCost = 0;
  const comparable = region => {
    const copy = region.cloneNode(true);
    for (const node of copy.querySelectorAll('[data-live-paused]')) node.remove();
    for (const node of copy.querySelectorAll('[data-observed], [data-live-note]')) node.textContent = '';
    for (const node of copy.querySelectorAll('time')) { node.textContent = ''; node.removeAttribute('title'); }
    for (const d of copy.querySelectorAll('details')) d.removeAttribute('open');
    return copy.innerHTML;
  };
  const inUse = region => {
    const focus = document.activeElement, selection = getSelection();
    return hasDraft(region) || region.matches(':active') ||
      region.contains(focus) && focus.matches('input, select, textarea') ||
      selection && !selection.isCollapsed && region.contains(selection.anchorNode);
  };
  // The number beside Problems belongs to no section.
  function refreshCount(fresh) {
    const find = root => root.querySelector('[data-topnav] a[href="/problems"]');
    const was = find(document), is = find(fresh);
    if (was && is && was.innerHTML !== is.innerHTML) was.replaceChildren(...document.importNode(is, true).childNodes);
  }
  function liveStatus(text) {
    for (const node of document.querySelectorAll('[data-live] [data-live-note]')) node.textContent = text;
  }
  async function liveTick() {
    liveTimer = 0;
    if (document.hidden) return;
    if (!submitting && !polling && !refreshNeeded) {
      liveBusy = true;
      const seen = revision, started = Date.now();
      try {
        const fresh = await send(pageView, {headers: html}, true);
        if (liveFailures) liveStatus('');
        liveFailures = 0;
        liveCost = Date.now() - started;
        refreshCount(fresh);
        for (const old of submitting || seen !== revision ? [] : live()) {
          const next = [...fresh.querySelectorAll('[data-view-region]')].find(n => n.dataset.viewRegion === old.dataset.viewRegion);
          if (!next) continue;
          const same = comparable(next) === comparable(old);
          if (hasDraft(old)) { paused(old, !same); continue; }
          if (inUse(old)) continue;
          if (same) {
            paused(old, false);
            old.dataset.live = next.dataset.live || '0';
            const was = old.querySelector('[data-observed]'), is = next.querySelector('[data-observed]');
            if (was && is) { was.replaceChildren(...document.importNode(is, true).childNodes); localTimes(); }
          } else replaceRegion(old, next);
        }
      } catch {
        liveFailures++;
        liveStatus(noAnswer);
      } finally { liveBusy = false; }
    }
    scheduleLive();
  }
  function scheduleLive() {
    // A page that takes long to put together is asked for less often.
    const wait = Math.max(pace(), liveCost * 20);
    if (!liveTimer && !document.hidden && Number.isFinite(wait)) liveTimer = setTimeout(liveTick, retryWait(wait, liveFailures));
  }
  // Show the current state at once when the page comes back into view, or
  // the network does.
  function catchUp() {
    if (document.hidden) return;
    localTimes();
    if (!liveBusy && live().length) { clearTimeout(liveTimer); liveTick(); }
    if (!activityBusy && document.querySelector('[data-activity-live]')) { clearTimeout(activityTimer); activityTick(); }
  }
  document.addEventListener('visibilitychange', catchUp);
  addEventListener('online', catchUp);
  addEventListener('pageshow', event => { if (event.persisted) catchUp(); });
  scheduleLive();
  scheduleActivity();
})();

/* Copy only after an explicit user action. The displayed value remains
 * selectable even with no JS, an unavailable API, or denied permission. */
(() => {
  'use strict';
  for (const button of document.querySelectorAll('[data-copy-value]')) {
    const field = button.closest('.copy-field');
    const value = field?.querySelector('code');
    if (!value) continue;
    if (!navigator.clipboard || typeof navigator.clipboard.writeText !== 'function') continue;
    button.hidden = false;
    const status = document.createElement('p');
    status.className = 'copy-status form-hint';
    status.setAttribute('role', 'status');
    field.append(status);
    button.addEventListener('click', async () => {
      status.textContent = '';
      try {
        await navigator.clipboard.writeText(value.textContent);
        status.textContent = 'Copied.';
      } catch {
        status.textContent = 'Copying is not possible here. Select the text and copy it yourself.';
      }
    });
  }
})();
