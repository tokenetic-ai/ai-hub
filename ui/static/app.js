'use strict';
/* AI Hub UI. Plain JS, no build step; talks to the JSON API in web.go and chatapi.go. */

/* ===== helpers ===== */
const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];
const esc = s => String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const icon = (id, cls = 'i i-sm') => `<svg class="${cls}"><use href="#i-${id}"/></svg>`;
const GB = 1024;
const fmtGB = mb => (mb / GB).toFixed(mb >= 10 * GB ? 1 : 2).replace(/\.0+$/, '') + ' GB';
const fmtSize = mb => mb >= GB * GB ? (mb / GB / GB).toFixed(2).replace(/\.?0+$/, '') + ' TB' : mb >= GB ? (mb / GB).toFixed(1) + ' GB' : Math.round(mb) + ' MB';
const fmtG1 = mb => (mb / GB).toFixed(1) + ' GB';
const sumMB = o => Object.values(o || {}).reduce((a, b) => a + b, 0);
const fmtBytes = b => b >= 1048576 ? (b / 1048576).toFixed(1) + ' MB' : b >= 1024 ? Math.round(b / 1024) + ' KB' : b + ' B';
const kfmt = n => n >= 1000 ? (n / 1000).toFixed(n >= 10000 ? 0 : 1) + 'k' : String(n);
const kctx = n => n >= 1024 ? Math.round(n / 1024) + 'k' : String(n);
function fmtDur(sec) {
  sec = Math.max(0, Math.floor(sec)); const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60), s = sec % 60;
  if (d) return `${d}d ${h}h`; if (h) return `${h}h ${m}m`; if (m) return `${m}m ${s}s`; return `${s}s`;
}
const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
const MOD = isMac ? '⌘' : 'Ctrl+';
function pref(k, v) { try { if (v === undefined) return localStorage.getItem(k); if (v === null) localStorage.removeItem(k); else localStorage.setItem(k, v); } catch (_) { return null; } return null; }
const sleep = ms => new Promise(r => setTimeout(r, ms));
const debounce = (fn, ms) => { let t; return (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); }; };

class ApiError extends Error { constructor(msg, status) { super(msg); this.status = status; } }
async function api(path, opts = {}) {
  const init = { method: opts.method || 'GET', headers: {} };
  if (opts.body !== undefined) {
    if (opts.body instanceof FormData) init.body = opts.body;
    else { init.body = JSON.stringify(opts.body); init.headers['Content-Type'] = 'application/json'; }
  }
  let r;
  try { r = await fetch(path, init); } catch (e) { throw new ApiError("Can't reach AI Hub. Check that it's running.", 0); }
  const text = await r.text();
  if (!r.ok) {
    // Signed out elsewhere, the session ran out, or the role changed: start over as who we are now.
    if (READY && ((r.status === 401 && !path.startsWith('/api/auth/')) || (r.status === 403 && admin() && text.trim() === 'only an admin can do this'))) location.reload();
    throw new ApiError((text || r.statusText).trim(), r.status);
  }
  if (!text) return null;
  try { return JSON.parse(text); } catch (_) { return text; }
}

const STATE = {
  running: ['Running', 'var(--success)'], starting: ['Starting', 'var(--info)'], restarting: ['Restarting', 'var(--violet)'],
  unhealthy: ['Unhealthy', 'var(--warning)'], crashed: ['Crashed', 'var(--danger)'], stopped: ['Stopped', 'var(--text-tertiary)'],
  downloading: ['Downloading', 'var(--info)'], sleeping: ['Sleeping', 'var(--text-tertiary)'],
};
const stateOf = st => STATE[st] || [st, 'var(--text-tertiary)'];
const ON_GPU = new Set(['running', 'starting', 'unhealthy']);
const onGpu = g => S.instances.filter(x => ON_GPU.has(x.state) && (x.gpu_ids || []).includes(g.index));
const BACKENDS = { vulkan: 'Vulkan', cuda: 'CUDA', rocm: 'ROCm', rocm_rocr: 'ROCm', metal: 'Metal' };
const tempCls = t => t >= 85 ? 'hot' : t >= 75 ? 'warm' : '';
const pill = st => `<span class="pill st-${esc(st)}"><span class="dot"></span>${esc(stateOf(st)[0])}</span>`;
/* Load on request: a sleeping model is an on-request one that isn't loaded,
   which the next request (a chat message, an API call) loads. canUse: a
   message would get a reply, now or after a load. */
const sleeping = x => !!x && x.load === 'on_demand' && !!x.usable && (x.state === 'stopped' || x.state === 'crashed');
const canUse = x => !!x && (x.state === 'running' || !!x.usable);
function fmtSpan(sec) {
  sec = Math.max(0, Math.round(sec)); if (sec < 60) return `${sec} s`; if (sec < 3600) return `${Math.round(sec / 60)} min`;
  const h = Math.floor(sec / 3600), m = Math.round(sec % 3600 / 60); return m ? `${h} h ${m} min` : `${h} h`;
}
const aboutLoad = x => x && x.load_sec ? ` (about ${fmtSpan(x.load_sec)})` : '';
/* durSec reads a Go duration ("1h30m0s", "45s"); null when it isn't one. */
function durSec(v) {
  v = String(v || '').trim(); if (v === '0') return 0;
  const re = /(\d+(?:\.\d+)?)(h|ms|m|s)/gy; let t = 0, k, n = 0;
  while ((k = re.exec(v))) { t += +k[1] * { h: 3600, m: 60, s: 1, ms: .001 }[k[2]]; n = re.lastIndex; }
  return n && n === v.length ? t : null;
}
/* IDLE_OPTS are the idle-unload choices: [Go duration, label]. idleOptions keeps a value set in config.yaml that isn't one of them. */
const IDLE_OPTS = [['5m0s', '5 min'], ['15m0s', '15 min'], ['30m0s', '30 min'], ['1h0m0s', '1 h'], ['2h0m0s', '2 h'], ['0s', 'Never']];
function idleOptions(cur) {
  const opts = IDLE_OPTS.slice(), sec = durSec(cur);
  if (cur && sec != null && !opts.some(([v]) => durSec(v) === sec)) opts.push([cur, fmtSpan(sec)]);
  return opts.map(([v, l]) => `<option value="${esc(v)}">${esc(l)}</option>`).join('');
}
const idleValue = (cur) => { const sec = durSec(cur); const o = IDLE_OPTS.find(([v]) => durSec(v) === sec); return o ? o[0] : cur || ''; };
/* stateView is an instance's state as the UI names it: Sleeping and Loading
   (Making room) for load on request, else the state itself. [label, pill class] */
function stateView(x) {
  const idle = x.state === 'stopped' || x.state === 'crashed';
  if (x.load_phase && idle) return [x.load_phase === 'making_room' ? 'Making room' : 'Loading', 'starting'];
  if (x.load_phase && x.state === 'starting') return ['Loading', 'starting'];
  if (sleeping(x)) return ['Sleeping', 'sleeping'];
  return [stateOf(x.state)[0], x.state];
}
const instPill = x => { const [l, k] = stateView(x); return `<span class="pill st-${esc(k)}">${k === 'sleeping' ? icon('moon', 'i') : '<span class="dot"></span>'}${esc(l)}</span>`; };
const SERIES = ['#3987e5', '#199e70', '#d55181', '#c98500', '#9085e9', '#d95926', '#e66767', '#008300'];

const QUANT_RE = /[-_.]((?:UD-)?I?Q\d(?:_[A-Z0-9]+)*|MXFP4|BF16|F16|F32)$/i;
function parseModel(ref) {
  if (!ref) return { name: '', quant: '', owner: '' };
  if (ref.startsWith('/') || /^[A-Za-z]:\\/.test(ref)) {
    let base = ref.split(/[\\/]/).pop().replace(/-\d{5}-of-\d{5}\.gguf$/i, '').replace(/\.gguf$/i, '');
    const u = base.lastIndexOf('GGUF_'); if (u > 0) base = base.slice(u + 5);
    const q = base.match(QUANT_RE);
    return { name: q ? base.slice(0, q.index) : base, quant: q ? q[1] : '', owner: 'Local file' };
  }
  const [repo, quant = ''] = ref.split(':');
  const [owner, ...rest] = repo.split('/');
  let name = rest.join('/').replace(/-GGUF$/i, '');
  if (owner === 'bartowski' && name.includes('_')) name = name.slice(name.indexOf('_') + 1);
  return { name: name || repo, quant, owner };
}
function spark(vals, max) {
  const n = vals.length, top = Math.max(max, 1);
  const pts = vals.map((v, i) => [(i / (n - 1)) * 100, 24 - (Math.min(v, top) / top) * 22]);
  const line = pts.map((p, i) => (i ? 'L' : 'M') + p[0].toFixed(1) + ' ' + p[1].toFixed(1)).join(' ');
  const flat = vals.every(v => !v);
  const endY = (pts[n - 1][1] / 26 * 100).toFixed(1);
  return `<div class="spark-wrap${flat ? ' flat' : ''}"><svg class="spark" viewBox="0 0 100 26" preserveAspectRatio="none" aria-hidden="true"><line class="base" x1="0" x2="100" y1="24.5" y2="24.5"/><path class="area" d="${line} L100 26 L0 26 Z"/><path class="line" d="${line}"/></svg><span class="spark-end" style="top:${endY}%"></span></div>`;
}
function toast(msg, err) {
  const t = document.createElement('div'); t.className = 'toast' + (err ? ' err' : ''); t.setAttribute('role', err ? 'alert' : 'status');
  t.innerHTML = icon(err ? 'alert' : 'check', 'i') + `<span>${esc(msg)}</span>`;
  $('#toasts').appendChild(t); setTimeout(() => t.remove(), err ? 6000 : 3200);
}
const toastErr = (prefix, e) => toast(prefix ? `${prefix}: ${e.message}` : e.message, true);
async function copy(text, msg = 'Copied') {
  try { await navigator.clipboard.writeText(text); toast(msg); return; } catch (_) {}
  try { const ta = document.createElement('textarea'); ta.value = text; ta.style.position = 'fixed'; ta.style.opacity = '0'; document.body.appendChild(ta); ta.select(); const ok = document.execCommand('copy'); ta.remove(); if (ok) { toast(msg); return; } } catch (_) {}
  toast('Copy is blocked in this browser. Select the text instead.', true);
}
function fileToBase64(file) {
  return new Promise((res, rej) => { const r = new FileReader(); r.onload = () => res(String(r.result).split(',')[1] || ''); r.onerror = () => rej(r.error); r.readAsDataURL(file); });
}

/* ===== state ===== */
const S = {
  status: null, instances: [], metrics: {}, gpus: [], gpuBackend: '', gpuErr: '', configs: [], settings: null, models: [], cacheDir: '',
  hist: {},      // per instance: { h: [...36 live tok/s], lastTotal, lastAt }
  gpuHist: {},   // per GPU index: [...36 util]
  lastLog: {},   // instance -> last log line, for crash callouts
  dl: null, logFor: null, logLen: 200, page: 'dashboard',
};
/* Cloud models: a chat's model "cloud:<id>" is a model of the cloud's list
   (S.cloud, from /api/cloud). byName gives it the shape of a running
   instance, so the chat treats both kinds alike. */
const CLOUD = 'cloud:';
const isCloud = n => typeof n === 'string' && n.startsWith(CLOUD);
const cloudModels = () => (S.cloud && S.cloud.connected && S.cloud.models) || [];
const cloudInst = n => { const m = cloudModels().find(m => CLOUD + m.id === n); return m ? { name: n, cloud: true, label: m.name || m.id, model: '', state: 'running', role: '', cm: m } : undefined; };
const cloudProps = n => { const x = cloudInst(n); return x ? { n_ctx: x.cm.context, vision: x.cm.vision, thinking: x.cm.reasoning, tools: x.cm.tools } : null; };
/* shown is a model's name for people: a cloud model's own name. */
const shown = n => isCloud(n) ? ((cloudInst(n) || {}).label || n.slice(CLOUD.length)) : ((S.instances || []).find(x => x.name === n) || {}).label || n;
const byName = n => isCloud(n) ? cloudInst(n) : S.instances.find(x => x.name === n);
const confOf = n => S.configs.find(x => x.name === n);

/* ===== overlays: drawers, menus, dialog ===== */
let openEl = null, lastFocus = null;
function openDrawer(sel) {
  closeMenu(); if (openEl && openEl !== $(sel)) openEl.classList.remove('open');
  lastFocus = document.activeElement; openEl = $(sel); openEl.classList.add('open'); $('#scrim').classList.add('open');
  setTimeout(() => { const f = openEl.querySelector('input:not([type=checkbox]):not([readonly]), [data-close]'); f && f.focus({ preventScroll: true }); }, 60);
}
function closeDrawer() {
  if (!openEl) return; openEl.classList.remove('open'); $('#scrim').classList.remove('open');
  if (openEl.id === 'cpw-drawer' && pwAsk) { const r = pwAsk; pwAsk = null; r(null); } // asked for a password, closed without one
  if (openEl.id === 'log-drawer') { S.logFor = null; $$('.r-item').forEach(r => r.classList.remove('selected')); }
  openEl = null; lastFocus && lastFocus.focus && lastFocus.focus({ preventScroll: true });
}
$('#scrim').addEventListener('click', () => { if ($('#dialog').classList.contains('open')) dlgDone(false); else closeDrawer(); });
document.addEventListener('click', e => { if (e.target.closest('[data-close]')) closeDrawer(); });
document.addEventListener('keydown', e => {
  if (e.key !== 'Escape') return;
  if ($('#menu').classList.contains('open')) closeMenu();
  else if ($('#dialog').classList.contains('open')) dlgDone(false);
  else if (openEl) closeDrawer();
});
function openMenu(anchor, items) {
  const m = $('#menu');
  m.innerHTML = items.map((it, i) => typeof it === 'string' ? `<div class="menu-head">${esc(it)}</div>` : it ? `<button role="menuitem" data-i="${i}" class="${it[3] || ''}">${icon(it[0], 'i')}${esc(it[1])}</button>` : '<hr>').join('');
  m.classList.add('open');
  const r = anchor.getBoundingClientRect(), mw = m.offsetWidth, mh = m.offsetHeight;
  let top = r.bottom + 6; if (top + mh > innerHeight - 8) top = Math.max(8, r.top - mh - 6);
  m.style.left = Math.min(innerWidth - mw - 8, Math.max(8, r.right - mw)) + 'px'; m.style.top = top + 'px';
  m.onclick = e => { const b = e.target.closest('[data-i]'); if (!b) return; closeMenu(); items[+b.dataset.i][2](); };
  setTimeout(() => { const b = m.querySelector('button'); b && b.focus(); }, 0);
}
function closeMenu() { $('#menu').classList.remove('open'); }
document.addEventListener('pointerdown', e => { if (!e.target.closest('#menu') && !e.target.closest('[aria-haspopup="menu"]')) closeMenu(); });
let dlgResolve = null;
/* confirmDlg resolves true (ok), false (cancel) or, given alt, 'alt' for that second choice. */
function confirmDlg(title, text, ok, alt) {
  $('#dlg-title').textContent = title; $('#dlg-text').textContent = text; $('#dlg-ok').textContent = ok;
  $('#dlg-alt').hidden = !alt; $('#dlg-alt').textContent = alt || ''; $('#dialog .row').classList.toggle('stack', !!alt);
  $('#dialog').classList.add('open'); $('#scrim').classList.add('open'); setTimeout(() => $('#dlg-cancel').focus(), 30);
  return new Promise(r => dlgResolve = r);
}
function dlgDone(v) { $('#dialog').classList.remove('open'); if (!openEl) $('#scrim').classList.remove('open'); dlgResolve && dlgResolve(v); dlgResolve = null; }
$('#dlg-ok').addEventListener('click', () => dlgDone(true));
$('#dlg-cancel').addEventListener('click', () => dlgDone(false));
$('#dlg-alt').addEventListener('click', () => dlgDone('alt'));
document.addEventListener('click', e => { const b = e.target.closest('[data-copy]'); if (b && b.dataset.copy) copy(b.dataset.copy, 'Address copied'); });

/* ===== shell: pages, theme, sidebar, API address ===== */
const PAGES = ['dashboard', 'chat', 'docs', 'instances', 'models', 'config'];
/* ME is who is signed in. A user only has the chat. */
let ME = { accounts: false, user: null }, READY = false;
const admin = () => !ME.user || ME.user.role === 'admin';
/* go shows a page. docs/<id> is a project: the chat page with the project's
   panel in place of the history, under Docs in the menu. */
function go(p, replace = true) {
  let pid = null;
  if (/^docs\/[0-9a-f]{18}$/.test(p || '')) { pid = p.slice(5); p = 'docs'; }
  const pages = (admin() ? PAGES : ['chat', 'docs']).filter(x => x !== 'docs' || docsOn());
  if (!pages.includes(p)) { p = pages[0]; pid = null; replace = true; }
  const shown = pid ? 'chat' : p, where = pid ? 'docs/' + pid : p;
  pref('aihub-page', where);
  closeDrawer(); S.page = shown;
  $$('.page').forEach(s => s.classList.toggle('active', s.id === 'page-' + shown));
  navCurrent(p);
  $('#content').scrollTop = 0;
  if (shown === 'chat') {
    const before = C.pid; C.pid = pid;
    if (C.inited && before !== C.pid) openChat(pref(curKey()), { keepPanels: true });
    onChatPage();
  }
  if (shown === 'docs') loadProjects();
  if (p === 'dashboard') loadDash(!D.data);
  if (p === 'models') { loadModels(); pollDownload(); loadRec(); }
  if (p === 'config') { loadSettings(); loadUsers(); loadMCP(); loadSections(); loadServices(); loadCrawlStatus(); loadBackup(); }
  if (p === 'instances') { refresh(); loadConfigs(); }
  if (replace && location.hash !== '#' + where) history.replaceState(null, '', '#' + where);
}
const navCurrent = p => $$('[data-page]').forEach(b => b.dataset.page === p ? b.setAttribute('aria-current', 'page') : b.removeAttribute('aria-current'));
$$('[data-page]').forEach(b => b.addEventListener('click', () => go(b.dataset.page)));
window.addEventListener('hashchange', () => go(location.hash.slice(1), false));

function setTheme(t) {
  document.documentElement.setAttribute('data-theme', t);
  $('#theme-btn').innerHTML = icon(t === 'dark' ? 'sun' : 'moon', 'i');
  $('#theme-btn').setAttribute('aria-label', t === 'dark' ? 'Switch to light theme' : 'Switch to dark theme');
  $('meta[name="theme-color"]').content = t === 'dark' ? '#09090b' : '#f4f4f5';
  pref('aihub-theme', t);
  rethemeMermaid();
}
$('#theme-btn').addEventListener('click', () => setTheme(document.documentElement.getAttribute('data-theme') === 'light' ? 'dark' : 'light'));

function setSidebar(collapsed, remember) {
  $('.app').classList.toggle('sb-collapsed', collapsed);
  const t = $('#sb-toggle'); t.setAttribute('aria-label', collapsed ? 'Expand sidebar' : 'Collapse sidebar'); t.dataset.tip = collapsed ? 'Expand sidebar' : 'Collapse sidebar';
  if (remember) pref('aihub-sidebar', collapsed ? 'collapsed' : 'expanded');
}
$('#sb-toggle').addEventListener('click', () => setSidebar(!$('.app').classList.contains('sb-collapsed'), true));
document.addEventListener('keydown', e => {
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key.toLowerCase() === 'b' && !e.target.closest('input, textarea, [contenteditable]')) { e.preventDefault(); setSidebar(!$('.app').classList.contains('sb-collapsed'), true); }
});
const tip = $('#tip');
function showTip(el) {
  if (!$('.app').classList.contains('sb-collapsed') || !el.dataset.tip) return;
  tip.textContent = el.dataset.tip + (el.id === 'sb-toggle' ? `  ${MOD}B` : ''); const r = el.getBoundingClientRect();
  tip.style.left = (r.right + 10) + 'px'; tip.style.top = (r.top + r.height / 2 - 13) + 'px'; tip.classList.add('show');
}
const sidebar = $('.sidebar');
sidebar.addEventListener('pointerover', e => { const el = e.target.closest('[data-tip]'); if (el) showTip(el); });
sidebar.addEventListener('pointerout', () => tip.classList.remove('show'));
sidebar.addEventListener('focusin', e => { const el = e.target.closest('[data-tip]'); if (el && el.matches(':focus-visible')) showTip(el); });
sidebar.addEventListener('focusout', () => tip.classList.remove('show'));
sidebar.addEventListener('click', () => tip.classList.remove('show'));

// apiAddresses lists URLs other machines can use, best first. The browser's
// own address goes first when it isn't localhost, since it's proven to work.
function apiAddresses() {
  const st = S.status, port = (st && st.port) || location.port || 80, out = [], seen = new Set();
  const add = (label, host) => { const u = `http://${host}${port == 80 ? '' : ':' + port}/v1`; if (!seen.has(u)) { seen.add(u); out.push([label, u]); } };
  const here = location.hostname;
  const local = here === 'localhost' || here === '127.0.0.1' || here === '::1' || here === '[::1]';
  if (!local && /^\d+\.\d+\.\d+\.\d+$/.test(here)) add('This address', here);
  for (const a of (st && st.addresses) || []) add(a.kind === 'lan' ? `LAN (${a.iface})` : a.kind === 'vpn' ? `VPN (${a.iface})` : a.iface, a.ip);
  if (st && st.name) add('Hostname', /\./.test(st.name) ? st.name.toLowerCase() : st.name.toLowerCase() + '.local');
  if (!local && !/^\d+\.\d+\.\d+\.\d+$/.test(here)) add('This address', here);
  if (!out.length) add('This machine', here || 'localhost');
  return out;
}
function renderApiChip() {
  const first = apiAddresses()[0][1];
  $('#api-url').innerHTML = `<span class="scheme">http://</span>${esc(first.replace(/^http:\/\//, ''))}`;
  $$('.api-copy, #page-config [data-copy]').forEach(b => b.dataset.copy = first);
  const s = $('#set-api-url'); if (s) s.textContent = first;
}
$('#api-open').addEventListener('click', e => {
  const p = $('#api-pop'); if (p.classList.contains('open')) { p.classList.remove('open'); return; }
  const run = S.instances.filter(x => x.state === 'running'), model = run[0] ? run[0].name : (S.instances[0] ? S.instances[0].name : 'my-instance');
  const addrs = apiAddresses();
  const keyed = !!(S.settings && (S.settings.api_keys || []).length);
  const pub = S.status && S.status.public_api && S.status.public_api.state === 'on' ? S.status.public_api.url : '';
  p.innerHTML = `<h3>Connect other apps</h3><p class="hint">Any OpenAI-compatible client works, such as opencode, aider or Open WebUI. Use an instance name as the model.${keyed ? ' API keys are on: give the app one from Settings &gt; OpenAI API.' : ''}</p>
    ${(pub ? [['Internet', pub], ...addrs] : addrs).map(([k, u]) => `<div class="addr"><span>${esc(k)}</span><code>${esc(u)}</code><button class="icon-btn" data-copy="${esc(u)}" aria-label="Copy ${esc(k)} address">${icon('copy')}</button></div>`).join('')}
    <div class="hint" style="margin:12px 0 0">Model ids you can use right now</div>
    <div class="idchips">${run.map(x => `<button data-copyid="${esc(x.name)}" title="Copy model id">${esc(x.name)}${icon('copy')}</button>`).join('') || '<span class="hint">Nothing is running. Start an instance first.</span>'}</div>
    <div class="snippet" id="api-snip"><span>curl ${esc(addrs[0][1])}/chat/completions \\
  -H "Content-Type: application/json" \\${keyed ? '\n  -H "Authorization: Bearer $API_KEY" \\' : ''}
  -d '{"model": "${esc(model)}", "messages": [{"role": "user", "content": "Hello"}]}'</span><button class="icon-btn" data-copysnip aria-label="Copy command">${icon('copy')}</button></div>`;
  p.classList.add('open'); const r = e.currentTarget.closest('.api').getBoundingClientRect();
  p.style.top = (r.bottom + 8) + 'px'; p.style.left = Math.max(8, Math.min(r.right - p.offsetWidth, innerWidth - p.offsetWidth - 8)) + 'px';
});
$('#api-pop').addEventListener('click', e => {
  const id = e.target.closest('[data-copyid]'); if (id) copy(id.dataset.copyid, 'Model id copied');
  if (e.target.closest('[data-copysnip]')) copy($('#api-snip span').textContent.trim(), 'Command copied');
});
document.addEventListener('pointerdown', e => { if (!e.target.closest('#api-pop') && !e.target.closest('#api-open')) $('#api-pop').classList.remove('open'); });
document.addEventListener('keydown', e => { const p = e.key === 'Escape' && $('.pop.open'); if (p) { p.classList.remove('open'); e.stopImmediatePropagation(); } }, true);

/* ===== polling ===== */
let refreshing = false, lastRefresh = 0;
async function refresh() {
  if (refreshing || !READY) return; refreshing = true;
  try {
    const [st, insts, mets, gp] = await Promise.all([
      api('/api/status').catch(() => S.status), api('/api/instances').catch(() => null),
      api('/api/metrics').catch(() => ({})), admin() ? api('/api/gpus').catch(() => null) : null,
    ]);
    const now = performance.now();
    S.status = st;
    await syncCloud(st);
    if (insts) S.instances = insts;
    for (const im of [...((st && st.image_models) || []), ...((st && st.speech) || []), ...((st && st.doc_models) || [])]) {
      const x = im.state === 'downloading' && S.instances.find(y => y.name === im.instance);
      if (x) Object.assign(x, { state: 'downloading', dl: im.download });
    }
    S.metrics = mets || {};
    applyDocsNav();
    renderRestartBar();
    renderAbout();
    renderUpdate();
    renderMic();
    if (gp) { S.gpus = gp.gpus || []; S.gpuBackend = gp.backend || ''; S.gpuErr = gp.error || ''; }
    for (const x of S.instances) {
      const h = S.hist[x.name] || (S.hist[x.name] = { h: Array(36).fill(0), lastTotal: null, lastAt: 0 });
      const m = S.metrics[x.name];
      let rate = 0;
      if (m && h.lastTotal != null && m.predicted_total >= h.lastTotal && now > h.lastAt) rate = (m.predicted_total - h.lastTotal) / ((now - h.lastAt) / 1000);
      if (m) { h.lastTotal = m.predicted_total; h.lastAt = now; } else h.lastTotal = null;
      if (lastRefresh) { h.h.push(rate); h.h.shift(); }
      if (admin() && (x.state === 'crashed' || x.state === 'unhealthy') && x.last_error && !(x.name in S.lastLog)) {
        S.lastLog[x.name] = '';
        api(`/api/instances/${encodeURIComponent(x.name)}/logs?n=20`).then(lines => {
          const pick = (lines || []).filter(l => l.trim()).reverse().find(l => /error|fail|abort|unable|cannot|out of memory/i.test(l)) || '';
          S.lastLog[x.name] = pick.slice(0, 300); if (S.page === 'instances') renderRoster();
        }).catch(() => {});
      }
      if (x.state === 'running') delete S.lastLog[x.name];
    }
    for (const g of S.gpus) { const a = S.gpuHist[g.index] || (S.gpuHist[g.index] = Array(36).fill(0)); a.push(g.util_pct || 0); a.shift(); }
    lastRefresh = now;
    renderShell();
    if (S.page === 'instances') { renderBays(); renderRoster(); }
    if (S.page === 'chat') { chatOnInstances(); renderGpuStrip(); renderSpeechPrefs(); }
    if (S.page === 'config') { renderDocsInfo(); renderPublicInfo(); refreshChatVoices(); refreshKeyChips(); loadRAM(); loadWebInfo(); }
    if (S.page === 'dashboard') loadDash();
    if (S.page === 'docs') loadProjects();
    if (S.logFor && openEl && openEl.id === 'log-drawer') syncLogHead();
  } catch {} finally { refreshing = false; }
}
function renderShell() {
  renderApiChip();
  const run = S.instances.filter(x => x.state === 'running').length;
  $('#nav-count-inst').textContent = S.instances.length ? `${run}/${S.instances.length}` : '';
}
setInterval(() => { if (!document.hidden) refresh(); }, 5000);
document.addEventListener('visibilitychange', () => { if (!document.hidden) { refresh(); if (S.page === 'chat') chatResync(); } });

/* ===== instances: GPU rack ===== */
function renderBays() {
  const has = S.gpus.length > 0;
  $('#rack').hidden = !has;
  const used = S.gpus.reduce((a, g) => a + (g.mem_used_mb || 0), 0), total = S.gpus.reduce((a, g) => a + (g.mem_total_mb || 0), 0);
  const backend = BACKENDS[S.gpuBackend] || S.gpuBackend;
  $('#gpu-sub').textContent = has ? `${S.gpus.length} on ${backend}, ${fmtGB(used)} of ${fmtGB(total)} VRAM in use`
    : S.gpuErr ? `Couldn't read GPU stats: ${S.gpuErr}` : 'GPU stats come from rocm-smi (AMD) or nvidia-smi (NVIDIA), and neither is installed on this server.';
  if (!has) { $('#bays').innerHTML = ''; return; }
  hideVTip();
  $('#bays').innerHTML = S.gpus.map(g => {
    const pct = g.mem_total_mb ? g.mem_used_mb / g.mem_total_mb : 0, cells = 16, per = 1 / cells;
    const fill = pct > .95 ? 'var(--danger)' : pct > .85 ? 'var(--warning)' : 'var(--accent)';
    const cellHtml = Array.from({ length: cells }, (_, i) => `<span class="cell"><i style="height:${(Math.max(0, Math.min(1, (pct - i * per) / per)) * 100).toFixed(0)}%;--fill:${fill}"></i></span>`).join('');
    const tenants = onGpu(g);
    const busy = tenants.some(x => (S.metrics[x.name] || {}).requests_processing > 0);
    return `<article class="bay${busy ? ' busy' : ''}" aria-label="GPU ${g.index}">
      <div class="bay-head"><span class="bay-idx" aria-hidden="true">${g.index}</span>
        <div style="min-width:0"><div class="bay-name">${esc(g.name || 'GPU')}</div>
        <div class="bay-sensors">${g.temp_c ? `<span class="${g.temp_c >= 85 ? 'hot' : ''}" title="Temperature">${icon('temp', 'i')}${Math.round(g.temp_c)}°C</span>` : ''}${g.power_w ? `<span title="Power draw">${icon('zap', 'i')}${Math.round(g.power_w)} W</span>` : ''}</div></div></div>
      <div><div class="vram-top"><span>VRAM</span><span><b>${(g.mem_used_mb / GB).toFixed(1)}</b> of ${(g.mem_total_mb / GB).toFixed(0)} GB${g.vram ? `, ${fmtG1(g.vram.free_mb)} free` : ''}</span></div>
        ${g.vram ? vbarHtml(g) : `<div class="cells" role="img" aria-label="${Math.round(pct * 100)}% of VRAM used">${cellHtml}</div>`}</div>
      <div class="load-row"><span>Load</span>${spark(S.gpuHist[g.index] || [0, 0], 100)}<b>${Math.round(g.util_pct || 0)}%</b></div>
      <div class="tenants">${tenantsHtml(g, tenants)}</div>
    </article>`;
  }).join('');
  $('#rack-dots').innerHTML = S.gpus.map((_, i) => `<i class="${i === (window.bayIdx || 0) ? 'on' : ''}"></i>`).join('');
}
/* VRAM bars: each model configured on a card keeps one colour there (config
   order, never what happens to run), then other processes, free space, and
   the margin hatched at the end. A sixth model and later share one grey. */
const VIZ = ['var(--viz-1)', 'var(--viz-2)', 'var(--viz-3)', 'var(--viz-4)', 'var(--viz-5)'];
const VRAM_SRC = { measured: 'measured on its last run', estimate: 'estimated by llama-server', 'fit-params': 'estimated by llama-fit-params', preset: "the model's usual figure", rough: 'a rough guess: file size + 1.5 GB' };
function slotOn(gi, name) { const k = S.instances.filter(x => (x.gpu_ids || []).includes(gi)).findIndex(x => x.name === name); return k >= 0 && k < VIZ.length ? k : -1; }
function vbarHtml(g, small) {
  const v = g.vram, tot = g.mem_total_mb || v.total_mb; if (!v || !tot) return '';
  const seg = (mb, cls, k, tip) => `<i class="vs${cls}" style="flex-basis:${(mb / tot * 100).toFixed(2)}%${k >= 0 ? `;--c:${VIZ[k]}` : ''}" data-vtip="${esc(tip)}"></i>`;
  const out = []; let more = 0, moreN = 0;
  for (const sh of v.ours || []) {
    const k = slotOn(g.index, sh.instance);
    if (k < 0) { more += sh.mb + (sh.reserved_mb || 0); moreN++; continue; }
    if (sh.mb > 0) out.push(seg(sh.mb, '', k, `${sh.instance}: ${fmtG1(sh.mb)}`));
    if (sh.reserved_mb > 0) out.push(seg(sh.reserved_mb, ' res', k, `${sh.instance}: about ${fmtG1(sh.reserved_mb)} more while it loads`));
  }
  if (more > 0) out.push(seg(more, ' more', -1, `${moreN} more model${moreN > 1 ? 's' : ''}: ${fmtG1(more)}`));
  if (v.other_mb > 0) out.push(seg(v.other_mb, ' other', -1, v.per_process ? `Other processes: ${fmtG1(v.other_mb)}` : `In use: ${fmtG1(v.other_mb)} (which model uses what can't be read here)`));
  out.push(`<i class="vs free" data-vtip="Free: ${esc(fmtG1(v.free_mb))}"></i>`);
  const margin = v.margin_mb > 0 ? `<i class="vm" style="width:${Math.min(100, v.margin_mb / tot * 100).toFixed(2)}%" data-vtip="${esc(fmtG1(v.margin_mb))} margin, kept free when checking whether a model fits"></i>` : '';
  return `<div class="vbar${small ? ' sm' : ''}" role="img" aria-label="${esc(`GPU ${g.index}: ${fmtG1(g.mem_used_mb)} of ${fmtG1(tot)} used, ${fmtG1(v.free_mb)} free`)}">${out.join('')}${margin}</div>`;
}
function tenantsHtml(g, tenants) {
  const v = g.vram, share = n => ((v && v.ours) || []).find(sh => sh.instance === n);
  const chips = tenants.map(x => {
    const k = v ? slotOn(g.index, x.name) : -1, sh = share(x.name), mb = sh ? sh.mb : 0, st = x.state === 'running' ? '' : stateOf(x.state)[0].toLowerCase();
    const mark = v ? `<i class="sw${k < 0 ? ' more' : ''}"${k >= 0 ? ` style="--c:${VIZ[k]}"` : ''}></i>` : `<span class="dot" style="background:${stateOf(x.state)[1]}"></span>`;
    return `<span class="tenant" title="${esc(x.name)}: ${esc(stateOf(x.state)[0])}${mb ? `, ${fmtG1(mb)}` : ''}">${mark}<span>${esc(x.name)}</span>${mb ? `<b>${fmtG1(mb)}</b>` : ''}${v && st ? `<span class="t-st">${esc(st)}</span>` : ''}</span>`;
  });
  if (!chips.length) chips.push('<span class="idle">No model running</span>');
  if (v && v.per_process && v.other_mb >= 64) chips.push(`<span class="tenant" title="VRAM used by processes that aren't AI Hub's models"><i class="sw other"></i><span>Other</span><b>${fmtG1(v.other_mb)}</b></span>`);
  return chips.join('');
}
function hideVTip() { tip.classList.remove('show', 'vtip'); }
document.addEventListener('pointerover', e => {
  const el = e.target.closest('[data-vtip]'); if (!el) return;
  tip.textContent = el.dataset.vtip; tip.classList.add('show', 'vtip');
  const r = el.getBoundingClientRect();
  tip.style.left = Math.max(8, Math.min(r.left + r.width / 2 - tip.offsetWidth / 2, innerWidth - tip.offsetWidth - 8)) + 'px';
  tip.style.top = Math.max(8, r.top - tip.offsetHeight - 6) + 'px';
});
document.addEventListener('pointerout', e => { if (e.target.closest('[data-vtip]')) hideVTip(); });
document.addEventListener('scroll', hideVTip, { capture: true, passive: true });
$('#bays').addEventListener('scroll', e => {
  const el = e.currentTarget, w = el.firstElementChild ? el.firstElementChild.offsetWidth + 8 : 1;
  const idx = window.bayIdx = Math.min(S.gpus.length - 1, Math.round(el.scrollLeft / w));
  $$('#rack-dots i').forEach((d, i) => d.classList.toggle('on', i === idx));
}, { passive: true });

/* ===== instances: roster ===== */
const isReader = x => !!x && x.role === 'image_reader';
const isImageGen = x => !!x && x.role === 'image_gen';
const imageModels = () => (S.status && S.status.image_models) || [];
const imageInfo = name => imageModels().find(m => m.instance === name) || null;
/* editsWith says what an image model does with attached images: none, yes or only. */
const editsWith = name => (imageInfo(name) || {}).edit || 'yes';
const IMAGE_EDIT_TEXT = { none: 'Describe an image.', yes: 'Describe an image, or attach one and say what to change.', only: 'Attach an image, or press Edit on a picture, and say what to change.' };
const isTTS = x => !!x && x.role === 'tts';
const isDocModel = x => !!x && (x.role === 'doc_embedder' || x.role === 'doc_reranker');
/* noChat: models a chat can't pick (voices, Docs search models). */
const noChat = x => isTTS(x) || isDocModel(x);
const speechModels = () => (S.status && S.status.speech) || [];
const isEnhancer = x => !!x && x.role === 'prompt_enhancer';
const enhancerInfo = () => (S.status && S.status.prompt_enhancer) || null;
const enhances = x => !!x && (isEnhancer(x) || (enhancerInfo() || {}).instance === x.name);
const fileOnly = x => isReader(x) || isImageGen(x) || isTTS(x) || isEnhancer(x) || isDocModel(x);
const bootsWith = x => fileOnly(x) || !!(confOf(x.name) || {}).auto_start;
const odOn = () => !!(S.status && S.status.on_demand);
function rowSig(x) { const c = x.check || {}; return [x.state, x.model, x.port, (x.gpu_ids || []).join(','), bootsWith(x), x.role || '', enhances(x), x.last_error, S.lastLog[x.name] || '', x.load, stateView(x)[0], odOn(), x.preload ? 1 : 0, x.ram_pct == null ? '' : x.ram_pct, (x.warnings || []).join(';'), x.check ? 1 : 0, c.checking ? 1 : 0, c.error || '', (c.result || {}).at || ''].join('|'); }
/* checkRow is what the capability check found when the model first ran with
   these settings (admins): does it really use tools, see pictures, and how
   fast it writes; with Test again. */
const usesTools = r => !!r && r.tools.status === 'pass' && r.tools_stream.status === 'pass';
function checkRow(x) {
  const c = x.check; if (!c) return '';
  const r = c.result;
  const chip = (ok, yes, no, why) => `<span class="chip check ${ok ? 'ok' : 'bad'}"${why ? ` title="${esc(why)}"` : ''}>${ok ? '✓' : '✗'} ${ok ? yes : no}</span>`;
  let h = '';
  if (r) {
    if (r.answers.status === 'fail') h += chip(false, '', `Didn't answer`, r.answers.why);
    h += chip(usesTools(r), 'Uses tools', "Can't use tools", r.tools.why || r.tools_stream.why);
    if (r.vision.status !== 'skip') h += chip(r.vision.status === 'pass', 'Sees pictures', "Doesn't see pictures", r.vision.why);
    if (r.tok_s) h += `<span class="chip check" title="How fast it wrote in the test">${Math.round(r.tok_s)} tokens/s</span>`;
  }
  const note = c.checking ? 'Testing what it can do…' : !r ? `Not tested yet${c.error ? `: ${c.error}` : ''}` : '';
  const btn = `<button class="btn btn-sm btn-ghost" data-act="check"${c.checking || x.state !== 'running' ? ' disabled' : ''} title="${x.state === 'running' ? 'Ask it a few short questions again' : 'Start it to test it'}">${r ? 'Test again' : 'Test it'}</button>`;
  const warn = r && !usesTools(r) && r.answers.status === 'pass' ? `<div class="r-error r-warn">${icon('alert')}<span>It failed the tool test${r.tools.why || r.tools_stream.why ? ` (${esc(r.tools.why || r.tools_stream.why)})` : ''}: web search, Docs and MCP tools may not work with this model.</span></div>` : '';
  return `<div class="r-check">${h}${note ? `<span class="hint">${esc(note)}</span>` : ''}${btn}</div>${warn}`;
}
/* ramChip says how much of an on-request model's files the RAM tier holds
   (Settings > Keep models in RAM), so its next load reads RAM, not disk. */
function ramChip(x) {
  if (!x.ram_pct) return '';
  const p = x.ram_pct, full = p >= 95;
  return `<span class="chip ram${full ? ' on' : ''}" title="${full ? 'Its model files are in RAM: loading it again doesn\'t read the disk' : `${p}% of its model files are in RAM; the rest is read from disk when it loads`}">${full ? 'In RAM' : `In RAM ${p}%`}</span>`;
}
function rowHtml(x) {
  const pm = parseModel(x.model), st = x.state, live = st === 'running';
  const m = S.metrics[x.name], canStart = (st === 'stopped' || st === 'crashed') && !x.load_phase, zz = sleeping(x);
  const toggle = st === 'downloading'
    ? `<button class="icon-btn go" disabled title="Starts by itself once its model is downloaded" aria-label="Start ${esc(x.name)}">${icon('play', 'i')}</button>`
    : canStart
    ? `<button class="icon-btn go" data-act="start" title="${zz ? 'Load now' : 'Start'}" aria-label="${zz ? 'Load' : 'Start'} ${esc(x.name)}">${icon('play', 'i')}</button>`
    : `<button class="icon-btn halt" data-act="stop" title="${x.load_phase ? 'Stop loading' : 'Stop'}" aria-label="Stop ${esc(x.name)}">${icon('stop', 'i')}</button>`;
  const odTag = x.load === 'on_demand' ? (x.preload
    ? `<span class="reader-tag" title="${odOn() ? 'A home model: loads at boot and again once its GPUs have been free for a while; never unloads for being idle, but another model may unload it' : 'Set to load on request, which is off in Settings: it starts only by hand'}">${icon('pin', 'i')}Home model${odOn() ? '' : ' (off)'}</span>`
    : `<span class="reader-tag" title="${odOn() ? 'Loads when a chat or an API request needs it, and unloads after it has been idle for a while' : 'Set to load on request, which is off in Settings: it starts only by hand'}">${icon('moon', 'i')}On request${odOn() ? '' : ' (off)'}</span>`) : '';
  const log = S.lastLog[x.name];
  return `<div class="r-item" data-name="${esc(x.name)}" data-sig="${esc(rowSig(x))}" style="--stripe:${stateOf(st)[1]}">
    <div class="r-row">
      <div class="r-ident">
        <button class="r-name" data-act="logs" title="Open logs"><span>${esc(x.name)}</span><span class="r-port">:${x.port}</span></button>
        <div class="r-model" title="${esc(x.model)}"><span class="mname">${esc(pm.name)}</span>${pm.quant ? `<span class="chip quant">${esc(pm.quant)}</span>` : ''}</div>
        <span class="tag">${esc(pm.owner)}${bootsWith(x) ? `<span style="display:inline-flex;align-items:center;gap:4px;margin-left:8px" title="Starts when AI Hub starts">${icon('power', 'i')}Boot</span>` : ''}${isReader(x) ? `<span class="reader-tag" title="Describes attached images for models that can't see them. Set in Settings, Add-ons.">${icon('eye', 'i')}Image reader</span>` : ''}${isImageGen(x) ? `<span class="reader-tag" title="Makes images when it is picked in the chat. Set in Settings, Add-ons.">${icon('image', 'i')}Image generation</span>` : ''}${isTTS(x) ? `<span class="reader-tag" title="Reads chat replies aloud: press play under a reply. Set in Settings, Add-ons.">${icon('volume', 'i')}Text to speech</span>` : ''}${isDocModel(x) ? `<span class="reader-tag" title="${x.role === 'doc_embedder' ? 'Finds passages by meaning for Docs projects' : 'Orders the passages a Docs search found'}. Set in Settings, Add-ons.">${icon('search', 'i')}Docs search</span>` : ''}${enhances(x) ? `<span class="reader-tag" title="Expands short image prompts when you press Enhance in the chat. Set in Settings, Add-ons.">${icon('sparkle', 'i')}Prompt enhancer</span>` : ''}${odTag}</span>
      </div>
      <div class="r-gpus"><span class="m-label">GPUs</span><span class="chips">${(x.gpu_ids || []).map(g => `<span class="chip">GPU ${g}</span>`).join('')}${ramChip(x)}</span><span class="r-vram" data-f="vram"></span></div>
      <div class="r-state">${instPill(x)}<span class="meta" data-f="meta"></span></div>
      <div class="gen metric${live ? '' : ' dim'}"><span class="m-label">Generation</span><div><b data-f="g">–</b><small>t/s</small> <span data-f="busy"></span></div><div data-f="spark"></div></div>
      <div class="metric r-prompt${live ? '' : ' dim'}"><span class="m-label">Prompt</span><b data-f="p">–</b><small>t/s</small></div>
      <div class="kv"><span class="m-label">KV cache</span><span class="num" data-f="kv">–</span><span class="kv-bar"><i data-f="kvbar" style="width:0"></i></span></div>
      <div class="r-actions">
        ${toggle}
        <button class="icon-btn" data-act="restart" title="Restart" aria-label="Restart ${esc(x.name)}" ${canStart ? 'disabled' : ''}>${icon('restart', 'i')}</button>
        <button class="icon-btn" data-act="logs" title="Logs" aria-label="Logs for ${esc(x.name)}">${icon('term', 'i')}</button>
        <button class="icon-btn more" data-act="menu" title="More" aria-label="More actions for ${esc(x.name)}" aria-haspopup="menu">${icon('more', 'i')}</button>
      </div>
    </div>
    ${checkRow(x)}
    ${(x.warnings || []).map(w => `<div class="r-error r-warn">${icon('alert')}<span>${esc(w)}</span></div>`).join('')}
    ${x.last_error && st !== 'running' ? `<div class="r-error">${icon('alert')}<span>Last exit: <code>${esc(x.last_error)}</code>${log ? `. Log: <code>${esc(log)}</code>` : ''}</span><button class="btn btn-sm btn-ghost" data-act="logs" style="color:inherit">Open logs</button></div>` : ''}
  </div>`;
}
function fillRow(el, x) {
  const f = k => $(`[data-f="${k}"]`, el), m = S.metrics[x.name], h = S.hist[x.name];
  f('spark').innerHTML = spark(h ? h.h : [0, 0], Math.max(20, ...(h ? h.h : [0])));
  const live = x.state === 'running' && m;
  f('g').textContent = live ? m.predicted_tokens_sec.toFixed(1) : '–';
  f('p').textContent = live ? Math.round(m.prompt_tokens_sec) : '–';
  f('kv').textContent = live ? Math.round(m.kv_cache_usage * 100) + '%' : '–';
  f('kvbar').style.width = live ? (m.kv_cache_usage * 100) + '%' : '0';
  f('busy').innerHTML = live && m.requests_processing > 0 ? '<span class="busy-tag">Generating</span>' : '';
  const vh = vramCell(x); if (f('vram').innerHTML !== vh) f('vram').innerHTML = vh;
  const st = x.state;
  f('meta').textContent = x.load_phase ? odMeta(x)
    : st === 'running' && x.load === 'on_demand' && x.idle_for_sec != null && x.idle_for_sec >= 60 ? `Idle ${fmtSpan(x.idle_for_sec)}${x.unload_in_sec != null ? ` · unloads in ${fmtSpan(Math.max(60, x.unload_in_sec))}` : ''}`
    : st === 'running' && x.load === 'on_demand' && (x.inflight || x.waiting) ? `Up ${fmtDur(x.uptime_sec)}, ${plural(x.inflight, 'request')}${x.waiting ? ` · ${x.waiting} waiting` : ''}`
    : sleeping(x) ? `Loads when needed${aboutLoad(x)}`
    : st === 'running' ? `Up ${fmtDur(x.uptime_sec)}, ${x.restart_count} restart${x.restart_count === 1 ? '' : 's'}`
    : st === 'crashed' ? (x.oom ? 'Out of VRAM, not restarted' : x.restart_count ? `Gave up after ${x.restart_count} restart${x.restart_count === 1 ? '' : 's'}` : 'Exited')
    : st === 'stopped' ? (bootsWith(x) ? 'Starts at boot' : 'Manual start') : st === 'starting' ? 'Loading model'
    : st === 'downloading' && x.dl ? (x.dl.queued ? 'Waiting for another model\'s download' : `Downloading the model, ${fmtSize(x.dl.done_mb)} of ${fmtSize(x.dl.total_mb)}`) : '';
}
/* odMeta is a row's line while a load on request runs or waits: what it
   does now, and how many requests wait for it. */
function odMeta(x) {
  const w = x.waiting ? ` · ${x.waiting} waiting` : '';
  if (x.load_phase === 'loading' || x.state === 'starting') return `Loading${x.loading_eta_sec != null ? `, about ${fmtSpan(Math.max(1, x.loading_eta_sec))} left` : ''}${w}`;
  if (x.load_phase === 'making_room') return `Making room…${w}`;
  return (x.load_text ? x.load_text.charAt(0).toUpperCase() + x.load_text.slice(1) : 'Waiting') + w;
}
/* vramCell is a row's VRAM line: what a running model uses, or what a
   stopped one needs and whether that fits now. */
function vramCell(x) {
  const v = x.vram; if (!v) return '';
  const one = (x.gpu_ids || []).length === 1, src = VRAM_SRC[v.source] || '';
  const per = o => Object.entries(o || {}).map(([g, mb]) => `${fmtG1(mb)} on GPU ${g}`).join(', ');
  const st = x.state, warn = v.warning ? `<span class="fitwarn" title="${esc(v.warning)}">May not fit: see the log</span>` : '';
  if (st === 'running' || st === 'unhealthy' || st === 'starting') {
    const used = sumMB(v.used);
    if (used) return `<span title="${esc(`Uses ${per(v.used)}, read from the GPU driver`)}"><b>${fmtG1(used)}</b> in use</span>${warn}`;
    if (v.need) return `<span title="${esc(`Needs ${per(v.need)} (${src})`)}">needs ~${fmtG1(sumMB(v.need))}</span>${warn}`;
    return warn;
  }
  if (v.pending) return '<span>Checking VRAM…</span>';
  if (!v.need) return v.note ? `<span title="${esc(v.note)}">VRAM unknown</span>` : '';
  const tip = `Needs ${per(v.need)}: ${src}${v.note ? `. ${v.note}` : ''}`;
  let fit = '';
  if (v.fits === true) fit = `<span title="${esc(tip)}">fits${one ? `, ${fmtG1(sumMB(v.free))} free` : ''}</span>`;
  else if (v.fits === false) {
    const [g, mb] = Object.entries(v.short || {}).sort((a, b) => b[1] - a[1])[0] || [0, 0];
    fit = `<span class="short" title="${esc(`${tip}. Free now: ${per(v.free)}; ${fmtG1(v.margin_mb)} is kept free.`)}">${fmtG1(mb)} short${one ? '' : ` on GPU ${g}`}</span>`;
  }
  return `<span title="${esc(tip)}">needs <b>~${fmtG1(sumMB(v.need))}</b>${v.source === 'rough' ? ' (rough)' : ''}</span>${fit}`;
}
function renderRoster() {
  const root = $('#roster');
  if (!S.instances.length) {
    root.innerHTML = `<div class="empty">${icon('server', 'i')}<div>No instances yet. Add one to serve a model on your GPUs.</div><button class="btn btn-primary" data-empty-add>${icon('plus')}Add instance</button></div>`;
  } else {
    if (root.querySelector('.empty')) root.innerHTML = '';
    const want = S.instances.map(x => x.name);
    $$('.r-item', root).forEach(el => { if (!want.includes(el.dataset.name)) el.remove(); });
    S.instances.forEach((x, i) => {
      let el = $(`.r-item[data-name="${CSS.escape(x.name)}"]`, root);
      if (!el || el.dataset.sig !== rowSig(x)) {
        const tmp = document.createElement('div'); tmp.innerHTML = rowHtml(x); const fresh = tmp.firstElementChild;
        if (el) el.replaceWith(fresh); else root.appendChild(fresh);
        el = fresh;
      }
      if (root.children[i] !== el) root.insertBefore(el, root.children[i]);
      el.classList.toggle('selected', S.logFor === x.name);
      fillRow(el, x);
    });
  }
  $('.r-head').hidden = !S.instances.length; $$('[data-bulk], #bulk-menu-btn').forEach(b => b.disabled = !S.instances.length);
  const c = {}; S.instances.forEach(x => { const k = stateView(x)[1]; c[k] = (c[k] || 0) + 1; });
  $('#inst-summary').innerHTML = Object.keys(STATE).filter(k => c[k]).map(k => `<span class="pill st-${k}"><span class="dot"></span>${c[k]} ${STATE[k][0].toLowerCase()}</span>`).join('');
  $('#roster-sub').textContent = S.instances.length ? `${c.running || 0} of ${S.instances.length} running` : '';
}
async function act(name, a, force) {
  const x = byName(name);
  try {
    await api(`/api/instances/${encodeURIComponent(name)}/${a}${force ? '?force=1' : ''}`, { method: 'POST' });
    if (x) { x.state = a === 'stop' ? 'stopped' : a === 'start' ? 'starting' : 'restarting'; renderRoster(); }
    toast({ start: `Starting ${name}`, stop: `Stopped ${name}`, restart: `Restarting ${name}` }[a]);
  } catch (e) {
    // A start that won't fit in VRAM answers 409 with the numbers.
    let r = null; if (e.status === 409 && a === 'start' && !force) try { r = JSON.parse(e.message); } catch (_) {}
    if (r && r.need) {
      const gs = Object.keys(r.need), free = r.free || {};
      const text = `${name} needs ${gs.map(g => `${fmtG1(r.need[g])} on GPU ${g}`).join(' and ')}; ${gs.map(g => fmtG1(free[g] || 0)).join(' and ')} ${gs.length === 1 && (free[gs[0]] || 0) < 1.05 * GB ? 'is' : 'are'} free${r.margin_mb ? `, and ${fmtG1(r.margin_mb)} is kept free as a margin` : ''}.`;
      // An on-request model can have room made: idle on-request models on its GPUs are unloaded first.
      if (x && x.load === 'on_demand' && odOn()) {
        const pick = await confirmDlg(`Not enough VRAM for ${name}`, `${text} Make room unloads the idle on-request models on its GPUs, then loads it.`, 'Start anyway', 'Make room');
        if (pick === 'alt') return makeRoom(name);
        if (pick === true) return act(name, a, true);
        return;
      }
      if (await confirmDlg(`Not enough VRAM for ${name}`, `${text} Start anyway?`, 'Start anyway')) return act(name, a, true);
      return;
    }
    toastErr(`Couldn't ${a} ${name}`, e);
  }
  setTimeout(refresh, 600); setTimeout(refresh, 2500);
}
/* makeRoom unloads idle on-request models on the model's GPUs and loads it (POST start?make_room=1). */
async function makeRoom(name) {
  const x = byName(name);
  try {
    await api(`/api/instances/${encodeURIComponent(name)}/start?make_room=1`, { method: 'POST' });
    if (x) { x.state = 'starting'; renderRoster(); }
    toast(`Making room for ${name}`);
  } catch (e) {
    let msg = e.message; try { msg = JSON.parse(e.message).error || msg; } catch (_) {}
    toast(`Couldn't make room for ${name}: ${msg}`, true);
  }
  setTimeout(refresh, 600); setTimeout(refresh, 2500);
}
$('#roster').addEventListener('click', e => {
  if (e.target.closest('[data-empty-add]')) return openEditor();
  const b = e.target.closest('[data-act]'); if (!b) return;
  const name = b.closest('.r-item').dataset.name, a = b.dataset.act;
  if (a === 'logs') openLogs(name);
  else if (a === 'check') {
    b.disabled = true;
    api(`/api/instances/${encodeURIComponent(name)}/check`, { method: 'POST' }).then(() => { toast(`Testing ${name}…`); refresh(); }, er => { b.disabled = false; toastErr(`Couldn't test ${name}`, er); });
  }
  else if (a === 'menu' && fileOnly(byName(name))) openMenu(b, [
    ['link', 'Copy model id', () => copy(name, 'Model id copied')],
    ['sliders', 'Change in Settings', () => { go('config'); requestAnimationFrame(() => $('#s-docs').scrollIntoView({ behavior: 'smooth', block: 'start' })); }],
  ]);
  else if (a === 'menu') openMenu(b, [
    ['pencil', 'Edit', () => openEditor(name, 'edit')],
    ['copy', 'Clone', () => openEditor(name, 'clone')],
    ['link', 'Copy model id', () => copy(name, 'Model id copied')],
    null,
    ['trash', 'Delete instance', () => confirmDlg(`Delete ${name}?`, 'The instance is stopped and removed from config.yaml. The model file stays on disk.', 'Delete instance').then(async ok => {
      if (!ok) return;
      try { await api(`/api/config/instances/${encodeURIComponent(name)}`, { method: 'DELETE' }); toast(`Deleted ${name}`); } catch (er) { toastErr(`Couldn't delete ${name}`, er); }
      loadConfigs(); refresh();
    }), 'danger'],
  ]);
  else act(name, a);
});
async function bulk(a) {
  const n = S.instances.filter(x => x.state !== 'stopped' && x.state !== 'crashed').length;
  if (a === 'stop' && !(await confirmDlg(`Stop all ${n} running instance${n === 1 ? '' : 's'}?`, 'Anything connected to them, like editors or agents, loses its model until you start them again.', 'Stop all'))) return;
  try {
    const r = await api(`/api/instances/all/${a}`, { method: 'POST' }), sk = (r && r.skipped) || [];
    if (a === 'start' && sk.length) toast(`Started the rest. Not enough VRAM for ${sk.map(x => x.instance).join(', ')}: start ${sk.length === 1 ? 'it' : 'them'} one by one to override.`, true);
    else toast({ start: 'Starting all instances', stop: 'Stopped all instances', restart: 'Restarting all instances' }[a]);
  } catch (e) { toastErr('Bulk action failed', e); }
  setTimeout(refresh, 700); setTimeout(refresh, 2500);
}
$$('[data-bulk]').forEach(b => b.addEventListener('click', () => bulk(b.dataset.bulk)));
$('#bulk-menu-btn').addEventListener('click', e => openMenu(e.currentTarget, [['play', 'Start all', () => bulk('start')], ['restart', 'Restart all', () => bulk('restart')], null, ['stop', 'Stop all', () => bulk('stop'), 'danger']]));
async function loadConfigs() { try { S.configs = await api('/api/config/instances') || []; if (S.page === 'instances') renderRoster(); } catch (_) {} }

/* ===== instances: logs ===== */
let logTimer = null;
function logClass(l) {
  if (/\b(error|failed|fatal|abort|exiting)\b/i.test(l)) return 'l-err';
  if (/\bwarn(ing)?\b/i.test(l)) return 'l-warn';
  if (/listening on|model loaded|server is listening/i.test(l)) return 'l-ok';
  if (/tokens per second/.test(l)) return 'l-perf';
  return '';
}
async function renderLog() {
  const name = S.logFor; if (!name) return;
  let lines;
  try { lines = await api(`/api/instances/${encodeURIComponent(name)}/logs?n=${S.logLen}`); } catch (e) { $('#log').innerHTML = `<p class="empty" style="font-family:var(--font-sans)">${esc(e.message)}</p>`; return; }
  if (S.logFor !== name) return;
  const el = $('#log'), atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
  el.innerHTML = lines && lines.length ? lines.map(l => { const c = logClass(l), t = esc(l); return `<div class="${c}">${c === 'l-perf' ? t.replace(/([\d.]+ tokens per second)/, '<b>$1</b>') : t}</div>`; }).join('')
    : '<p class="empty" style="font-family:var(--font-sans)">No output yet. Start the instance to see its log here.</p>';
  if ($('#log-follow').checked || atBottom) el.scrollTop = el.scrollHeight;
}
function syncLogHead() {
  const x = byName(S.logFor); if (!x) return;
  $('#log-title').textContent = x.name;
  $('#log-sub').textContent = `Port ${x.port}, GPU ${(x.gpu_ids || []).join(' + ')}`;
  $('#log-pill').outerHTML = `<span class="pill st-${esc(x.state)}" id="log-pill"><span class="dot"></span>${esc(stateOf(x.state)[0])}</span>`;
  $('#log-restart').innerHTML = x.state === 'stopped' || x.state === 'crashed' ? `${icon('play')}Start` : `${icon('restart')}Restart`;
}
function openLogs(name) {
  S.logFor = name; $$('.r-item').forEach(r => r.classList.toggle('selected', r.dataset.name === name));
  syncLogHead(); $('#log').innerHTML = ''; renderLog(); openDrawer('#log-drawer');
  clearInterval(logTimer); logTimer = setInterval(() => { if (!S.logFor) return clearInterval(logTimer); if ($('#log-follow').checked && !document.hidden) renderLog(); }, 3000);
}
$$('[data-loglen]').forEach(b => b.addEventListener('click', () => { $$('[data-loglen]').forEach(o => o.setAttribute('aria-pressed', o === b)); S.logLen = +b.dataset.loglen; renderLog(); }));
$('#log-copy').addEventListener('click', () => copy($$('#log div').map(d => d.textContent).join('\n'), 'Log copied'));
$('#log-restart').addEventListener('click', () => { const x = byName(S.logFor); if (x) act(x.name, x.state === 'stopped' || x.state === 'crashed' ? 'start' : 'restart'); });

/* ===== instances: add / edit / clone ===== */
let editing = null;
function nextPort() { const ports = [...S.configs.map(x => x.port), ...S.instances.filter(fileOnly).map(x => x.port)], used = new Set([...ports, (S.status || {}).port]); let p = Math.max(9089, ...S.configs.map(x => x.port)) + 1; while (used.has(p)) p++; return p; }
async function openEditor(name, mode = 'add') {
  if (!S.models.length) await loadModels(true);
  if (!S.settings) await loadSettings(true);
  const c = name ? confOf(name) || (await loadConfigs(), confOf(name)) : null;
  editing = mode === 'edit' ? name : null;
  $('#ie-title').textContent = mode === 'edit' ? `Edit ${name}` : mode === 'clone' ? `Clone ${name}` : 'Add instance';
  $('#ie-sub').textContent = mode === 'edit' ? 'Saving restarts the instance if it is set to start at boot' : 'Runs one llama-server on the GPUs you pick';
  $('#ie-save').textContent = mode === 'edit' ? 'Save changes' : 'Add instance';
  const sel = $('#ie-model');
  sel.innerHTML = '<option value="">Choose a downloaded model</option>' + S.models.filter(m => !m.projector).map(m => { const pm = parseModel(m.path); return `<option value="${esc(m.path)}">${esc(pm.name || m.name)} ${esc(pm.quant)} (${fmtSize(m.size_mb)})</option>`; }).join('');
  if (c && c.model && ![...sel.options].some(o => o.value === c.model)) sel.insertAdjacentHTML('beforeend', `<option value="${esc(c.model)}">${esc(parseModel(c.model).name)} ${esc(parseModel(c.model).quant)}</option>`);
  const ids = S.gpus.length ? S.gpus.map(g => g.index) : (() => { const mx = Math.max(0, ...S.configs.flatMap(x => x.gpu_ids || [])); const n = S.gpuBackend === 'metal' ? 1 : Math.max(4, mx + 2); return Array.from({ length: n }, (_, i) => i); })();
  $('#ie-gpus').innerHTML = ids.map(i => { const g = S.gpus.find(y => y.index === i); return `<label class="gpu-opt"><input type="checkbox" value="${i}"><span><b>GPU ${i}</b><small>${g ? ((g.mem_total_mb - g.mem_used_mb) / GB).toFixed(1) + ' GB free' : S.gpuBackend === 'metal' ? 'Apple GPU' : 'Device ' + i}</small></span></label>`; }).join('');
  $('#ie-gpu-hint').hidden = ids.length < 2;
  $('#ie-name').value = c ? (mode === 'clone' ? c.name + '-copy' : c.name) : '';
  $('#ie-label').value = c && mode === 'edit' ? c.label || '' : '';
  $('#ie-port').value = c && mode === 'edit' ? c.port : nextPort();
  $('#ie-port-hint').textContent = mode === 'edit' ? '' : `Next free port is ${nextPort()}`;
  sel.value = c ? c.model : '';
  const pick = c ? c.gpu_ids : [S.gpus.length ? S.gpus.slice().sort((a, b) => a.mem_used_mb - b.mem_used_mb)[0].index : 0];
  $$('#ie-gpus input').forEach(i => i.checked = pick.includes(+i.value));
  $('#ie-load').value = c ? c.load || (c.auto_start ? 'always' : 'manual') : odOn() ? 'on_demand' : 'always'; // new models stay on, so after a restart the family can chat at once
  const gIdle = ((S.settings || {}).on_demand || {}).idle_unload, cIdle = c && c.idle_unload != null ? c.idle_unload : '';
  $('#ie-idle').innerHTML = `<option value="">Default (${esc(durSec(gIdle) === 0 ? 'never' : gIdle ? fmtSpan(durSec(gIdle)) : '30 min')})</option>` + idleOptions(cIdle);
  $('#ie-idle').value = cIdle === '' ? '' : idleValue(cIdle);
  loadHint();
  const s = S.settings || {};
  $('#ie-ngl').placeholder = `Server default (${s.ngl ?? 99})`; $('#ie-ctx').placeholder = `Server default (${s.context_length ?? ''})`;
  $('#ie-ctk').options[0].textContent = `Server default (${s.cache_type_k || 'f16'})`; $('#ie-ctv').options[0].textContent = `Server default (${s.cache_type_v || 'f16'})`;
  $('#ie-ngl').value = c && c.ngl != null ? c.ngl : ''; $('#ie-ctx').value = c && c.context_length != null ? c.context_length : '';
  $('#ie-ctk').value = (c && c.cache_type_k) || ''; $('#ie-ctv').value = (c && c.cache_type_v) || '';
  $('#ie-lm').options[0].textContent = `Server default (${s.load_mode && s.load_mode !== 'default' ? s.load_mode : "llama.cpp's own"})`;
  $('#ie-lm').value = (c && c.load_mode) || '';
  $('#ie-preload').checked = !!(c && c.preload); loadHint();
  $('#ie-over').open = !!(c && (c.ngl != null || c.context_length != null || c.cache_type_k || c.cache_type_v || c.load_mode)); overCount();
  editCarry = c ? { extra_args: c.extra_args, jinja: c.jinja } : null;
  $('#ie-err').hidden = true; $('#ie-check-out').hidden = true; openDrawer('#inst-drawer');
}
let editCarry = null;
function overCount() { const n = ['#ie-ngl', '#ie-ctx', '#ie-ctk', '#ie-ctv', '#ie-lm'].filter(s => $(s).value !== '').length; $('#ie-over-count').textContent = n ? `${n} override${n > 1 ? 's' : ''}` : 'Using server defaults'; }
['#ie-ngl', '#ie-ctx', '#ie-ctk', '#ie-ctv'].forEach(s => $(s).addEventListener('input', overCount));
$('#ie-lm').addEventListener('change', overCount);
$('#add-inst-btn').addEventListener('click', () => openEditor());
/* loadHint explains the editor's Loading choice, and shows the idle time only for on request. */
function loadHint() {
  const v = $('#ie-load').value;
  $('#ie-idle-f').hidden = v !== 'on_demand' || $('#ie-preload').checked;
  $('#ie-preload-f').hidden = v !== 'on_demand';
  $('#ie-load-hint').textContent = v === 'always' ? 'Starts when AI Hub starts and stays loaded, so everyone can chat with it right after a restart.'
    : v === 'manual' ? 'Starts only when you start it. Use this or On request for models that share GPUs, so they don\'t all launch at boot.'
    : odOn() ? 'Loads when a chat or an API request needs it, first unloading idle on-request models on its GPUs if it doesn\'t fit, and unloads after it has been idle. An on-request model unloads when idle however it was started.'
    : 'Load on request is off in Settings, so until it\'s on this model starts only when you start it.';
}
$('#ie-load').addEventListener('change', loadHint);
$('#ie-preload').addEventListener('change', loadHint);
function editorDraft() {
  const load = $('#ie-load').value;
  const p = { name: $('#ie-name').value.trim(), label: $('#ie-label').value.trim(), model: $('#ie-model').value, port: parseInt($('#ie-port').value, 10) || 0, gpu_ids: $$('#ie-gpus input:checked').map(c => +c.value), auto_start: load === 'always', load, idle_unload: $('#ie-idle').value || null };
  if ($('#ie-ngl').value !== '') p.ngl = parseInt($('#ie-ngl').value, 10);
  if ($('#ie-ctx').value !== '') p.context_length = parseInt($('#ie-ctx').value, 10);
  if ($('#ie-ctk').value) p.cache_type_k = $('#ie-ctk').value;
  if ($('#ie-ctv').value) p.cache_type_v = $('#ie-ctv').value;
  p.load_mode = $('#ie-lm').value;
  p.preload = load === 'on_demand' && $('#ie-preload').checked;
  if (editCarry) { if (editCarry.extra_args !== undefined) p.extra_args = editCarry.extra_args; if (editCarry.jinja !== undefined) p.jinja = editCarry.jinja; }
  return p;
}
/* Check VRAM runs llama-server's dry run for the draft (a few seconds). It is
   a button, not live: changing a field only marks the last answer stale. */
async function checkVRAM() {
  const out = $('#ie-check-out'), p = editorDraft(), btn = $('#ie-check');
  out.hidden = false; out.classList.remove('stale');
  if (!p.model) { out.innerHTML = '<span class="hint">Choose a model first.</span>'; return; }
  if (!p.gpu_ids.length) { out.innerHTML = '<span class="hint">Pick at least one GPU first.</span>'; return; }
  btn.disabled = true; out.innerHTML = '<span class="hint">Asking llama-server what this needs…</span>';
  try { out.innerHTML = checkHtml(await api(`/api/config/instances/check${editing ? '?instance=' + encodeURIComponent(editing) : ''}`, { method: 'POST', body: p })); }
  catch (e) { out.innerHTML = `<span class="bad">${esc(e.message)}</span>`; } finally { btn.disabled = false; }
}
function checkHtml(r) {
  if (!r.need) return `<span class="hint">${esc(r.pending ? 'Still estimating. Try again in a moment.' : r.note || "Couldn't tell what this model needs.")}</span>`;
  const gs = Object.keys(r.need).map(Number).sort((a, b) => a - b), bd = r.breakdown || {}, n = mb => mb == null ? '–' : (mb / GB).toFixed(1);
  const mm = gs.some(g => (bd[g] || {}).mmproj);
  const rows = gs.map(g => {
    const p = bd[g] || {}, free = (r.free || {})[g], after = free == null ? null : free - r.need[g];
    return `<tr><td>GPU ${g}</td><td class="num">${n(p.model == null ? null : p.model + (p.mmproj || 0))}</td><td class="num">${n(p.context)}</td><td class="num">${n(p.compute)}</td><td class="num"><b>${n(r.need[g])}</b></td><td class="num${after != null && after < r.margin_mb ? ' bad' : ''}">${n(after)}</td></tr>`;
  }).join('');
  const short = Object.entries(r.short || {}).map(([g, mb]) => `${fmtG1(mb)} short on GPU ${g}`).join(', ');
  const verdict = r.fits === true ? `<span class="good">Fits now</span>` : r.fits === false ? `<span class="bad">Doesn't fit now: ${esc(short)}</span>` : '<span class="hint">No GPU stats to compare with</span>';
  return `<div style="display:flex;justify-content:space-between;gap:4px 12px;flex-wrap:wrap">${verdict}<span class="hint">${esc(VRAM_SRC[r.source] || r.source || '')}</span></div>
    <div class="tbl-scroll"><table class="dtable"><thead><tr><th>GB</th><th class="num">Model${mm ? '*' : ''}</th><th class="num">Context</th><th class="num">Compute</th><th class="num">Total</th><th class="num">Free after</th></tr></thead><tbody>${rows}</tbody></table></div>
    <span class="hint">${mm ? '*With the vision projector. ' : ''}${r.margin_mb ? `Free after should stay above the ${fmtG1(r.margin_mb)} margin.` : ''}${r.source === 'rough' && r.note ? ` ${esc(r.note)}` : ''}</span>`;
}
$('#ie-check').addEventListener('click', checkVRAM);
$('#ie-form').addEventListener('input', e => { if (!e.target.closest('#ie-check')) $('#ie-check-out').classList.add('stale'); });
$('#ie-form').addEventListener('change', e => { if (!e.target.closest('#ie-check')) $('#ie-check-out').classList.add('stale'); });
$('#ie-form').addEventListener('submit', async e => {
  e.preventDefault();
  const showErr = m => { $('#ie-err-text').textContent = m; $('#ie-err').hidden = false; };
  const p = editorDraft();
  if (!p.name) return showErr('Give the instance a name.');
  if (!p.model) return showErr('Choose a model. Download one on the Models page if the list is empty.');
  if (!p.port) return showErr('Enter a port.');
  if (!p.gpu_ids.length) return showErr('Pick at least one GPU.');
  const btn = $('#ie-save'); btn.disabled = true;
  try {
    if (editing) await api(`/api/config/instances/${encodeURIComponent(editing)}`, { method: 'PUT', body: p });
    else await api('/api/config/instances', { method: 'POST', body: p });
    toast(editing ? `Saved ${p.name}` : `Added ${p.name}${p.auto_start ? ', starting it now' : p.load === 'on_demand' && odOn() ? ': it loads when a chat or an API request needs it' : ''}`);
    closeDrawer(); await loadConfigs(); refresh();
  } catch (er) { showErr(er.message); } finally { btn.disabled = false; }
});

/* ===== models ===== */
let pickedQuant = null;
async function loadModels(quiet) {
  try { const d = await api('/api/models'); S.models = d.models || []; S.disks = d.disks || []; S.cacheDir = d.cache_dir || ''; } catch (e) { if (!quiet) toastErr("Couldn't list models", e); }
  if (S.page === 'models') renderLib();
}
function usedBy(m) {
  return S.instances.filter(x => {
    if (x.model === m.path) return true;
    if (x.model.startsWith('/')) return false;
    const [repo, quant = ''] = x.model.split(':'), p = m.path.toLowerCase();
    return p.includes(repo.toLowerCase().replace('/', '_')) && (!quant || p.includes(quant.toLowerCase()));
  });
}
function renderLib() {
  $('#cache-dir').textContent = S.cacheDir || 'the llama.cpp cache';
  const q = $('#lib-filter').value.trim().toLowerCase(), total = S.models.reduce((a, m) => a + m.size_mb, 0);
  const dl = (S.disks || []).find(d => d.downloads);
  $('#disk-sum').textContent = (S.models.length ? `${fmtSize(total)} in ${S.models.length} file${S.models.length === 1 ? '' : 's'}` : 'No models downloaded yet') + (dl ? `, ${fmtSize(dl.free_mb)} free` : '');
  $('#lib-sub').textContent = `${S.models.length} file${S.models.length === 1 ? '' : 's'}`;
  renderDisks();
  const list = S.models.map((m, i) => ({ m, i })).filter(({ m }) => !q || m.name.toLowerCase().includes(q) || m.path.toLowerCase().includes(q));
  $('#lib').innerHTML = !S.models.length ? `<div class="empty">${icon('box', 'i')}<div>No models on disk yet. Download a GGUF from Hugging Face above.</div></div>`
    : list.length ? list.map(({ m, i }) => {
      const pm = parseModel(m.path), users = usedBy(m);
      return `<div class="lib-row">
        <div class="lib-main">
          <div class="lib-title"><span class="swatch" style="background:${SERIES[i % SERIES.length]}" aria-hidden="true"></span><span>${esc(pm.name || m.name)}</span>${pm.quant ? `<span class="chip quant">${esc(pm.quant)}</span>` : ''}${m.projector ? '<span class="chip accent">Vision projector</span>' : ''}${ramChip(m)}</div>
          <div class="lib-path" title="${esc(m.path)}"><bdi>${esc(m.path)}</bdi></div>
        </div>
        <div class="lib-size">${fmtSize(m.size_mb)}</div>
        <div class="lib-use">${users.map(x => `<span class="tenant"><span class="dot" style="background:${stateOf(x.state)[1]}"></span><span>${esc(x.name)}</span></span>`).join('')}</div>
        <button class="icon-btn halt lib-del" data-del="${i}" aria-label="Delete ${esc(m.name)}" title="Delete from disk">${icon('trash', 'i')}</button>
      </div>`;
    }).join('') : `<div class="empty">No model matches “${esc(q)}”.</div>`;
}
function renderDisks() {
  const disks = S.disks || [], el = $('#disks');
  el.hidden = !disks.length;
  el.innerHTML = disks.map((d, di) => {
    const pct = v => d.total_mb ? Math.max(0, v) / d.total_mb * 100 : 0;
    const used = Math.max(0, d.total_mb - d.free_mb), other = Math.max(0, used - d.models_mb), freePct = pct(d.free_mb);
    const low = freePct < 5 ? 'danger' : freePct < 10 ? 'warn' : '';
    const own = S.models.map((m, i) => ({ m, i })).filter(({ m }) => m.disk === di);
    const swatch = own.length ? `linear-gradient(90deg, ${own.slice(0, 3).map(({ i }, k, a) => `${SERIES[i % SERIES.length]} ${k / a.length * 100}% ${(k + 1) / a.length * 100}%`).join(', ')})` : 'var(--bg-elevated)';
    return `<div class="dsk">
      <div class="dsk-top">
        <span class="dsk-name">${icon('drive')}<span class="mono" title="Filesystem mounted at ${esc(d.mount)}">${esc(d.mount)}</span>${d.downloads && disks.length > 1 ? '<span class="chip">Downloads</span>' : ''}</span>
        <span class="dsk-free ${low}"><b>${fmtSize(d.free_mb)}</b> free of ${fmtSize(d.total_mb)}</span>
      </div>
      <div class="dbar" role="img" aria-label="${esc(`${fmtSize(d.models_mb)} models, ${fmtSize(other)} other files, ${fmtSize(d.free_mb)} free of ${fmtSize(d.total_mb)}`)}">${own.map(({ m, i }) => `<i class="m" style="width:${pct(m.size_mb).toFixed(3)}%;background:${SERIES[i % SERIES.length]}" title="${esc(m.name)}: ${fmtSize(m.size_mb)}"></i>`).join('')}<i class="o" style="width:${pct(other).toFixed(3)}%" title="Other files: ${fmtSize(other)}"></i></div>
      <div class="dsk-legend">
        <span><i class="sw" style="background:${swatch}"></i>Models <b>${fmtSize(d.models_mb)}</b></span>
        <span><i class="sw sw-o"></i>Other files <b>${fmtSize(other)}</b></span>
        <span><i class="sw sw-f"></i>Free <b>${fmtSize(d.free_mb)}</b></span>
        ${low && d.downloads ? `<span class="dsk-warn ${low}">${icon('alert')}Low on space, large downloads may fail</span>` : ''}
      </div>
    </div>`;
  }).join('');
}
$('#lib-filter').addEventListener('input', renderLib);
$('#lib').addEventListener('click', async e => {
  const b = e.target.closest('[data-del]'); if (!b) return;
  const m = S.models[+b.dataset.del], users = usedBy(m);
  const ok = await confirmDlg(`Delete ${m.name}?`, users.length ? `${users.map(u => u.name).join(' and ')} use${users.length === 1 ? 's' : ''} this file and won't start until you pick another model. ${fmtSize(m.size_mb)} is freed.` : `The file is removed from disk and ${fmtSize(m.size_mb)} is freed.`, 'Delete file');
  if (!ok) return;
  try { await api('/api/models?path=' + encodeURIComponent(m.path), { method: 'DELETE' }); toast(`Deleted ${m.name}`); } catch (er) { toastErr("Couldn't delete the file", er); }
  loadModels();
});
$('#dl-find').addEventListener('click', findQuants);
$('#dl-repo').addEventListener('keydown', e => { if (e.key === 'Enter') findQuants(); });
async function findQuants() {
  const repo = $('#dl-repo').value.trim().replace(/^https?:\/\/huggingface\.co\//, '').replace(/\/+$/, '');
  $('#dl-repo').value = repo;
  if (!/^[\w.-]+\/[\w.-]+$/.test(repo)) { $('#quants').innerHTML = `<span class="hint" style="color:var(--danger)">Use the owner/name form, for example unsloth/Qwen3-0.6B-GGUF.</span>`; return; }
  $('#dl-find').disabled = true; $('#quants').innerHTML = '<span class="hint">Looking up files on Hugging Face…</span>';
  try {
    const qs = await api('/api/models/quants?repo=' + encodeURIComponent(repo)) || [];
    if (!qs.length) { $('#quants').innerHTML = '<span class="hint">No GGUF files found in that repository.</span>'; pickedQuant = null; renderJob(); return; }
    $('#quants').innerHTML = qs.map(q => `<button class="quant-opt" aria-pressed="false" data-q="${esc(q)}">${esc(q)}</button>`).join('');
    pickQuant(qs.find(q => /^Q4_K_M$/i.test(q)) || qs[0]);
  } catch (e) { $('#quants').innerHTML = `<span class="hint" style="color:var(--danger)">${esc(e.message)}</span>`; }
  finally { $('#dl-find').disabled = false; }
}
function pickQuant(q) { pickedQuant = q; $$('.quant-opt').forEach(b => b.setAttribute('aria-pressed', b.dataset.q === q)); renderJob(); }
$('#quants').addEventListener('click', e => { const b = e.target.closest('[data-q]'); if (b) pickQuant(b.dataset.q); });
$('#dl-start').addEventListener('click', async () => {
  const repo = $('#dl-repo').value.trim(); if (!repo || !pickedQuant) return;
  try { await api('/api/models/download', { method: 'POST', body: { repo, quant: pickedQuant } }); toast(`Downloading ${repo}:${pickedQuant}`); pollDownload(); } catch (e) { toastErr("Couldn't start the download", e); }
});
$('#job-stop').addEventListener('click', async () => { try { await api('/api/models/download/stop', { method: 'POST' }); } catch (e) { toastErr("Couldn't stop the download", e); } pollDownload(); });
$('#job-log-btn').addEventListener('click', e => { const open = $('#job-log').hidden; $('#job-log').hidden = !open; e.currentTarget.textContent = open ? 'Hide log' : 'Show log'; e.currentTarget.setAttribute('aria-expanded', open); });
let dlTimer = null, dlWasActive = false;
async function pollDownload() {
  clearTimeout(dlTimer);
  try { S.dl = await api('/api/models/download/status'); } catch (_) {}
  renderJob();
  const active = S.dl && S.dl.active;
  if (dlWasActive && !active) {
    loadModels(true); loadRec(); loadConfigs(); refresh();
    const last = ((S.dl && S.dl.logs) || []).slice(-2).join(' ');
    if (S.dl && S.dl.status === 'done') toast(/is ready: open the chat/.test(last) ? 'The model is ready: open the chat' : `Downloaded ${S.dl.repo}:${S.dl.quant}`);
    if (S.dl && S.dl.status === 'failed') toast(`Not set up: ${((S.dl.logs || []).slice(-1)[0] || S.dl.repo)}`, true);
  }
  dlWasActive = !!active;
  if (active) dlTimer = setTimeout(pollDownload, 2000);
}
/* Model library: every chat model Unsloth publishes as GGUF, grouped by
   family and fitted to this machine in each quality; the three recommended
   for it; one click downloads a model (pinned, checked) and sets it up as an
   Always-on instance. The download shows at the top of the page. */
let REC = null;
const CAT = { q: '', f: new Set(['fits']), sort: 'popular', more: false, sel: {}, quant: {} };
async function loadRec() {
  if (!admin()) return;
  try { REC = await api('/api/catalog'); } catch (_) { return; }
  REC.fams = catFamilies(REC.models || []);
  renderRec();
}
function catFamilies(models) {
  const by = new Map();
  for (const m of models) {
    const k = m.maker + '|' + m.family;
    let f = by.get(k);
    if (!f) { f = { name: m.family, maker: m.maker, models: [], downloads: 0, created: '' }; by.set(k, f); }
    f.models.push(m); f.downloads += m.downloads; if (m.created > f.created) f.created = m.created;
  }
  const out = [...by.values()];
  out.forEach((f, i) => {
    f.i = i;
    f.models.sort((a, b) => a.params_b - b.params_b || a.name.length - b.name.length || a.name.localeCompare(b.name));
    f.fits = f.models.some(m => m.best);
    f.text = (f.name + ' ' + f.maker + ' ' + f.models.map(m => m.name).join(' ')).toLowerCase();
  });
  return out;
}
const fmtFile = b => fmtSize(b / 1048576);
const bestVariant = m => m.variants.find(v => v.quant === m.best);
// fitOf: ok (fits with room at 4-bit or better, answers at a good pace),
// tight (only at a short context or a lower quality, or slowly), or no.
const LOW_BITS = ['1-bit', '2-bit', '3-bit'];
function fitOf(m) {
  const v = bestVariant(m);
  return !v ? 'no' : v.comfortable && m.fast && !LOW_BITS.includes(v.bits) ? 'ok' : 'tight';
}
function sizeLabel(m) { return m.size_label || (m.params_b ? (m.params_b >= 1 ? +m.params_b.toFixed(1) : Math.round(m.params_b * 1000) + 'M') + (m.params_b >= 1 ? 'B' : '') : m.name); }
function capsHtml(m) {
  const t = [];
  if (m.vision) t.push(['vision', 'Sees images', 'Looks at pictures you attach']);
  if (m.thinking) t.push(['think', 'Thinks first', 'Can reason step by step before it answers']);
  if (m.tools) t.push(['', 'Uses tools', 'Can search the web and use AI Hub\'s tools']);
  if (m.code) t.push(['code', 'Code', 'Made for programming']);
  if (m.moe) t.push(['', 'Fast for its size', 'A mixture of experts: it uses only part of itself for each word']);
  if (m.context_length >= 131072) t.push(['', `${kctx(m.context_length)} context`, 'The most text it can keep in mind at once, in tokens']);
  return t.map(([c, l, h]) => `<span class="cap ${c}" title="${esc(h)}">${esc(l)}</span>`).join('');
}
function licHtml(m) {
  if (!m.license) return '';
  return m.commercial ? `<span class="hint" title="The model's own licence">${esc(m.license)}</span>`
    : `<a class="cap warn" href="${esc(m.url)}" target="_blank" rel="noopener" title="Its licence (${esc(m.license)}) may limit business use: read it on the model's page">Check the licence before business use</a>`;
}
function installBtn(m, v, primary) {
  const busy = REC && REC.busy;
  if (v.instance) return `<a class="btn" href="#chat">Open chat</a><span class="hint">Set up as ${esc(v.instance)}</span>`;
  if (!v.fits) return '<span class="hint">Too big for this machine</span>';
  return `<button class="btn${primary ? ' btn-primary' : ''}" data-install="${esc(m.id)}" data-quant="${esc(v.quant)}"${busy ? ' disabled title="One download at a time"' : ''}>${icon('download', 'i i-sm')}${v.downloaded ? 'Set up' : 'Download and set up'}</button>`;
}
function recCard(m, best) {
  const v = bestVariant(m) || m.variants[0];
  return `<div class="rec-card${best ? ' best' : ''}">
    ${best ? '<span class="rec-badge">Best for this machine</span>' : ''}
    <div class="rec-title">${esc(m.name)}</div>
    <div class="rec-sub">${esc(m.maker)} · ${esc(v.bits)} · ${esc(fmtFile(v.size_bytes))} download${v.parts ? ` in ${v.parts} files` : ''}</div>
    <div class="caps">${capsHtml(m)}</div>
    <p class="hint">${esc(m.reason || '')}</p>
    <div class="rec-act">${installBtn(m, v, best)}${licHtml(m)}</div></div>`;
}
function famHue(s) { let h = 0; for (const c of s) h = (h * 31 + c.charCodeAt(0)) % 360; return h; }
// famDefault: the biggest size that fits well (the plain one of same-sized
// variants), else the biggest that fits at all, else the smallest.
function famDefault(f) {
  const ok = f.models.filter(m => m.best), good = ok.filter(m => fitOf(m) === 'ok'), from = good.length ? good : ok;
  if (!from.length) return f.models[0].id;
  const top = Math.max(...from.map(m => m.params_b));
  return from.find(m => m.params_b === top).id;
}
function famCard(f) {
  const m = f.models.find(x => x.id === CAT.sel[f.i]) || f.models.find(x => x.id === famDefault(f));
  const v = m.variants.find(x => x.quant === CAT.quant[m.id]) || bestVariant(m) || m.variants[0];
  const sizes = f.models.length > 1 ? `<div class="fam-sizes" role="group" aria-label="Size">${f.models.map(x =>
    `<button type="button" class="size ${fitOf(x)}" data-size="${esc(x.id)}" aria-pressed="${x.id === m.id}" title="${esc(x.name)}: ${fitOf(x) === 'no' ? 'too big for this machine' : fitOf(x) === 'ok' ? 'fits' : 'only just fits, or slow here'}">${esc(sizeLabel(x))}</button>`).join('')}</div>` : '';
  const hw = REC.hardware;
  const fit = !v.fits ? `Too big for this machine: a model may use about ${hw.capacity_gb} GB here.`
    : `Needs about ${Math.ceil(v.required_gb)} GB at a ${kctx(v.context)} context${v.comfortable ? '' : ', a short one: it only just fits'}.${v.quant === m.best && !m.fast ? ' It may answer slowly on this machine.' : ''}`;
  const opts = m.variants.map(x => `<option value="${esc(x.quant)}"${x.quant === v.quant ? ' selected' : ''}${x.fits ? '' : ' disabled'}>${esc(x.bits)} · ${esc(fmtFile(x.size_bytes))}${x.quant === m.best ? ' · suggested' : ''}${x.fits ? '' : ' · too big'}</option>`).join('');
  return `<article class="fam" data-fam="${f.i}">
    <div class="fam-head"><span class="fam-mark" style="--h:${famHue(f.maker)}" aria-hidden="true">${esc((f.maker || '?')[0])}</span>
      <div class="fam-id"><div class="fam-name">${esc(f.name)}</div><div class="fam-maker">${esc(f.maker)}</div></div>
      <span class="fam-pop" title="Downloads from Hugging Face in the 30 days before ${esc(REC.source.fetched)}">${icon('download', 'i i-sm')}${fmtCount(f.downloads)}</span></div>
    ${sizes}
    <div class="caps">${capsHtml(m)}</div>
    <div class="fam-pick">
      <div class="fam-line"><b>${esc(m.name)}</b> <span class="hint">· ${esc(v.quant)}${v.parts ? ` · ${v.parts} files` : ''}</span></div>
      <div class="hint">${esc(fit)}</div>
      <div class="fam-act">${installBtn(m, v, false)}
        <select class="input fam-q" data-q="${esc(m.id)}" aria-label="Quality of ${esc(m.name)}">${opts}</select>
        <a class="icon-btn outlined" href="${esc(m.url)}" target="_blank" rel="noopener" title="Model card on Hugging Face" aria-label="Model card of ${esc(m.name)} on Hugging Face">${icon('link', 'i i-sm')}</a></div>
      ${m.commercial ? '' : licHtml(m)}
    </div></article>`;
}
function catShown() {
  const q = CAT.q.trim().toLowerCase(), f = CAT.f;
  let list = REC.fams.filter(x => (!q || q.split(/\s+/).every(w => x.text.includes(w)))
    && (!f.has('fits') || x.fits)
    && (!f.has('vision') || x.models.some(m => m.vision))
    && (!f.has('thinking') || x.models.some(m => m.thinking))
    && (!f.has('code') || x.models.some(m => m.code)));
  const by = { popular: (a, b) => b.downloads - a.downloads, new: (a, b) => b.created.localeCompare(a.created) || b.downloads - a.downloads, name: (a, b) => a.name.localeCompare(b.name) };
  return list.sort(by[CAT.sort] || by.popular);
}
function renderCat() {
  if (!REC || !REC.fams) return;
  const shown = catShown(), cap = CAT.more ? shown.length : 24;
  $('#cat-all').innerHTML = shown.slice(0, cap).map(famCard).join('') || '<p class="hint">No model matches. Clear the search or the filters.</p>';
  $('#cat-count').textContent = `${shown.length} of ${REC.fams.length} families, ${REC.models.length} models`;
  const more = $('#cat-more');
  more.hidden = shown.length <= 24;
  more.textContent = CAT.more ? 'Show fewer' : `Show all ${shown.length}`;
}
function renderRec() {
  const r = REC; if (!r) return;
  $('#rec-panel').hidden = false; $('#cat').hidden = false;
  const h = r.hardware, g = (h.gpus || [])[0];
  $('#rec-hw').textContent = h.class === 'unified' ? `A Mac with ${h.ram_gb} GB` : h.class === 'cpu' ? `No graphics card found · ${h.ram_gb} GB RAM` : `${g ? g.name : 'Graphics card'} · about ${h.capacity_gb} GB for a model`;
  $('#rec-list').innerHTML = r.picks.length ? r.picks.map((m, i) => recCard(m, i === 0)).join('')
    : '<p class="hint">Nothing in the list fits this machine with room to spare. The models below marked as fitting still run, with a shorter context.</p>';
  const fits = r.fams.filter(f => f.fits), pop = [...(fits.length >= 6 ? fits : r.fams)].sort((a, b) => b.downloads - a.downloads).slice(0, 6);
  $('#cat-popular').innerHTML = pop.map(famCard).join('');
  $('#cat-pop-sub').textContent = `Most downloaded from ${r.source.provider} on Hugging Face in the last 30 days${fits.length >= 6 ? ', of those that fit here' : ''}`;
  $('#rec-source').innerHTML = `Every chat model <a href="${esc(r.source.url)}" target="_blank" rel="noopener">${esc(r.source.provider)}</a> publishes as GGUF, as of ${esc(r.source.fetched)}. Each file is checked against its pinned SHA-256 after downloading. Each model has its own licence, separate from AI Hub's: read its model card before using it in a business. For any other repo, use <b>Other repos</b>.`;
  renderCat();
}
function famRedraw(card) {
  const f = REC.fams[+card.dataset.fam];
  document.querySelectorAll(`.fam[data-fam="${f.i}"]`).forEach(el => { el.outerHTML = famCard(f); });
}
$('#page-models').addEventListener('click', async e => {
  const size = e.target.closest('[data-size]');
  if (size) { CAT.sel[+size.closest('.fam').dataset.fam] = size.dataset.size; famRedraw(size.closest('.fam')); return; }
  const filt = e.target.closest('.filt');
  if (filt) {
    const k = filt.dataset.f, on = !CAT.f.has(k);
    on ? CAT.f.add(k) : CAT.f.delete(k); filt.setAttribute('aria-pressed', on); CAT.more = false; renderCat(); return;
  }
  if (e.target.closest('#cat-more')) { CAT.more = !CAT.more; renderCat(); return; }
  const view = e.target.closest('#models-view [data-v]');
  if (view) { modelsView(view.dataset.v); return; }
  const b = e.target.closest('[data-install]'); if (!b) return;
  b.disabled = true;
  try {
    const r = await api('/api/catalog/install', { method: 'POST', body: { id: b.dataset.install, quant: b.dataset.quant } });
    toast(`Downloading ${r.model}; it starts as ${r.instance} when it's in`);
    REC.busy = true; renderRec(); pollDownload();
    $('#job').scrollIntoView({ block: 'nearest', behavior: 'smooth' });
  } catch (er) { b.disabled = false; toastErr("Couldn't set it up", er); }
});
$('#page-models').addEventListener('change', e => {
  const q = e.target.closest('.fam-q');
  if (q) { CAT.quant[q.dataset.q] = q.value; famRedraw(q.closest('.fam')); return; }
  if (e.target.id === 'cat-sort') { CAT.sort = e.target.value; renderCat(); }
});
$('#cat-q').addEventListener('input', e => { CAT.q = e.target.value; CAT.more = false; renderCat(); });
// The Models page's views: the library, what's on disk, other repos.
function modelsView(v) {
  if (!['library', 'disk', 'hf'].includes(v)) v = 'library';
  pref('aihub-models-view', v);
  document.querySelectorAll('#models-view [data-v]').forEach(b => b.setAttribute('aria-pressed', b.dataset.v === v));
  document.querySelectorAll('#page-models [data-view]').forEach(el => { el.hidden = el.dataset.view !== v; });
}
modelsView(pref('aihub-models-view'));
function renderJob() {
  const d = S.dl, job = $('#job'), active = !!(d && d.active);
  $('#nav-dl-dot').hidden = $('#tab-dl-dot').hidden = !active;
  $('#dl-start').disabled = active || !pickedQuant;
  $('#dl-start-lbl').textContent = active ? 'One download at a time' : pickedQuant ? `Download ${pickedQuant}` : 'Download';
  if (!d || !d.status) { job.hidden = true; return; }
  job.hidden = false;
  $('#job-name').textContent = d.repo + (d.quant ? ':' + d.quant : '');
  const label = { downloading: 'Downloading', done: 'Done', stopped: 'Stopped', failed: 'Failed' }[d.status] || d.status;
  $('#job-pill').className = `pill st-${d.status}`; $('#job-pill').lastElementChild.textContent = label;
  const logs = d.logs || [];
  let pct = d.status === 'done' ? 100 : 0, bytes = '';
  for (let i = logs.length - 1; i >= 0; i--) { const m = logs[i].match(/(\d+)\/(\d+) MB \((\d+)%\)/); if (m) { pct = d.status === 'done' ? 100 : +m[3]; bytes = d.status === 'done' ? `${fmtSize(+m[2])} downloaded` : `${fmtSize(+m[1])} of ${fmtSize(+m[2])} (${pct}%)`; break; } }
  $('#job-progress').className = 'progress' + (d.status === 'done' ? ' done' : ''); $('#job-progress i').style.width = pct + '%';
  $('#job-bytes').textContent = bytes || (d.status === 'done' ? 'Finished' : d.status === 'downloading' ? 'Starting…' : '');
  const el = !d.elapsed ? '' : /^0m$/.test(d.elapsed) ? 'under a minute' : d.elapsed;
  $('#job-elapsed').textContent = el ? (active ? `${el.charAt(0).toUpperCase() + el.slice(1)} elapsed` : `Took ${el}`) : '';
  $('#job-stop').hidden = !active;
  const log = $('#job-log'); log.textContent = logs.slice(-50).join('\n'); log.scrollTop = log.scrollHeight;
}

/* ===== settings ===== */
const SET_FIELDS = [['s-delay', 'restart_delay'], ['s-max', 'max_restarts', 'int'], ['s-hc', 'health_check_interval'], ['s-vmargin', 'vram_margin_mb', 'int'], ['s-host', 'host'], ['s-ctx', 'context_length', 'int'],
  ['s-ngl', 'ngl', 'int'], ['s-mg', 'main_gpu', 'int'], ['s-ctk', 'cache_type_k'], ['s-ctv', 'cache_type_v'], ['s-extra', 'extra_args_line'], ['s-defmodel', 'default_model'], ['s-lm', 'load_mode']];
let setInit = null;
/* apiKeys is the keys as the form has them. A saved key goes back by its key_id
   (Settings shows it shortened), so AI Hub keeps its value. */
const apiKeys = () => $$('#s-keys .key-row').map(r => ({ key_id: r.dataset.kid || undefined, name: $('.key-name', r).value.trim(), key: r.dataset.kid ? '' : $('.key-val', r).value.trim(), rpm: parseInt($('.key-rpm', r).value, 10) || 0, concurrent: parseInt($('.key-conc', r).value, 10) || 0,
  models: $$('.key-model[aria-pressed="true"]', r).map(b => b.dataset.m), expires: $('.key-exp', r).value.trim(), daily_tokens: parseCount($('.key-daily', r).value) })).filter(k => k.key || k.key_id);
const fmtCount = n => n >= 1e6 ? (n / 1e6).toFixed(1).replace(/\.0$/, '') + 'M' : n >= 1e4 ? Math.round(n / 1e3) + 'k' : n >= 1e3 ? (n / 1e3).toFixed(1).replace(/\.0$/, '') + 'k' : String(n);
/* parseCount reads a count typed as 2000000, 2,000,000, 2M or 500k; empty is 0, anything else NaN. */
function parseCount(v) {
  v = String(v).replace(/[\s,_]/g, '');
  if (!v) return 0;
  const m = v.match(/^(\d+(?:\.\d+)?)([kmb]?)$/i);
  return m ? Math.round(parseFloat(m[1]) * ({ k: 1e3, m: 1e6, b: 1e9 }[m[2].toLowerCase()] || 1)) : NaN;
}
const capText = n => !n ? '0' : n >= 1e9 && n % 1e8 === 0 ? n / 1e9 + 'B' : n >= 1e6 && n % 1e5 === 0 ? n / 1e6 + 'M' : n >= 1e3 && n % 100 === 0 ? n / 1e3 + 'k' : String(n);
// keyUse is a key's usage from the last settings load, found by its key_id so edits and removals above it don't shift it: [text, over its daily cap].
function keyUse(kid, key) {
  const s = S.settings || {}, i = kid ? (s.api_keys || []).findIndex(k => k.key_id === kid) : -1, u = i >= 0 && (s.api_usage || [])[i];
  if (!kid && !key) return ['', false];
  if (i < 0) return ['New: save settings to use it', false];
  const cap = s.api_keys[i].daily_tokens || 0, day = (u && u.today) || {}, used = (day.input_tokens || 0) + (day.output_tokens || 0);
  if (!u || !u.month || !u.month.requests) return [cap ? `Not used yet · 0 of ${capText(cap)} tokens today` : 'Not used yet', false];
  const tok = c => fmtCount((c.input_tokens || 0) + (c.output_tokens || 0));
  const ago = u.last_used ? relTime(u.last_used * 1000) : '', last = !ago ? '' : /^\d+[mhd]$/.test(ago) ? `, last ${ago} ago` : `, last on ${ago}`;
  const today = cap ? `${fmtCount(used)} of ${capText(cap)} tokens${used >= cap ? ' (limit reached)' : ''}` : `${tok(day)} tokens`;
  return [`Today ${fmtCount(day.requests || 0)} req, ${today} · 30 days ${fmtCount(u.month.requests)} req, ${tok(u.month)} tokens${last}`, cap > 0 && used >= cap];
}
const isDay = v => /^\d{4}-\d{2}-\d{2}$/.test(v);
const localDay = d => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
/* expiredOn: a key expires at the end of its date (or at its RFC 3339 time). */
function expiredOn(v) {
  if (!v) return false;
  if (isDay(v)) return v < localDay(new Date());
  const t = Date.parse(v);
  return !isNaN(t) && t <= Date.now();
}
/* globRe turns a path.Match pattern (* ? [...]) into a case-insensitive RegExp. */
function globRe(p) {
  let re = '';
  for (let i = 0; i < p.length; i++) {
    const c = p[i];
    if (c === '*') re += '[^/]*';
    else if (c === '?') re += '[^/]';
    else if (c === '\\' && i + 1 < p.length) re += p[++i].replace(/[.*+?^${}()|[\]\\/-]/g, '\\$&');
    else if (c === '[') { const j = p.indexOf(']', i + 1); if (j <= i + 1) return null; re += '[' + p.slice(i + 1, j) + ']'; i = j; }
    else re += c.replace(/[.*+?^${}()|[\]\\/-]/g, '\\$&');
  }
  try { return new RegExp('^' + re + '$', 'i'); } catch (_) { return null; }
}
const isGlob = m => /[*?[\\]/.test(m);
const instNames = () => S.instances.map(x => x.name);
function keyModelChip(m, on, extra) {
  return `<button type="button" class="key-model${extra ? ' extra' : ''}" data-m="${esc(m)}" aria-pressed="${on}"${extra ? ` aria-label="${esc(m)}: remove"` : ''}><span>${esc(m)}</span>${extra ? icon('x') : ''}</button>`;
}
function keyRow(k) {
  const names = instNames(), sel = k.models || [], exp = k.expires || '', [use, over] = keyUse(k.key_id, k.key), saved = !!k.key_id;
  const extra = sel.filter(m => !names.some(n => n.toLowerCase() === m.toLowerCase()));
  const on = n => sel.some(m => m.toLowerCase() === n.toLowerCase());
  const expIn = !exp || isDay(exp) ? `<input type="date" class="input key-exp" value="${esc(exp)}" aria-label="Expires on">`
    : `<input class="input mono key-exp" value="${esc(exp)}" aria-label="Expires at" spellcheck="false" autocomplete="off">`;
  // A saved key shows only its start and end: AI Hub never sends it whole again.
  return `<div class="key-row"${saved ? ` data-kid="${esc(k.key_id)}"` : ''}>
    <div class="key-top">
      <input class="input key-name" maxlength="64" placeholder="Name: who uses it" aria-label="Key name" value="${esc(k.name || '')}" spellcheck="false" autocomplete="off">
      <input class="input mono key-val" placeholder="sk-…" aria-label="Key" value="${esc(k.key || '')}" spellcheck="false" autocomplete="off"${saved ? ' readonly title="Saved keys show only their start and end. To give someone a key again, generate a new one."' : ''}>
      ${saved ? '' : `<button class="icon-btn" type="button" data-copykey aria-label="Copy key" title="Copy key">${icon('copy')}</button>`}
      <button class="icon-btn" type="button" data-delkey aria-label="Remove key" title="Remove key">${icon('trash')}</button>
    </div>
    <div class="key-bottom">
      <label class="key-lim"><input class="input num key-rpm" inputmode="numeric" value="${esc(k.rpm || 0)}" aria-label="Requests per minute"><span>per minute</span></label>
      <label class="key-lim"><input class="input num key-conc" inputmode="numeric" value="${esc(k.concurrent || 0)}" aria-label="Requests at the same time"><span>at once</span></label>
      <label class="key-lim"><input class="input num key-daily" inputmode="numeric" value="${esc(capText(k.daily_tokens || 0))}" aria-label="Tokens a day (input and output)" title="Input and output tokens a day, such as 2M or 500k; 0 means no limit"><span>tokens a day</span></label>
      <span class="key-lim key-exp-wrap"><span>expires</span>${expIn}<button class="icon-btn key-exp-clr" type="button" data-clrexp aria-label="Never expires" title="Never expires"${exp ? '' : ' hidden'}>${icon('x')}</button><span class="key-expired"${expiredOn(exp) ? '' : ' hidden'}>Expired</span></span>
    </div>
    <div class="key-models" role="group" aria-label="Models this key may use">
      <span class="key-models-label">Models</span><span class="key-any">Any</span>${names.map(n => keyModelChip(n, on(n), false)).join('')}${extra.map(m => keyModelChip(m, true, true)).join('')}
      <input class="input mono key-pat" placeholder="+ name or pattern" aria-label="Add a model name or a pattern such as qwen*" spellcheck="false" autocomplete="off">
    </div>
    <span class="hint key-use${over ? ' over' : ''}">${esc(use)}</span>
  </div>`;
}
/* syncKeyRow shows what a key row's picks mean: "Any" with none, models a pattern lets in, names and patterns no model has yet, and expiry. */
function syncKeyRow(r) {
  const picked = $$('.key-model[aria-pressed="true"]', r), names = instNames();
  const pats = picked.map(b => b.dataset.m).filter(isGlob).map(p => [p, globRe(p)]);
  $('.key-any', r).hidden = picked.length > 0;
  $$('.key-model:not(.extra)', r).forEach(b => {
    const via = b.getAttribute('aria-pressed') !== 'true' && pats.find(([, re]) => re && re.test(b.dataset.m));
    b.classList.toggle('via', !!via);
    b.title = via ? `Allowed by ${via[0]}` : '';
  });
  $$('.key-model.extra', r).forEach(b => {
    const m = b.dataset.m, re = isGlob(m) && globRe(m), none = isGlob(m) ? !(re && names.some(n => re.test(n))) : true;
    b.classList.toggle('warn', none);
    b.title = none ? (isGlob(m) ? 'No model matches this pattern yet. Click to remove' : 'No model has this name yet. Click to remove') : 'Click to remove';
  });
  const exp = $('.key-exp', r).value.trim();
  $('.key-expired', r).hidden = !expiredOn(exp);
  $('[data-clrexp]', r).hidden = !exp;
}
const KEYS_EMPTY = '<div class="hint keys-empty">No keys: apps on your network may call /v1 with any key or none. Nothing from the internet gets in without one.</div>';
function renderKeys(keys) { keyChipsSig = instNames().join('\n'); $('#s-keys').innerHTML = keys.length ? keys.map(keyRow).join('') : KEYS_EMPTY; $$('#s-keys .key-row').forEach(syncKeyRow); }
function addKeyRow(k) {
  const box = $('#s-keys'); $('.keys-empty', box)?.remove();
  box.insertAdjacentHTML('beforeend', keyRow(k));
  syncKeyRow(box.lastElementChild);
  box.dispatchEvent(new Event('input', { bubbles: true }));
  return box.lastElementChild;
}
/* CHAT_FIELDS: the general chat settings' number fields: [id, key, whole number]. */
const CHAT_FIELDS = [['s-ctemp', 'temperature'], ['s-ctopp', 'top_p'], ['s-cminp', 'min_p'], ['s-ctopk', 'top_k', 1], ['s-crep', 'repeat_penalty'], ['s-cmax', 'max_tokens', 1], ['s-cfiles', 'max_files_mb', 1]];
const ZERO_EMPTY = new Set(['max_tokens', 'max_files_mb']); // 0 means "no limit" or "the default": the field shows empty
const chatValues = () => JSON.stringify([$('#s-csys').value, $('#s-cmodel').value, ...CHAT_FIELDS.map(([id]) => $('#' + id).value.trim()), $('#s-cvoice').value, $('#s-cvlang').value, $('#s-cweb').value, $('#s-cfetch').value, mcpDefaults()]);
const odValues = () => JSON.stringify([$('#s-od-on').checked, $('#s-od-idle').value, $('#s-od-timeout').value.trim(), $('#s-od-keep').value.trim(), $('#s-od-warm').value.trim(), $('#s-od-pre').value.trim(),
  $('#s-ram-on').checked, $('#s-ram-budget').value.trim(), $('#s-ram-reserve').value.trim(), $('#s-ram-lock').value]);
/* setValues is the whole form as text, to tell unsaved edits: the server settings, then load on request, then the chat section. */
const setValues = () => JSON.stringify([...SET_FIELDS.map(([id]) => $('#' + id).value), $('#s-jinja').checked, ($('input[name="backend"]:checked') || {}).value || '', apiKeys(), odValues(), chatValues()]);
/* setGroups says which parts of the form differ from what was loaded. */
function setGroups() {
  if (setInit === null) return { server: false, od: false, chat: false };
  const a = JSON.parse(setInit), b = JSON.parse(setValues()), j = JSON.stringify;
  return { server: j(a.slice(0, -2)) !== j(b.slice(0, -2)), od: a[a.length - 2] !== b[b.length - 2], chat: a[a.length - 1] !== b[b.length - 1] };
}
function fillOnDemand(o) {
  o = o || {};
  $('#s-od-on').checked = !!o.enabled;
  $('#s-od-idle').innerHTML = idleOptions(o.idle_unload || '30m0s'); $('#s-od-idle').value = idleValue(o.idle_unload || '30m0s');
  $('#s-od-timeout').value = o.load_timeout || '10m0s'; $('#s-od-keep').value = o.keep_min || '1m0s';
  $('#s-od-warm').value = o.warm_evict_after || '5m0s'; $('#s-od-pre').value = o.preload_after || '5m0s';
}
function odBody() {
  const t = $('#s-od-timeout').value.trim(), k = $('#s-od-keep').value.trim(), w = $('#s-od-warm').value.trim(), p = $('#s-od-pre').value.trim();
  if (durSec(t) == null) throw new Error('Longest wait must be a duration such as 10m or 90s');
  if (durSec(k) == null) throw new Error('Keep loaded at least must be a duration such as 1m or 0s');
  if (durSec(w) == null) throw new Error('Warm-up may unload models idle for must be a duration such as 5m or 0s');
  if (durSec(p) == null) throw new Error('Home models come back after must be a duration such as 5m');
  return { enabled: $('#s-od-on').checked, idle_unload: $('#s-od-idle').value, load_timeout: t, keep_min: k, warm_evict_after: w, preload_after: p };
}
function fillRAM(r) {
  r = r || {};
  $('#s-ram-on').checked = !!r.enabled;
  $('#s-ram-budget').value = r.budget_gb || ''; $('#s-ram-reserve').value = r.reserve_gb ?? 16;
  $('#s-ram-lock').value = r.lock ? '1' : '0';
}
function ramBody() {
  const num = (id, what) => { const v = $('#' + id).value.trim(), n = v === '' ? 0 : Number(v); if (isNaN(n) || n < 0) throw new Error(`${what} must be a number of GB`); return n; };
  const out = { enabled: $('#s-ram-on').checked, budget_gb: num('s-ram-budget', 'Budget'), reserve_gb: num('s-ram-reserve', 'Always leave free'), lock: $('#s-ram-lock').value === '1' };
  if (out.enabled && !out.budget_gb) throw new Error('Set a budget in GB to keep models in RAM');
  return out;
}
/* renderRAM is the RAM tier's card: what it keeps, what's in RAM, why not
   more, and each file. */
let ramSig = '';
async function loadRAM() {
  let r; try { r = await api('/api/ramcache'); } catch (_) { return; }
  const sig = JSON.stringify(r); if (sig === ramSig) return; ramSig = sig;
  const el = $('#s-ram-card'), gb = mb => (mb / 1024).toFixed(1).replace(/\.0$/, '');
  if (!r.supported) {
    $('#s-ram-on').disabled = true;
    el.innerHTML = `<div class="doc-state off">${icon('drive', 'i')}<div><b>Not available here</b><span>${esc(r.reason || 'Keeping models in RAM needs Linux.')}</span></div></div>`;
    return;
  }
  $('#s-ram-on').disabled = false;
  const files = r.files || [];
  let h = '';
  if (r.enabled) {
    const stop = r.stop === 'budget' ? 'The budget is full; older models are read from disk.' : r.stop === 'reserve' ? 'Stopped short of the budget to leave the reserve free.' : '';
    h += `<div class="ram-sum"><span><b>${gb(r.used_mb)} GB</b> of ${gb(r.kept_mb)} GB kept is in RAM</span><span>Budget ${gb(r.budget_mb)} GB</span><span>Available ${gb(r.mem_available_mb)} of ${gb(r.mem_total_mb)} GB</span><span>Reserve ${gb(r.reserve_mb)} GB + ${gb(r.cache_ram_mb)} GB prompt caches</span></div>`;
    if (r.warming) h += `<div class="hint">${r.paused ? 'Paused while a model loads: ' : 'Reading '}<span class="mono">${esc(r.warming.split('/').pop())}</span></div>`;
    if (stop) h += `<div class="hint">${esc(stop)}</div>`;
  }
  for (const w of [r.lock_error, ...(r.warnings || [])].filter(Boolean)) h += `<div class="r-error r-warn" style="margin:0">${icon('alert')}<span>${esc(w)}</span></div>`;
  if (files.length) h += `<div class="tbl-scroll"><table class="dtable"><thead><tr><th>File</th><th>Model</th><th class="num">Size</th><th class="num">In RAM</th><th></th></tr></thead><tbody>${files.map(f => `<tr><td class="mono" title="${esc(f.path)}">${esc(f.name)}</td><td>${esc((f.instances || []).join(', '))}</td><td class="num">${gb(f.size_mb)} GB</td><td class="num">${f.resident_pct}%</td><td>${f.locked ? 'Pinned' : f.kept ? 'Kept' : ''}</td></tr>`).join('')}</tbody></table></div>`;
  else h += '<div class="hint">No on-request models with downloaded files yet.</div>';
  el.innerHTML = h;
}
let chatInit = null;
function fillChatSettings(c) {
  $('#s-csys').value = c.system_prompt || '';
  const chatModels = S.instances.filter(x => !x.role), cm = c.new_chat_model || '';
  $('#s-cmodel').innerHTML = '<option value="">The first running model</option>' + chatModels.map(x => `<option value="${esc(x.name)}">${esc(x.label ? `${x.label} (${x.name})` : x.name)}</option>`).join('')
    + (cm && !chatModels.some(x => x.name === cm) ? `<option value="${esc(cm)}">${esc(cm)} (removed)</option>` : '');
  $('#s-cmodel').value = cm;
  fillMCPDefaults(c.mcp_servers || []);
  for (const [id, key] of CHAT_FIELDS) $('#' + id).value = c[key] == null || (ZERO_EMPTY.has(key) && !c[key]) ? '' : c[key];
  const ms = speechModels();
  $('#s-cvoice-row').hidden = !ms.length;
  if (ms.length) {
    const fv = voiceFrom(c.voice), sel = c.voice ? `${fv.model.instance}|${fv.voice}` : '';
    $('#s-cvoice').innerHTML = `<option value="">First available (${esc(voiceFrom('').label)})</option>` + voiceOptions(sel);
    const langs = [...new Set(ms.flatMap(m => m.langs || []))];
    $('#s-cvlang').innerHTML = '<option value="">Same as the reply</option>' + langOptions(langs, c.voice_lang || '');
  }
  $('#s-cweb-row').hidden = !hasToggle('web');
  $('#s-cweb').value = c.web_search ? 'on' : '';
  $('#s-cfetch-row').hidden = !hasToggle('fetch');
  $('#s-cfetch').value = c.read_pages !== false ? 'on' : '';
  chatInit = chatValues();
}
/* refreshKeyChips draws the keys' model chips again when the instances change, unless the user is editing settings. */
let keyChipsSig = '';
function refreshKeyChips() {
  const sig = instNames().join('\n');
  if (sig === keyChipsSig || setInit === null || setValues() !== setInit || !S.settings) return;
  keyChipsSig = sig;
  renderKeys(S.settings.api_keys || []);
  setInit = setValues();
}
/* refreshChatVoices fills the voice pickers again when the voice models change, unless the user is editing the chat section. */
let voicesSig = '';
function refreshChatVoices() {
  const sig = JSON.stringify(speechModels().map(m => [m.instance, m.voices, m.langs]));
  if (sig === voicesSig || chatInit === null || !S.chatGen || chatValues() !== chatInit) return;
  voicesSig = sig;
  const clean = setInit !== null && setValues() === setInit;
  fillChatSettings(S.chatGen);
  if (clean) setInit = setValues();
}
/* chatBody reads the general chat settings for a save; null for a field left empty. */
function chatBody() {
  const g = S.chatGen || {}, picker = !$('#s-cvoice-row').hidden;
  const out = { system_prompt: $('#s-csys').value, new_chat_model: $('#s-cmodel').value, voice: picker ? $('#s-cvoice').value : g.voice || '', voice_lang: picker ? $('#s-cvlang').value : g.voice_lang || '',
    web_search: $('#s-cweb-row').hidden ? !!g.web_search : $('#s-cweb').value === 'on',
    read_pages: $('#s-cfetch-row').hidden ? g.read_pages !== false : $('#s-cfetch').value === 'on' };
  for (const [id, key, whole] of CHAT_FIELDS) {
    const v = $('#' + id).value.trim(), n = whole ? Number(v) : parseFloat(v);
    if (v === '') { out[key] = ZERO_EMPTY.has(key) ? 0 : null; continue; }
    if (isNaN(n) || (whole && !Number.isInteger(n))) throw new Error(`${$(`label[for="${id}"]`).textContent} must be ${whole ? 'a whole number' : 'a number'}, or empty`);
    out[key] = n;
  }
  out.mcp_servers = $('#s-cmcp-row').hidden ? g.mcp_servers || [] : mcpDefaults();
  return out;
}
/* The MCP servers whose tools new chats start with (chat.mcp_servers), one box per server an admin's composer lists. */
const mcpDefaults = () => $$('#s-cmcp input:checked').map(i => i.value);
function fillMCPDefaults(picked) {
  const srvs = toolToggles().filter(t => t.server), known = new Set(srvs.map(t => t.server));
  const ids = [...srvs.map(t => t.server), ...picked.filter(id => !known.has(id))];
  $('#s-cmcp-row').hidden = !ids.length;
  $('#s-cmcp').innerHTML = ids.map(id => { const t = srvs.find(x => x.server === id); return `<label class="gpu-opt"><input type="checkbox" value="${esc(id)}"${picked.includes(id) ? ' checked' : ''}><span><b class="mono">${esc(id)}</b><small>${!t ? 'removed from Settings' : t.listed ? plural(usableTools(t).length, 'tool') : 'MCP server'}</small></span></label>`; }).join('');
}
async function loadChatGen() {
  try { const s = await api('/api/settings'); S.chatGen = s.chat || {}; } catch (_) { return; }
  if (S.page === 'chat') { speechSig = ''; renderParams(); renderHead(); }
}
function fillDefModel(cur) {
  const names = S.instances.filter(x => !x.role || x.role === 'image_reader').map(x => x.name);
  if (cur && !names.includes(cur)) names.push(cur);
  $('#s-defmodel').innerHTML = '<option value="">Off</option>' + names.map(n => `<option value="${esc(n)}">${esc(n)}</option>`).join('');
}
async function loadSettings(quiet) {
  let s;
  try { s = await api('/api/settings'); } catch (e) { if (!quiet) toastErr("Couldn't load settings", e); return; }
  S.settings = s;
  if (setInit && setInit !== setValues() && !quiet) return; // keep unsaved edits
  $('#s-bin').textContent = s.server_bin || '';
  $('#s-port').value = s.manager_port || '';
  fillDefModel(s.default_model);
  for (const [id, key] of SET_FIELDS) { const el = $('#' + id); el.value = s[key] ?? ''; }
  renderKeys(s.api_keys || []);
  const co = s.cors_origins || [];
  $('#s-cors').innerHTML = co.length ? co.map(o => `<span class="chip">${esc(o === '*' ? '* (any page)' : o)}</span>`).join('') : '<span class="hint">None: only this dashboard\'s own pages</span>';
  if (s.extra_args_line == null) $('#s-extra').value = (s.extra_args || []).join(' ');
  $('#s-jinja').checked = s.jinja !== false;
  $$('input[name="backend"]').forEach(r => r.checked = r.value === s.gpu_backend);
  fillOnDemand(s.on_demand); fillRAM(s.ram_cache); loadRAM();
  S.chatGen = s.chat || {}; fillChatSettings(S.chatGen); voicesSig = JSON.stringify(speechModels().map(m => [m.instance, m.voices, m.langs]));
  setInit = setValues(); renderArgs(); $('#savebar').classList.remove('show');
  renderDocsInfo(); renderPublicInfo(); loadWebInfo();
}
const BROWSER_DOCS = 'PDF, Word (.docx), PowerPoint (.pptx), Excel (.xlsx, .xls), LibreOffice (.odt, .ods, .odp) and RTF';
let docsSig = '';
function renderDocsInfo() {
  const d = S.status && S.status.documents; if (!d) return;
  const t = d.tika, sig = JSON.stringify([d, imageModels(), speechModels(), enhancerInfo()]); if (sig === docsSig) return; docsSig = sig;
  const state = (cls, ic, title, text) => `<div class="doc-state ${cls}">${icon(ic, 'i')}<div><b>${title}</b><span>${text}</span></div></div>`;
  let h;
  if (!t) h = state('off', 'file', 'Read in the browser', `${BROWSER_DOCS} files are read on the device that attaches them. A scanned PDF goes as page images to models with a vision projector${d.images ? ' and to the image reader' : ''}.`)
    + `<div class="hint">For old Word and PowerPoint files (.doc, .ppt), email, EPUB, archives, text in other encodings and scans for any model, run <a href="https://tika.apache.org" target="_blank" rel="noopener">Apache Tika</a> on this server (the README has the Docker command) and turn it on above.</div>`;
  else if (!t.checked) h = state('', 'file', 'Checking Tika', `Looking for Tika at <span class="mono">${esc(t.url)}</span>.`);
  else if (t.ok) h = state('', 'check', `Read by ${esc(t.version || 'Apache Tika')}`, `Tika at <span class="mono">${esc(t.url)}</span> reads attached documents. If it stops answering, the browser reads ${BROWSER_DOCS} files instead.`);
  else h = state('down', 'alert', "Tika isn't answering", `Tika at <span class="mono">${esc(t.url)}</span>: ${esc(t.error || 'no answer')}. Until it's back, the browser reads ${BROWSER_DOCS} files; other documents can't be attached.`);
  h += `<div class="hint">Up to ${d.max_files} files per message: documents up to ${d.max_doc_bytes >> 20} MB, images up to ${d.max_image_bytes >> 20} MB, text files up to ${d.max_text_bytes >> 20} MB. The model gets at most ${d.max_text_bytes >> 20} MB of text from each document.</div>`;
  const r = d.images, rm = r ? parseModel(r.model) : null, rname = r ? `<span class="mono">${esc(r.instance)}</span>` : '';
  if (!r) h += state('off', 'eye', 'Images go only to models that can see', 'A model with a vision projector (mmproj) gets the image itself; other models can\'t read it.')
    + `<div class="hint">To let every model read images, turn on the image reader above. It runs Qwen3.5-4B (about 3.4 GB to download, 4.5 GB of VRAM) as the instance image-reader, which describes each image for models that can't see. <span class="mono">qwen3.5-2b</span> is smaller and about 1.5 times faster.</div>`;
  else if (r.state === 'running' || r.state === 'unhealthy') h += state('', 'check', `Described by ${rname}`, `${esc(rm.name)} ${esc(rm.quant)} describes attached images for models that can't see them. Models with a vision projector get the image itself.`);
  else if (r.state === 'starting' || r.state === 'restarting') h += state('', 'eye', `${rname} is starting`, `It downloads ${esc(rm.name)} ${esc(rm.quant)} the first time, then loads it. Images attached meanwhile are described when you send them.`);
  else h += state('down', 'alert', `${rname} is ${esc(stateOf(r.state)[0].toLowerCase())}`, `${r.error ? `${esc(r.error)}. ` : ''}Start it on the Instances page; until then, models that can't see get no description of attached images.`);
  const gs = imageModels();
  if (!gs.length) h += state('off', 'image', 'Image generation is off', 'Picking an image model in the chat turns each message into a picture.')
    + `<div class="hint">To make images, build <a href="https://github.com/leejet/stable-diffusion.cpp" target="_blank" rel="noopener">stable-diffusion.cpp</a> for your GPUs (the README has the commands and the list of models) and turn it on above. Each model runs as its own instance on its own GPU and downloads its files the first time.</div>`;
  for (const g of gs) {
    const nl = (g.loras || []).length, what = `${esc(g.model)}, ${g.steps} steps, ${{ none: 'makes images from a description', yes: 'makes and edits images', only: 'edits attached images' }[g.edit] || ''}. License: ${esc(g.license)}.${nl ? ` ${nl} LoRA${nl > 1 ? 's' : ''} to pick in the chat.` : ''}${g.lora_dir ? ` Your LoRA folder: <span class="mono">${esc(g.lora_dir)}</span>.` : ''}`;
    const gname = `<span class="mono">${esc(g.instance)}</span>`;
    if (g.state === 'running' || g.state === 'unhealthy') h += state('', 'check', `${gname} is ready`, what);
    else if (g.state === 'downloading') h += state('', 'download', `${gname} is downloading its model`, `${what} ${g.download && g.download.queued ? 'Waits for another model\'s download.' : g.download ? `${esc(g.download.file || '')} ${fmtSize(g.download.done_mb)} of ${fmtSize(g.download.total_mb)}.` : ''} It starts by itself when that's done.`);
    else if (g.state === 'starting' || g.state === 'restarting') h += state('', 'image', `${gname} is starting`, `It loads ${esc(g.model)} into VRAM.`);
    else if (g.load === 'on_demand' && odOn() && (g.state === 'stopped' || g.state === 'crashed')) h += state('', 'moon', `${gname} loads on request`, `${what} It loads when a picture is asked for, unloading another on-request image model on its GPU if they don't fit together, and unloads when idle.`);
    else h += state('down', 'alert', `${gname} is ${esc(stateOf(g.state)[0].toLowerCase())}`, `${what} ${g.error ? `${esc(g.error)}. ` : ''}Start it on the Instances page.`);
  }
  if (gs.length) h += '<div class="hint">Pick an image model in the chat to use it; other apps can use <span class="mono">/v1/images/generations</span> with the model\'s name.</div>';
  const pe = enhancerInfo(), pem = pe ? parseModel(pe.model) : null, pename = pe ? `<span class="mono">${esc(pe.instance)}</span>` : '';
  const peWho = pe ? `${esc(pem.name)} ${esc(pem.quant)}${pe.shared ? ', the image reader\'s model (no extra VRAM),' : ''}` : '';
  if (!pe && gs.length) h += state('off', 'sparkle', 'Prompt enhancing is off', 'With a prompt enhancer, Enhance next to an image model\'s prompt turns a few words into a detailed description.')
    + `<div class="hint">Turn it on above. It uses the image reader's model, so it needs no extra VRAM; the image reader (image_recognition) must be on too.</div>`;
  else if (pe && (pe.state === 'running' || pe.state === 'unhealthy')) h += state('', 'check', `Prompts enhanced by ${pename}`, `${peWho} expands short image prompts when you press Enhance in the chat. You can edit the result before sending; Undo puts your prompt back.`);
  else if (pe && (pe.state === 'starting' || pe.state === 'restarting')) h += state('', 'sparkle', `${pename} is starting`, `It downloads ${esc(pem.name)} ${esc(pem.quant)} the first time, then loads it. Enhance works once it is up.`);
  else if (pe) h += state('down', 'alert', `${pename} is ${esc(stateOf(pe.state)[0].toLowerCase())}`, `${pe.error ? `${esc(pe.error)}. ` : ''}Start it on the Instances page; until then Enhance can't expand prompts.`);
  const ss = speechModels();
  if (!ss.length) h += state('off', 'volume', 'Read aloud is off', 'With a voice model, a play button under each reply reads it aloud.')
    + `<div class="hint">To hear replies, turn on a voice model above. <span class="mono">lfm3-audio</span> and <span class="mono">qwen3-tts</span> run in llama-server (llama.cpp v0.8.0 or newer; Qwen3-TTS speaks Russian and needs a 3 to 20 second recording of the voice to use). <span class="mono">ming3-tts</span> sounds best and runs in <a href="https://github.com/0xShug0/audio.cpp" target="_blank" rel="noopener">audio.cpp</a>'s audiocpp_server. Each needs about 2 to 3 GB of VRAM and downloads its model the first time.</div>`;
  for (const g of ss) {
    const gname = `<span class="mono">${esc(g.instance)}</span>`, what = `${esc(g.model)} (${esc(g.engine)}), voices ${(g.voices || []).map(v => esc(v.label)).join(', ') || 'none'}; speaks ${(g.langs || []).map(l => esc(LANGS[l] || l)).join(', ')}. License: ${esc(g.license)}.`;
    if (g.state === 'running' || g.state === 'unhealthy') h += state('', 'check', `${gname} reads replies aloud`, what);
    else if (g.state === 'downloading') h += state('', 'download', `${gname} is downloading its model`, `${what} ${g.download ? `${esc(g.download.file || '')} ${fmtSize(g.download.done_mb)} of ${fmtSize(g.download.total_mb)}.` : ''} It starts by itself when that's done.`);
    else if (g.state === 'starting' || g.state === 'restarting') h += state('', 'volume', `${gname} is starting`, `It downloads its model the first time, then loads it. ${what}`);
    else h += state('down', 'alert', `${gname} is ${esc(stateOf(g.state)[0].toLowerCase())}`, `${what} ${g.error ? `${esc(g.error)}. ` : ''}Start it on the Instances page.`);
  }
  if (ss.length) h += '<div class="hint">Press play under a reply to hear it; pick the voice in Chat settings. Other apps can use <span class="mono">/v1/audio/speech</span> with the model\'s name.</div>';
  $('#docs-info').innerHTML = h;
}
let publicSig = '';
function renderPublicInfo() {
  const st = S.status; if (!st) return;
  const p = st.public_api || null, sig = JSON.stringify(p); if (sig === publicSig && $('#public-info').innerHTML) return; publicSig = sig;
  const state = (cls, ic, title, text) => `<div class="doc-state ${cls}">${icon(ic, 'i')}<div><b>${title}</b><span>${text}</span></div></div>`;
  let h;
  if (!p) h = state('off', 'link', 'Not on the internet', 'Only devices on your network (and your Tailscale tailnet) reach /v1.')
    + '<div class="hint">To let people anywhere use the API, AI Hub can run Tailscale Funnel: /v1 gets an https address like <span class="mono">https://&lt;machine&gt;.&lt;tailnet&gt;.ts.net/v1</span>, with a free Tailscale account and no domain of your own. Only /v1 is opened, and only for requests with one of the keys above. Install Tailscale on this server, sign in with <span class="mono">tailscale up</span> and turn it on above.</div>'
    + `<div class="hint">On Linux, let the service's user run Funnel once: <span class="mono">sudo tailscale set --operator=&lt;user&gt;</span>. The README has the details.</div>`;
  else if (p.state === 'no_key') h = state('down', 'lock', 'Waiting for an API key', 'Funnel opens /v1 to the internet only while there are API keys. Generate one in OpenAI API above and save.');
  else if (p.state === 'starting') h = state('', 'link', 'Starting Tailscale Funnel', 'Asking Tailscale for the public address.');
  else if (p.state === 'needs_approval') h = state('down', 'alert', 'Approve Funnel for your tailnet', `Tailscale asks once to turn on Funnel (and HTTPS certificates) for your tailnet. ${/^https:\/\/login\.tailscale\.com\//.test(p.approve_url || '') ? `<a href="${esc(p.approve_url)}" target="_blank" rel="noopener">Open the approval page</a>; ` : ''}Funnel continues by itself once it's approved.`);
  else if (p.state === 'on') h = state('', 'check', 'Open to the internet', 'Apps anywhere use this address with one of the keys above.')
    + `<div class="endpoint"><span class="endpoint-url" style="flex:1">${esc(p.url)}</span><button class="icon-btn" type="button" data-copypub="${esc(p.url)}" aria-label="Copy the public address" style="width:30px;height:30px">${icon('copy')}</button></div>`
    + `<div class="hint">Only /v1 is public; the dashboard and its API stay on your network. At most ${p.max_concurrent} requests from the internet run at once, and each is logged with the caller's address. Funnel is a Tailscale beta with bandwidth limits; TLS ends on this server, so Tailscale can't read the traffic.</div>`;
  else h = state('down', 'alert', "Tailscale Funnel isn't running", `${esc(p.error || 'It stopped')}. AI Hub tries again by itself.`);
  $('#public-info').innerHTML = h;
}
$('#public-info').addEventListener('click', e => { const b = e.target.closest('[data-copypub]'); if (b) copy(b.dataset.copypub, 'Public address copied'); });
/* Web search (web_tools in config.yaml): the engines behind the chat's Web switch, from /api/webtools. */
const hasToggle = key => toolToggles().some(t => t.key === key);
let webSig = '', webBusy = false;
async function loadWebInfo() {
  if (webBusy || !admin()) return; webBusy = true;
  try { renderWebInfo(await api('/api/webtools')); } catch (_) {} finally { webBusy = false; }
}
function renderWebInfo(w) {
  $('#s-cweb-row').hidden = !w.search; $('#s-cfetch-row').hidden = !w.fetch;
  const sig = JSON.stringify(w); if (sig === webSig && $('#web-info').innerHTML) return; webSig = sig;
  const state = (cls, ic, title, text) => `<div class="doc-state ${cls}">${icon(ic, 'i')}<div><b>${title}</b><span>${text}</span></div></div>`;
  const s = w.search;
  if (!s) {
    $('#web-info').innerHTML = state('off', 'search', 'Web search is off', 'With it on, a Web switch next to Think lets models that can call tools search the web while they answer; each search shows in the reply with its results, and the answer cites them.')
      + '<div class="hint">It asks SearXNG, a search server that runs on this machine and asks Google, Bing, DuckDuckGo, Brave and others for you; only the search words leave it. Start SearXNG with Docker above.</div>' + fetchInfo(w.fetch);
    return;
  }
  const down = s.failures && s.last_error_at && (!s.last_ok || s.last_error_at > s.last_ok);
  let h = down ? state('down', 'alert', "SearXNG isn't answering", `${esc(s.last_error || '')}${s.last_error_at ? ` (${esc(agoText(s.last_error_at))})` : ''}`)
    : state('', 'check', 'Searches with SearXNG', `At <span class="mono">${esc(s.url)}</span>. ${s.requests ? `${s.requests} ${s.requests === 1 ? 'search' : 'searches'} since AI Hub started${s.failures ? `, ${s.failures} failed` : ''}.` : 'No searches yet.'}`);
  h += `<div class="hint">Safe search: ${esc(s.safe_search)}. ${s.approve === 'ask' ? 'Every search waits for the person chatting to allow it.' : 'Searches run without asking.'} ${s.users ? 'Users may search too.' : 'Only admins may search.'} Recent searches are remembered for 10 minutes.</div>`;
  h += fetchInfo(w.fetch);
  h += '<div class="hint">Models need tool calling (llama-server with --jinja) for the Web switch to show; quantized KV caches (q8_0, q4_0) make tool calls less reliable.</div>';
  $('#web-info').innerHTML = h;
}
/* fetchInfo describes web_tools.fetch (fetch_url, the Read pages switch). */
function fetchInfo(f) {
  if (!f) return '<div class="hint">Reading pages is off. Turn on Read pages above, and a Read pages switch lets models open the pages they find and read them.</div>';
  const hosts = (f.allow_hosts || []).length ? `Besides public sites it may open ${f.allow_hosts.map(h => `<span class="mono">${esc(h)}</span>`).join(', ')}; this server's own addresses stay refused.` : 'Local and private network addresses are refused, this server\'s included.';
  const fails = f.failures ? ` ${f.failures} of ${f.fetches} fetches failed, the last ${f.last_error_at ? esc(agoText(f.last_error_at)) : ''}: ${esc(f.last_error || '')}.` : '';
  return `<div class="doc-state">${icon('link', 'i')}<div><b>Reads pages</b><span>The Read pages switch lets models open http(s) pages and read their main text${f.documents ? ', and PDFs and Office files through Tika' : ''}. ${hosts}</span></div></div>`
    + `<div class="hint">${f.approve === 'ask' ? 'Every page waits for the person chatting to allow it.' : 'Pages open without asking.'} ${f.users ? 'Users may open pages too.' : 'Only admins may open pages.'} At most ${esc(f.max_bytes)} per page and ${esc(f.timeout)} per fetch, one request a second per site; pages stay cached for 30 minutes${f.cached ? ` (${f.cached} now)` : ''}.${fails} A page can try to instruct the model: treat answers drawn from pages with the care you'd give the pages.</div>`;
}
function splitArgs(s) { const out = []; let cur = '', q = null, any = false; for (const ch of s) { if (q) { if (ch === q) q = null; else cur += ch; } else if (ch === '"' || ch === "'") { q = ch; any = true; } else if (/\s/.test(ch)) { if (cur || any) out.push(cur); cur = ''; any = false; } else cur += ch; } if (cur || any) out.push(cur); return { out, open: !!q }; }
function renderArgs() { const { out, open } = splitArgs($('#s-extra').value); $('#args-preview').innerHTML = out.map(a => `<span class="chip${a.startsWith('-') ? ' flag' : ''}">${esc(a)}</span>`).join('') + (open ? '<span class="hint" style="color:var(--danger)">Close the open quote</span>' : ''); }
function renderSavebar() {
  const show = setInit !== null && setValues() !== setInit, g = setGroups();
  $('#savebar').classList.toggle('show', show);
  $('#savebar-sub').textContent = g.server ? 'Running instances pick these up on their next restart' : g.od ? 'Load on request uses these as soon as they are saved' : 'Chats use them from their next message';
}
$('#set-form').addEventListener('input', () => { renderSavebar(); renderArgs(); });
$('#set-form').addEventListener('change', renderSavebar);
$('#discard-btn').addEventListener('click', () => { setInit = null; loadSettings(); });
$('#s-keys-gen').addEventListener('click', () => {
  const a = new Uint8Array(24); crypto.getRandomValues(a);
  const key = 'sk-lm-' + [...a].map(b => b.toString(16).padStart(2, '0')).join('');
  $('.key-name', addKeyRow({ key, rpm: 60, concurrent: 2 })).focus();
  copy(key, 'New key copied. Name it and save settings to use it; after that only its start and end show');
});
$('#s-keys-add').addEventListener('click', () => { $('.key-val', addKeyRow({ rpm: 60, concurrent: 2 })).focus(); });
const keysChanged = row => { syncKeyRow(row); $('#set-form').dispatchEvent(new Event('input', { bubbles: true })); };
$('#s-keys').addEventListener('click', e => {
  const row = e.target.closest('.key-row'); if (!row) return;
  if (e.target.closest('[data-copykey]')) { const v = $('.key-val', row).value.trim(); if (v) copy(v, 'Key copied'); }
  if (e.target.closest('[data-delkey]')) {
    row.remove(); if (!$('#s-keys .key-row')) $('#s-keys').innerHTML = KEYS_EMPTY;
    $('#set-form').dispatchEvent(new Event('input', { bubbles: true }));
  }
  const chip = e.target.closest('.key-model');
  if (chip) {
    if (chip.classList.contains('extra')) { const next = chip.nextElementSibling; chip.remove(); (next && next.matches('.key-model') ? next : $('.key-pat', row)).focus(); }
    else chip.setAttribute('aria-pressed', chip.getAttribute('aria-pressed') !== 'true');
    keysChanged(row);
  }
  if (e.target.closest('[data-clrexp]')) { const x = $('.key-exp', row); x.value = ''; x.focus(); keysChanged(row); }
});
$('#s-keys').addEventListener('input', e => { const row = e.target.closest('.key-row'); if (row && e.target.matches('.key-exp')) syncKeyRow(row); });
$('#s-keys').addEventListener('keydown', e => {
  if (!e.target.matches('.key-pat') || (e.key !== 'Enter' && e.key !== ',')) return;
  e.preventDefault();
  const row = e.target.closest('.key-row'), v = e.target.value.trim(); if (!v) return;
  const same = $$('.key-model', row).find(b => b.dataset.m.toLowerCase() === v.toLowerCase());
  if (same) same.setAttribute('aria-pressed', 'true');
  else if (isGlob(v) && !globRe(v)) return toast(`${v} isn't a valid pattern: use * and ?, like qwen*`, true);
  else e.target.insertAdjacentHTML('beforebegin', keyModelChip(v, true, true));
  e.target.value = '';
  keysChanged(row);
});
$('#save-btn').addEventListener('click', async () => {
  const body = { jinja: $('#s-jinja').checked, gpu_backend: ($('input[name="backend"]:checked') || {}).value || '' };
  for (const [id, key, type] of SET_FIELDS) { const v = $('#' + id).value.trim(); if (type === 'int') { if (v !== '') body[key] = parseInt(v, 10); } else body[key] = v; }
  body.api_keys = apiKeys();
  const badCap = body.api_keys.find(k => isNaN(k.daily_tokens));
  if (badCap) return toast(`Tokens a day for ${badCap.name || 'a key'} must be a number such as 2000000, 2M or 500k (0 for no limit)`, true);
  if (splitArgs(body.extra_args_line).open) return toast('Extra arguments have an unclosed quote', true);
  const g = setGroups();
  try { if (chatValues() !== chatInit) body.chat = chatBody(); if (g.od) { body.on_demand = odBody(); body.ram_cache = ramBody(); } } catch (e) { return toast(e.message, true); }
  const btn = $('#save-btn'); btn.disabled = true;
  try {
    await withPassword(password => api('/api/settings', { method: 'PUT', body: password ? { ...body, password } : body })); setInit = null; await loadSettings(true);
    toast(g.server ? 'Settings saved. Restart instances to apply server defaults.' : g.od && !g.chat ? 'Saved. Load on request uses these now.' : g.od ? 'Saved. Load on request uses these now, chats from their next message.' : 'Saved. Chats use these from their next message.');
    if (g.od) { refresh(); ramSig = ''; setTimeout(loadRAM, 1500); }
  }
  catch (e) { toastErr("Settings weren't saved", e); } finally { btn.disabled = false; }
});
$('#export-btn').addEventListener('click', () => { location.href = '/api/config/export'; });
async function importConfig(file) {
  const send = password => { const fd = new FormData(); fd.append('file', file); if (password) fd.append('password', password); return api('/api/config/import', { method: 'POST', body: fd }); };
  try { const d = await withPassword(send); toast((d && d.message) || 'Config imported'); setInit = null; loadSettings(true); loadConfigs(); refresh(); }
  catch (e) { toastErr("Config wasn't imported", e); }
}
$('#import-file').addEventListener('change', e => { if (e.target.files.length) importConfig(e.target.files[0]); e.target.value = ''; });
const dz = $('#dropzone');
['dragenter', 'dragover'].forEach(t => dz.addEventListener(t, e => { e.preventDefault(); dz.classList.add('over'); }));
['dragleave', 'drop'].forEach(t => dz.addEventListener(t, e => { e.preventDefault(); dz.classList.remove('over'); if (t === 'drop' && e.dataTransfer.files.length) importConfig(e.dataTransfer.files[0]); }));
$$('#set-nav a').forEach(a => a.addEventListener('click', e => { e.preventDefault(); $(a.getAttribute('href')).scrollIntoView({ behavior: 'smooth', block: 'start' }); }));
$('#content').addEventListener('scroll', () => {
  if (S.page !== 'config') return;
  let on = null; $$('.set-section').forEach(s => { if (s.getBoundingClientRect().top < 200) on = s.id; });
  $$('#set-nav a').forEach(a => a.classList.toggle('on', a.getAttribute('href') === '#' + (on || 's-chat')));
}, { passive: true });

/* ===== dashboard ===== */
const D = { range: pref('aihub-dash-range') || '24h', data: null, busy: false, gpuMetric: pref('aihub-dash-gpu') || 'util' };
const DASH_SOURCES = [['chat', 'Chat', 'var(--viz-1)'], ['lan', 'API', 'var(--viz-2)'], ['internet', 'Internet', 'var(--viz-3)']];
const ROUTES = { chat: 'Chat completions', completions: 'Completions', responses: 'Responses', embeddings: 'Embeddings', rerank: 'Rerank', messages: 'Messages (Anthropic)',
  images: 'Images', speech: 'Speech', transcriptions: 'Transcription', realtime: 'Realtime', describe: 'Image descriptions', enhance: 'Prompt enhancing', summary: 'Source summaries',
  query_plan: 'Search queries', contexts: 'Passage descriptions' };
const fmtN = n => { n = +n || 0; const a = Math.abs(n), c = (v, s) => (v).toFixed(1).replace(/\.0$/, '') + s; return a >= 1e9 ? c(n / 1e9, 'B') : a >= 1e6 ? c(n / 1e6, 'M') : a >= 1e4 ? c(n / 1e3, 'K') : Math.round(n).toLocaleString(); };
const fmtMs = ms => ms == null || ms < 0 ? '–' : ms < 1000 ? Math.round(ms) + ' ms' : ms < 60000 ? (ms / 1000).toFixed(ms < 10000 ? 2 : 1) + ' s' : Math.floor(ms / 60000) + 'm ' + Math.round(ms % 60000 / 1000) + 's';
const fmtUp = sec => { sec = Math.max(0, sec | 0); const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60); return d ? `${d}d ${h}h ${m}m` : h ? `${h}h ${m}m` : m ? `${m}m` : `${sec}s`; };
// fmtAx labels an axis tick: whole numbers, compact past 10,000, and decimals only on a small scale.
const fmtAx = v => Math.abs(v) >= 1e4 ? fmtN(v) : (+v.toFixed(2)).toLocaleString();
const fmtRate = v => v == null ? '–' : v < 10 ? v.toFixed(1) : Math.round(v).toLocaleString();
const pct = (a, b) => b ? (a / b * 100).toFixed(a / b < .1 ? 1 : 0) + '%' : '0%';
function tLabel(t, step, full) {
  const d = new Date(t * 1000), hm = d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
  if (full) {
    const end = new Date((t + step) * 1000), day = d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
    if (step >= 86400) return day;
    return `${day}, ${hm}–${end.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })}`;
  }
  if (step <= 900) return hm;
  if (step <= 3600) return d.getHours() === 0 ? d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) : hm;
  return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
}
// niceTop is the axis top for a maximum: four steps of 1, 2, 2.5 or 5 times a power of ten.
function niceTop(v) { if (!(v > 0)) return 4; const st = v / 4, e = Math.pow(10, Math.floor(Math.log10(st))), f = st / e; return (f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10) * e * 4; }

// chart draws a line or stacked-area chart into el: one y-axis, hairline grid,
// a crosshair with every series' value (pointer or arrow keys), a legend for
// two or more series and the data as a table on request. The frame is built
// once, so a refresh keeps the open table and the pointer's place.
function chart(el, o) {
  if (!el._viz) {
    el.innerHTML = `<div class="viz"><div class="viz-plot" tabindex="0" role="img"></div><div class="viz-tip" hidden></div></div><div class="viz-legend"></div><details class="viz-table"><summary>Show as table</summary><div class="tbl-scroll"></div></details>`;
    el._viz = { idx: -1 };
    const plot = $('.viz-plot', el);
    plot.addEventListener('pointermove', e => vizHover(el, e));
    plot.addEventListener('pointerleave', () => vizHide(el));
    plot.addEventListener('focus', () => vizShow(el, el._viz.idx >= 0 ? el._viz.idx : el._chart.t.length - 1));
    plot.addEventListener('blur', () => vizHide(el));
    plot.addEventListener('keydown', e => {
      const n = el._chart.t.length; let i = el._viz.idx < 0 ? n - 1 : el._viz.idx;
      if (e.key === 'ArrowLeft') i = Math.max(0, i - 1); else if (e.key === 'ArrowRight') i = Math.min(n - 1, i + 1); else if (e.key === 'Escape') { vizHide(el); return; } else return;
      e.preventDefault(); vizShow(el, i);
    });
    $('.viz-table', el).addEventListener('toggle', () => vizTable(el));
  }
  el._chart = o;
  const W = Math.max(240, $('.viz', el).clientWidth || el.clientWidth || 600), H = o.height || 180;
  const L = o.compact ? 34 : 46, R = 8, T = 8, B = 22, w = W - L - R, h = H - T - B, n = o.t.length;
  const x = i => L + (n < 2 ? w / 2 : i * w / (n - 1));
  const stacked = o.series.filter(s => s.stack), lines = o.series.filter(s => !s.stack);
  const cum = stacked.map(() => new Array(n).fill(0));
  stacked.forEach((s, k) => { for (let i = 0; i < n; i++) cum[k][i] = (k ? cum[k - 1][i] : 0) + (+s.vals[i] || 0); });
  let max = 0;
  if (cum.length) max = Math.max(max, ...cum[cum.length - 1]);
  for (const s of lines) for (const v of s.vals) if (v != null) max = Math.max(max, v);
  const top = niceTop(o.minMax ? Math.max(max, o.minMax) : max), y = v => T + h - Math.min(v, top) / top * h;
  let svg = `<svg width="${W}" height="${H}" viewBox="0 0 ${W} ${H}" aria-hidden="true">`;
  for (let k = 0; k <= 4; k++) {
    const v = top * k / 4, yy = Math.round(y(v)) + .5;
    svg += `<line class="grid" x1="${L}" x2="${W - R}" y1="${yy}" y2="${yy}"/><text class="ax" x="${L - 6}" y="${yy + 3.5}" text-anchor="end">${esc(o.fmt ? o.fmt(v, true) : fmtAx(v))}</text>`;
  }
  const ticks = Math.min(n, W < 420 ? 3 : 6);
  for (let k = 0; k < ticks; k++) {
    const i = ticks < 2 ? n - 1 : Math.round(k * (n - 1) / (ticks - 1));
    svg += `<text class="ax" x="${x(i)}" y="${H - 6}" text-anchor="${k === 0 ? 'start' : k === ticks - 1 ? 'end' : 'middle'}">${esc(tLabel(o.t[i], o.step))}</text>`;
  }
  const pts = arr => arr.map((v, i) => `${x(i).toFixed(1)} ${y(v).toFixed(1)}`);
  stacked.forEach((s, k) => {
    const up = pts(cum[k]), lo = k ? pts(cum[k - 1]).reverse() : [`${x(n - 1).toFixed(1)} ${T + h}`, `${x(0).toFixed(1)} ${T + h}`];
    svg += `<path class="area" style="fill:${s.color}" d="M${up.join(' L')} L${lo.join(' L')} Z"/><path class="ln" style="stroke:${s.color}" d="M${up.join(' L')}"/>`;
  });
  for (const s of lines) {
    // skipZero leaves a zero out of the line (an error count resting on the axis reads as trouble); a point with
    // no neighbour gets a dot, so a single value still shows.
    const drawn = s.vals.map(v => v == null || (s.skipZero && !v) ? null : v);
    let d = '', dots = '', areas = '', run = [];
    const endRun = () => {
      if (run.length > 1) {
        d += 'M' + run.map(i => `${x(i).toFixed(1)} ${y(drawn[i]).toFixed(1)}`).join(' L') + ' ';
        if (s.area) areas += `<path class="area" style="fill:${s.color}" d="M${run.map(i => `${x(i).toFixed(1)} ${y(drawn[i]).toFixed(1)}`).join(' L')} L${x(run[run.length - 1]).toFixed(1)} ${T + h} L${x(run[0]).toFixed(1)} ${T + h} Z"/>`;
      } else if (run.length) dots += `<circle class="pt" cx="${x(run[0]).toFixed(1)}" cy="${y(drawn[run[0]]).toFixed(1)}" r="3" style="fill:${s.color}"/>`;
      run = [];
    };
    drawn.forEach((v, i) => { if (v == null) endRun(); else run.push(i); });
    endRun();
    svg += `${areas}<path class="ln" style="stroke:${s.color}" d="${d}"/>${dots}`;
  }
  svg += `<line class="xhair" y1="${T}" y2="${T + h}" x1="0" x2="0" visibility="hidden"/><g class="xdots"></g></svg>`;
  const plot = $('.viz-plot', el);
  plot.innerHTML = svg;
  plot.setAttribute('aria-label', o.label || '');
  el._viz.geo = { x, y, n, W };
  const shown = o.series.filter(s => !s.hidden);
  $('.viz-legend', el).innerHTML = shown.length > 1 ? shown.map(s => `<span class="lg"><i class="${s.stack || s.area ? 'sw' : 'lk'}" style="--c:${s.color}"></i>${esc(s.name)}</span>`).join('') : '';
  if (el._viz.idx >= 0 && el._viz.on) vizShow(el, Math.min(el._viz.idx, n - 1));
  if ($('.viz-table', el).open) vizTable(el);
}
function vizHover(el, e) {
  const g = el._viz.geo; if (!g) return;
  const r = $('.viz-plot', el).getBoundingClientRect(), px = e.clientX - r.left;
  let best = 0, bd = Infinity;
  for (let i = 0; i < g.n; i++) { const d = Math.abs(g.x(i) - px); if (d < bd) { bd = d; best = i; } }
  vizShow(el, best);
}
function vizShow(el, i) {
  const o = el._chart, g = el._viz.geo; if (!o || !g || i < 0) return;
  el._viz.idx = i; el._viz.on = true;
  const xx = g.x(i), svg = $('.viz-plot svg', el);
  const xh = $('.xhair', svg); xh.setAttribute('x1', xx); xh.setAttribute('x2', xx); xh.setAttribute('visibility', 'visible');
  let cumv = 0;
  const rows = o.series.map(s => { const v = s.vals[i]; let yv = v; if (s.stack) { cumv += +v || 0; yv = cumv; } return { s, v, yv }; });
  $('.xdots', svg).innerHTML = rows.filter(r => !r.s.hidden && r.v != null).map(r => `<circle cx="${xx}" cy="${g.y(r.yv)}" r="4" style="fill:${r.s.color}"/>`).join('');
  const tip = $('.viz-tip', el);
  tip.innerHTML = `<div class="tt-h">${esc(tLabel(o.t[i], o.step, true))}</div>` + rows.map(r => `<div class="tt-r"><i style="--c:${r.s.color}"></i><b>${esc(r.v == null ? '–' : (o.fmt ? o.fmt(r.v) : fmtN(r.v)))}</b><span>${esc(r.s.name)}</span></div>`).join('') + (o.extra ? o.extra(i) : '');
  tip.hidden = false;
  const tw = tip.offsetWidth, left = xx + 12 + tw > g.W ? xx - 12 - tw : xx + 12;
  tip.style.left = Math.max(0, left) + 'px';
}
function vizHide(el) { el._viz.on = false; const t = $('.viz-tip', el); if (t) t.hidden = true; const xh = $('.xhair', el); if (xh) xh.setAttribute('visibility', 'hidden'); const d = $('.xdots', el); if (d) d.innerHTML = ''; }
function vizTable(el) {
  const o = el._chart, box = $('.viz-table .tbl-scroll', el); if (!o || !$('.viz-table', el).open) return;
  const rows = [];
  for (let i = o.t.length - 1; i >= 0; i--) {
    if (o.series.every(s => s.vals[i] == null || s.vals[i] === 0) && !o.keepEmpty) continue;
    rows.push(`<tr><th scope="row">${esc(tLabel(o.t[i], o.step, true))}</th>${o.series.map(s => `<td>${esc(s.vals[i] == null ? '–' : (o.fmt ? o.fmt(s.vals[i]) : fmtN(s.vals[i])))}</td>`).join('')}</tr>`);
  }
  box.innerHTML = rows.length ? `<table class="dtable"><thead><tr><th scope="col">Time</th>${o.series.map(s => `<th scope="col">${esc(s.name)}</th>`).join('')}</tr></thead><tbody>${rows.join('')}</tbody></table>` : '<div class="hint" style="padding:10px 12px">Nothing in this range.</div>';
}

function kpiSpark(vals, color) {
  const v = (vals || []).map(x => +x || 0), n = v.length;
  if (n < 2) return '<div class="kpi-spark"></div>';
  const top = Math.max(...v, 0) || 1, pts = v.map((x, i) => `${(i / (n - 1) * 100).toFixed(2)} ${(22 - x / top * 20).toFixed(2)}`);
  return `<svg class="kpi-spark" viewBox="0 0 100 24" preserveAspectRatio="none" aria-hidden="true" style="--c:${color}"><path class="a" d="M${pts.join(' L')} L100 24 L0 24 Z"/><path class="l" d="M${pts.join(' L')}"/></svg>`;
}
function kpi(label, ic, value, sub, vals, color, title) {
  return `<div class="kpi"${title ? ` title="${esc(title)}"` : ''}><div class="kpi-top"><span class="kpi-label">${esc(label)}</span>${icon(ic)}</div><div class="kpi-val">${esc(value)}</div><div class="kpi-sub">${sub || '&nbsp;'}</div>${vals ? kpiSpark(vals, color) : '<div class="kpi-spark"></div>'}</div>`;
}

async function loadDash(showBusy) {
  if (D.busy) return; D.busy = true;
  if (showBusy) $('#dash-body').classList.add('loading');
  try { D.data = await api('/api/dashboard?range=' + encodeURIComponent(D.range)); renderDash(); }
  catch (e) { if (showBusy) toastErr("Couldn't load the dashboard", e); }
  finally { D.busy = false; $('#dash-body').classList.remove('loading'); }
}
function renderDash() {
  const d = D.data; if (!d) return;
  $$('#dash-range button').forEach(b => b.setAttribute('aria-pressed', String(b.dataset.range === D.range)));
  $$('#gpu-metric button').forEach(b => b.setAttribute('aria-pressed', String(b.dataset.m === D.gpuMetric)));
  const c = d.cards, s = d.series, n = d.t.length;
  const total = new Array(n).fill(0).map((_, i) => DASH_SOURCES.reduce((a, [k]) => a + (+(s.requests[k] || [])[i] || 0), 0));
  const rangeName = { '1h': 'the last hour', '24h': 'the last 24 hours', '7d': 'the last 7 days', '30d': 'the last 30 days', all: 'all time' }[d.range];
  $('#dash-sub').textContent = d.since ? `${d.range === 'all' ? 'All time' : 'Showing ' + rangeName}, counted since ${new Date(d.since * 1000).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' })}` : 'No requests counted yet: they appear here as the chat and the API are used';
  const cachedPct = c.tokens_in ? Math.round(c.tokens_cached / c.tokens_in * 100) : 0;
  $('#dash-kpis').innerHTML = [
    kpi('Requests', 'activity', fmtN(c.requests), c.rejected ? `${fmtN(c.rejected)} rejected` : 'model requests', total, 'var(--accent)', `${c.requests.toLocaleString()} requests in ${rangeName}`),
    kpi('Errors', 'alert', fmtN(c.errors), `${pct(c.errors, c.requests)} error rate`, s.errors, 'var(--danger)', `${c.errors.toLocaleString()} failed requests`),
    kpi('Tokens in', 'download', fmtN(c.tokens_in), cachedPct ? `${cachedPct}% from the prompt cache` : 'prompt tokens', s.tokens_in, 'var(--accent)', `${c.tokens_in.toLocaleString()} prompt tokens`),
    kpi('Tokens out', 'upload', fmtN(c.tokens_out), c.tok_s ? `${fmtRate(c.tok_s)} tok/s on average` : 'generated tokens', s.tokens_out, 'var(--accent)', `${c.tokens_out.toLocaleString()} generated tokens`),
    kpi('In flight', 'zap', String(c.in_flight), c.queued ? `${c.queued} queued` : 'none queued', d.gauges.in_flight, 'var(--accent)', 'Requests running now; the line is the busiest moment of each step'),
    kpi('Uptime', 'clock', fmtUp(c.uptime_sec), `host up ${fmtUp(c.host_uptime_sec)}`, null, '', 'How long AI Hub has been running'),
  ].join('');

  const sum = k => (s.requests[k] || []).reduce((a, v) => a + (+v || 0), 0);
  $('#traffic-sub').textContent = DASH_SOURCES.map(([k, name]) => `${name} ${fmtN(sum(k))}`).join(' · ');
  chart($('#dash-traffic'), {
    t: d.t, step: d.step, height: 200, label: `Requests per ${stepName(d.step)} by source, with errors`,
    series: [...DASH_SOURCES.map(([k, name, color]) => ({ name, color, vals: s.requests[k] || [], stack: true })), { name: 'Errors', color: 'var(--danger)', vals: s.errors, skipZero: true }],
    extra: i => s.rejected[i] ? `<div class="tt-r"><i style="--c:var(--text-tertiary)"></i><b>${fmtN(s.rejected[i])}</b><span>Rejected</span></div>` : '',
  });
  const perSec = arr => arr.map(v => v == null ? null : v / d.step);
  chart($('#dash-tput'), {
    t: d.t, step: d.step, label: 'Prompt and generated tokens per second', fmt: (v, ax) => ax ? fmtAx(v) : fmtRate(v) + ' tok/s',
    series: [{ name: 'Prompt', color: 'var(--viz-1)', vals: perSec(s.tokens_in) }, { name: 'Generated', color: 'var(--viz-2)', vals: perSec(s.tokens_out) }],
  });
  const lat = d.latency;
  const latEl = $('#dash-lat');
  if (!latEl._stats) { latEl.innerHTML = '<div class="lat-stats"></div><div class="hint lat-wait"></div><div class="lat-chart"></div>'; latEl._stats = true; }
  $('.lat-stats', latEl).innerHTML = [['First token, median', lat.ttft_p50], ['First token, p95', lat.ttft_p95], ['Whole request, median', lat.dur_p50], ['Whole request, p95', lat.dur_p95]]
    .map(([k, v]) => `<div><span>${k}</span><b>${fmtMs(v)}</b></div>`).join('');
  // Waits for a model to load (load on request) aren't in the times above.
  const waitEl = $('.lat-wait', latEl);
  waitEl.hidden = !c.waited;
  waitEl.textContent = c.waited ? `Waited for a model to load: ${fmtN(c.waited)} request${c.waited === 1 ? '' : 's'}, ${fmtMs(c.wait_ms / c.waited)} on average (not counted above)` : '';
  chart($('.lat-chart', latEl), {
    t: d.t, step: d.step, label: 'Time to first token, median and 95th percentile', fmt: v => fmtMs(v),
    series: [{ name: 'Median', color: 'var(--viz-1)', vals: s.ttft_p50 }, { name: '95th percentile', color: 'var(--viz-2)', vals: s.ttft_p95 }],
  });
  renderDashModels(d);
  renderDashGPUs(d);
  renderDashAPI(d);
  renderDashEndpoints(d);
  renderDashEvents(d);
  renderDashStorage(d);
}
const stepName = st => st === 60 ? 'minute' : st === 900 ? '15 minutes' : st === 3600 ? 'hour' : st === 21600 ? '6 hours' : 'day';

function renderDashModels(d) {
  const ms = d.models.filter(m => m.state || m.requests);
  $('#dmodels-sub').textContent = `${d.models.filter(m => m.state === 'running').length} of ${d.models.filter(m => m.state).length} running`;
  const role = { image_reader: 'image reader', image_gen: 'images', tts: 'voice', prompt_enhancer: 'prompts', doc_embedder: 'docs search', doc_reranker: 'docs search' };
  const row = m => {
    const [label] = m.state ? stateOf(m.state) : [isCloud(m.name) ? 'Cloud' : 'Removed'];
    const lv = m.live, now = lv ? `${fmtRate(lv.tok_s)} tok/s · KV ${Math.round((lv.kv_cache || 0) * 100)}%${lv.processing || lv.deferred ? ` · ${lv.processing} busy${lv.deferred ? `, ${lv.deferred} queued` : ''}` : ''}` : '–';
    const loads = [m.load === 'on_demand' ? 'loads on request' : '', m.loads ? `${fmtN(m.loads)} load${m.loads === 1 ? '' : 's'}${m.load_avg_ms ? `, about ${fmtMs(m.load_avg_ms)} each` : ''}` : ''].filter(Boolean).join(' · ');
    return `<tr${m.state || isCloud(m.name) ? '' : ' class="gone"'}>
      <td data-l="Model"><b class="mono">${esc(shown(m.name))}</b>${role[m.role] ? ` <span class="chip">${role[m.role]}</span>` : ''}${loads ? `<div class="hint">${esc(loads)}</div>` : ''}${m.last_error && m.state !== 'running' ? `<div class="hint err">${esc(m.last_error)}</div>` : ''}</td>
      <td data-l="State"><span class="pill st-${esc(m.state || 'stopped')}"><span class="dot"></span>${esc(label)}</span></td>
      <td data-l="GPU" class="num">${(m.gpu_ids || []).join(', ') || '–'}</td>
      <td data-l="VRAM" class="num">${m.vram_mb ? fmtG1(m.vram_mb) : m.need_mb ? `<span class="dash-vram dim" title="${esc(`Needs about this when it runs: ${VRAM_SRC[m.vram_source] || m.vram_source}`)}">~${fmtG1(m.need_mb)}</span>` : '–'}</td>
      <td data-l="Requests" class="num">${fmtN(m.requests)}</td>
      <td data-l="Errors" class="num">${m.errors ? `<span class="bad">${fmtN(m.errors)}</span>` : '0'}</td>
      <td data-l="Tokens in / out" class="num">${fmtN(m.tokens_in)} / ${fmtN(m.tokens_out)}</td>
      <td data-l="Avg speed" class="num">${m.tok_s ? fmtRate(m.tok_s) + ' tok/s' : '–'}</td>
      <td data-l="First token" class="num">${fmtMs(m.latency.ttft_p50)}</td>
      <td data-l="Now" class="num">${now}</td>
      <td data-l="Uptime" class="num">${m.state === 'running' || m.state === 'unhealthy' ? fmtUp(m.uptime_sec) : '–'}${m.restarts ? ` · ${m.restarts} restart${m.restarts > 1 ? 's' : ''}` : ''}</td>
    </tr>`;
  };
  $('#dash-models').innerHTML = ms.length ? `<div class="tbl-scroll"><table class="dtable rows"><thead><tr><th>Model</th><th>State</th><th class="num">GPU</th><th class="num">VRAM</th><th class="num">Requests</th><th class="num">Errors</th><th class="num">Tokens in / out</th><th class="num">Avg speed</th><th class="num">First token</th><th class="num">Now</th><th class="num">Uptime</th></tr></thead><tbody>${ms.map(row).join('')}</tbody></table></div>`
    : '<div class="hint" style="padding:16px 18px">No instances yet. Add one on the Instances page.</div>';
}

const GPU_METRICS = {
  util: { name: 'Load', key: 'util', fmt: v => Math.round(v) + '%', max: 100 },
  mem: { name: 'VRAM', key: 'mem_mb', fmt: v => (v / 1024).toFixed(1) + ' GB' },
  temp: { name: 'Temperature', key: 'temp_c', fmt: v => Math.round(v) + '°C', max: 90 },
  power: { name: 'Power', key: 'power_w', fmt: v => Math.round(v) + ' W' },
};
function renderDashGPUs(d) {
  const g = d.gauges, box = $('#dash-gpus'), mt = GPU_METRICS[D.gpuMetric] || GPU_METRICS.util;
  $('#dgpus-sub').textContent = g.gpus.length ? `${mt.name} over the last ${g.step === 60 ? 'hour' : '24 hours'}, read every 15 seconds` : '';
  if (!g.gpus.length) { box.innerHTML = `<div class="hint">${g.gpu_error ? `Couldn't read GPU stats: ${esc(g.gpu_error)}` : 'No GPUs found: stats come from rocm-smi, nvidia-smi or (on a Mac) ioreg.'}</div>`; box._sig = ''; return; }
  const sig = g.gpus.map(x => x.index).join(',');
  if (box._sig !== sig) { box.innerHTML = `<div class="gpu-grid">${g.gpus.map(x => `<div class="gpu-card" data-i="${x.index}"><div class="gpu-h"></div><div class="gpu-c"></div><div class="gpu-f hint"></div></div>`).join('')}</div>`; box._sig = sig; }
  for (const x of g.gpus) {
    const card = $(`.gpu-card[data-i="${x.index}"]`, box), now = x.now || {};
    const memPct = now.mem_total_mb ? now.mem_used_mb / now.mem_total_mb : 0;
    $('.gpu-h', card).innerHTML = `<div class="gpu-t"><span class="bay-idx">${x.index}</span><span class="gpu-n">${esc(x.name || 'GPU')}</span></div>
      <div class="gpu-now"><span><b>${Math.round(now.util_pct || 0)}%</b> load</span><span><b>${((now.mem_used_mb || 0) / 1024).toFixed(1)}</b> / ${((now.mem_total_mb || 0) / 1024).toFixed(0)} GB</span>${now.temp_c ? `<span><b>${Math.round(now.temp_c)}°C</b></span>` : ''}${now.power_w ? `<span><b>${Math.round(now.power_w)} W</b></span>` : ''}</div>
      <div class="meter" role="img" aria-label="${Math.round(memPct * 100)}% of VRAM in use"><i style="width:${(memPct * 100).toFixed(1)}%;background:${memPct > .95 ? 'var(--danger)' : memPct > .85 ? 'var(--warning)' : 'var(--accent)'}"></i></div>`;
    const vals = x[mt.key] || [];
    chart($('.gpu-c', card), { t: g.t, step: g.step, height: 110, compact: true, label: `GPU ${x.index} ${mt.name}`, fmt: (v, ax) => mt.fmt(v), minMax: mt.max,
      series: [{ name: mt.name, color: 'var(--viz-1)', vals, area: true }] });
    $('.gpu-f', card).textContent = [x.peak_util ? `peak load ${Math.round(x.peak_util)}%` : '', x.peak_temp_c ? `${Math.round(x.peak_temp_c)}°C` : '', x.peak_power_w ? `${Math.round(x.peak_power_w)} W` : ''].filter(Boolean).join(' · ');
  }
}

function renderDashAPI(d) {
  const a = d.api, f = a.funnel, box = $('#dash-api');
  $('#dapi-sub').textContent = `${a.keys} key${a.keys === 1 ? '' : 's'}${a.keys ? '' : ': anyone on your network may call /v1'}`;
  let funnel;
  if (!f) funnel = `<div class="doc-state off">${icon('link', 'i')}<div><b>Not on the internet</b><span>Only your network reaches /v1. <a href="#config" data-goto="s-public">Network and internet</a> explains how to open it with Tailscale Funnel.</span></div></div>`;
  else if (f.state === 'on') funnel = `<div class="doc-state">${icon('check', 'i')}<div><b>Open to the internet</b><span class="mono" style="overflow-wrap:anywhere">${esc(f.url)}</span></div></div>`;
  else funnel = `<div class="doc-state down">${icon('alert', 'i')}<div><b>${esc({ no_key: 'Waiting for an API key', needs_approval: 'Waiting for approval in Tailscale', starting: 'Starting Funnel', error: "Funnel isn't running" }[f.state] || f.state)}</b><span>${esc(f.error || '')}</span></div></div>`;
  const stat = (k, v, cls) => `<div><span>${k}</span><b class="${cls || ''}">${v}</b></div>`;
  const capped = a.keys_period === 'today' && a.top_keys.some(k => k.daily_tokens), capCell = k => {
    if (!k.daily_tokens) return '<td class="num">–</td>';
    const used = k.tokens_in + k.tokens_out;
    return `<td class="num${used >= k.daily_tokens ? ' over' : ''}">${Math.floor(100 * used / k.daily_tokens)}% of ${fmtN(k.daily_tokens)}</td>`;
  };
  const keys = a.top_keys.length ? `<table class="dtable"><thead><tr><th>Key</th><th class="num">Requests</th><th class="num">Tokens in / out</th>${capped ? '<th class="num">Daily limit</th>' : ''}</tr></thead><tbody>${a.top_keys.map(k => `<tr><td>${esc(k.label)}</td><td class="num">${fmtN(k.requests)}</td><td class="num">${fmtN(k.tokens_in)} / ${fmtN(k.tokens_out)}</td>${capped ? capCell(k) : ''}</tr>`).join('')}</tbody></table>`
    : `<div class="hint">${a.keys ? `No key was used ${a.keys_period === 'today' ? 'today' : 'in the last 30 days'}.` : 'Keys are added in Settings > OpenAI API.'}</div>`;
  box.innerHTML = `${funnel}<div class="mini-stats">${stat('From the internet', fmtN(a.internet.requests))}${stat('Rejected', fmtN(a.internet.rejected), a.internet.rejected ? 'warn' : '')}${stat('Blocked now', a.blocked, a.blocked ? 'bad' : '')}${stat('From your network', fmtN(a.lan.requests))}</div>
    <div class="sub-h">Busiest keys, ${esc(a.keys_period)}</div>${keys}`;
}

function renderDashEndpoints(d) {
  const e = d.endpoints;
  $('#dash-end').innerHTML = e.length ? `<div class="tbl-scroll"><table class="dtable rows"><thead><tr><th>Endpoint</th><th class="num">Requests</th><th class="num">Errors</th><th class="num">Rejected</th><th class="num">Median</th><th class="num">p95</th></tr></thead><tbody>${e.map(x => `<tr>
    <td data-l="Endpoint">${esc(ROUTES[x.route] || x.route)}</td><td data-l="Requests" class="num">${fmtN(x.requests)}</td><td data-l="Errors" class="num">${x.errors ? `<span class="bad">${fmtN(x.errors)}</span>` : '0'}</td>
    <td data-l="Rejected" class="num">${fmtN(x.rejected)}</td><td data-l="Median" class="num">${fmtMs(x.latency.dur_p50)}</td><td data-l="p95" class="num">${fmtMs(x.latency.dur_p95)}</td></tr>`).join('')}</tbody></table></div>`
    : '<div class="hint" style="padding:16px 18px">No requests in this range.</div>';
}

const EV_STYLE = { error: ['alert', 'bad'], crash: ['alert', 'bad'], gave_up: ['alert', 'bad'], start_failed: ['alert', 'bad'], killed: ['alert', 'bad'], oom: ['alert', 'bad'],
  unhealthy: ['alert', 'warn'], restart: ['restart', 'warn'], ready: ['check', 'good'], stopped: ['stop', ''], funnel: ['link', ''], download: ['download', ''], config: ['sliders', ''], manager: ['power', ''],
  load: ['play', 'good'], idle_unload: ['moon', ''], evict: ['layers', ''], load_fail: ['alert', 'bad'],
  tool_failed: ['alert', 'warn'], tool_denied: ['x', ''], tool_changed: ['lock', 'warn'] };
function renderDashEvents(d) {
  const box = $('#dash-events');
  box.innerHTML = d.events.length ? `<ul class="feed">${d.events.map(e => { const [ic, cls] = EV_STYLE[e.kind] || ['activity', '']; const at = new Date(e.t * 1000);
    return `<li class="${cls}">${icon(ic)}<div><span>${e.model ? `<b class="mono">${esc(e.model)}</b> ` : ''}${esc(e.msg)}</span><time datetime="${at.toISOString()}" title="${esc(at.toLocaleString())}">${esc(relTime(e.t * 1000))}</time></div></li>`; }).join('')}</ul>`
    : '<div class="hint" style="padding:16px 18px">Nothing has happened yet.</div>';
}

function renderDashStorage(d) {
  const st = d.storage, box = $('#dash-store'); if (!st) { box.innerHTML = ''; return; }
  const stat = (k, v) => `<div><span>${k}</span><b>${v}</b></div>`;
  const made = `${stat('Pictures made', fmtN(st.pictures))}${stat('Read aloud', `${fmtN(st.speech)} parts`)}${st.transcriptions ? stat('Transcribed', fmtN(st.transcriptions)) : ''}`;
  if (st.computing) { box.innerHTML = `<div class="hint">Computing… reading the disks and model files.</div><div class="mini-stats">${made}</div>`; return; }
  const disks = (st.disks || []).map(k => { const used = k.total_mb - k.free_mb, p = k.total_mb ? used / k.total_mb : 0;
    return `<div class="disk"><div class="disk-h"><span class="mono">${esc(k.mount)}</span><span>${fmtSize(k.free_mb)} free of ${fmtSize(k.total_mb)}</span></div><div class="meter"><i style="width:${(p * 100).toFixed(1)}%;background:${p > .95 ? 'var(--danger)' : p > .85 ? 'var(--warning)' : 'var(--accent)'}"></i></div><div class="hint">${k.models_mb ? `Models ${fmtSize(k.models_mb)}` : 'No models here'}${k.downloads ? ' · downloads go here' : ''}</div></div>`; }).join('');
  box.innerHTML = `${disks}<div class="mini-stats">${stat('Model files', `${st.model_files} · ${fmtSize(st.models_mb)}`)}${st.models_in_ram_mb != null ? stat('Model files in RAM', `${fmtSize(st.models_in_ram_mb)} in the page cache`) : ''}${st.history ? stat('Chat database', fmtBytes(st.chat_db_bytes)) + stat('Chats', `${fmtN(st.chats)} · ${fmtN(st.messages)} messages`) + stat('Stored by the API', `${fmtN(st.responses + st.stored_completions)} replies · ${fmtN(st.conversations)} conversations`) : stat('Chat database', 'off')}${made}</div>`;
}

$('#dash-range').addEventListener('click', e => { const b = e.target.closest('[data-range]'); if (!b || b.dataset.range === D.range) return; D.range = b.dataset.range; pref('aihub-dash-range', D.range); loadDash(true); });
$('#gpu-metric').addEventListener('click', e => { const b = e.target.closest('[data-m]'); if (!b) return; D.gpuMetric = b.dataset.m; pref('aihub-dash-gpu', D.gpuMetric); renderDash(); });
$('#dash-api').addEventListener('click', e => { const a = e.target.closest('[data-goto]'); if (!a) return; e.preventDefault(); go('config'); setTimeout(() => { const s = $('#' + a.dataset.goto); if (s) s.scrollIntoView({ behavior: 'smooth', block: 'start' }); }, 300); });
let dashResize = 0;
window.addEventListener('resize', () => { clearTimeout(dashResize); dashResize = setTimeout(() => { if (S.page === 'dashboard') renderDash(); }, 150); });

/* ===== chat: state ===== */
/* A chat's params hold only what that chat sets itself: Chat settings (applied
   with Apply), the composer's thinking and size. Anything it leaves out comes
   from the general chat settings (Settings, Chat), then from the instance. */
const COMPOSER_DEFAULTS = { think: true, size: '1024x1024' };
const C = { list: [], folders: [], q: '', cur: null, detail: null, draft: null, es: null, streamMsg: null, att: [], props: {}, sending: false, inited: false, warn: null, openThink: new Set(), edit: {}, drag: null, inlineEdit: false, pid: null };
/* curKey is where the open chat is remembered: per project in a project, else lm-chat-cur. */
const curKey = () => C.pid ? 'aihub-pchat-' + C.pid : 'aihub-chat-cur';
/* FOPEN holds the folders open in the history (lm-folders-open); a folder starts collapsed. Not pruned to the folders
   listed: another account may use this browser. */
const FOPEN = new Set((() => { try { const a = JSON.parse(pref('aihub-folders-open') || '[]'); return Array.isArray(a) ? a : []; } catch (_) { return []; } })());
function setFolderOpen(id, open) {
  FOPEN.delete(id); if (open) FOPEN.add(id);
  while (FOPEN.size > 400) FOPEN.delete(FOPEN.values().next().value);
  pref('aihub-folders-open', FOPEN.size ? JSON.stringify([...FOPEN]) : null);
}
const folderById = id => (id && C.folders.find(f => f.id === id)) || null;
const fineMQ = matchMedia('(hover: hover) and (pointer: fine)'), fineDrag = () => fineMQ.matches;
const appliedParams = () => (C.detail ? C.detail.chat.params : C.draft && C.draft.params) || {};
const curParams = () => ({ ...COMPOSER_DEFAULTS, ...appliedParams() });
/* panelParams is what Chat settings show: the applied params with the edits not applied yet (null: back to the general setting). */
const panelParams = () => { const p = { ...appliedParams() }; for (const [k, v] of Object.entries(C.edit)) { if (v === null) delete p[k]; else p[k] = v; } return p; };
const editsPending = () => Object.keys(C.edit).length > 0;
const chatGen = () => S.chatGen || {};
const genSys = p => p.sys_general !== false ? (chatGen().system_prompt || '') : '';
try { ['aihub-chat-defaults', 'aihub-voice', 'aihub-voice-lang'].forEach(k => localStorage.removeItem(k)); } catch (_) {}
const curInstance = () => C.detail ? C.detail.chat.instance : C.draft.instance;
const curMsgs = () => C.detail ? C.detail.messages : [];
const variant = m => (m.variants || [])[m.vi] || (m.variants || [])[m.variants.length - 1] || { content: '', status: 'done' };
const NOW = () => Date.now(), MIN = 6e4, HOUR = 36e5, DAY = 864e5;

/* ===== chat: markdown (escape first, then format, so model output can never inject HTML) ===== */
const KW = 'func return if else for range go defer var const type struct interface package import map chan select case switch break continue nil true false def class from as with try except raise lambda yield async await let function new this null undefined export default while do in of fi then echo local location server listen proxy_pass fn pub use mut impl enum match where SELECT FROM WHERE INSERT UPDATE DELETE JOIN'.split(' ');
const HASH_LANGS = ['py', 'python', 'bash', 'sh', 'shell', 'zsh', 'yaml', 'yml', 'toml', 'nginx', 'ruby', 'rb', 'dockerfile', 'perl', 'r', 'conf', 'ini'];
function hl(code, lang) {
  lang = (lang || '').toLowerCase();
  if (!lang || lang === 'text' || lang === 'txt' || lang === 'plaintext' || code.length > 60000) return esc(code);
  const com = HASH_LANGS.includes(lang) ? '#[^\\n]*' : lang === 'sql' ? '--[^\\n]*' : '\\/\\/[^\\n]*|\\/\\*[\\s\\S]*?\\*\\/';
  const re = new RegExp(`(${com})|("(?:\\\\.|[^"\\\\\\n])*"|'(?:\\\\.|[^'\\\\\\n])*'|\`[^\`]*\`)|\\b(\\d+(?:\\.\\d+)?)\\b|\\b([A-Za-z_]\\w*)(?=\\s*\\()|\\b([A-Za-z_]\\w*)\\b`, 'g');
  let out = '', last = 0, m;
  while ((m = re.exec(code))) {
    out += esc(code.slice(last, m.index)); last = re.lastIndex;
    const [t, c, s, n, f, w] = m;
    out += c ? `<span class="tk-c">${esc(t)}</span>` : s ? `<span class="tk-s">${esc(t)}</span>` : n ? `<span class="tk-n">${t}</span>`
      : f ? `<span class="${KW.includes(f) ? 'tk-k' : 'tk-f'}">${esc(t)}</span>` : KW.includes(w) ? `<span class="tk-k">${esc(t)}</span>` : esc(t);
  }
  return out + esc(code.slice(last));
}
/* emph turns escaped text's **bold**, *em*, _em_ and ~~del~~ into tags. */
function emph(h) {
  return h
    .replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[^*\w])\*([^*\n]+)\*(?!\w)/g, '$1<em>$2</em>')
    .replace(/(^|\s)_([^_\n]+)_(?=\s|$|[.,;:!?])/g, '$1<em>$2</em>')
    .replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
}
/* inline formats one line. Code spans, then [text](url) links, then bare
   addresses are taken out of the raw text first and each built once from its
   own escaped parts, so no pattern ever runs over HTML made here: a crafted
   address can't end up inside another link's href and add attributes. */
function inline(s) {
  const kept = [];
  const keep = html => { kept.push(html); return `\u0001${kept.length - 1}\u0001`; };
  const back = h => h.replace(/\u0001(\d+)\u0001/g, (_, i) => kept[+i]);
  const link = (url, html) => `<a href="${esc(url)}" target="_blank" rel="noopener noreferrer">${html}</a>`;
  s = s.replace(/\u0001/g, '').replace(/`([^`\n]+)`/g, (_, c) => keep(`<code>${esc(c)}</code>`))
    .replace(/\[([^\]\n]+)\]\((https?:\/\/[^\s)]+)\)/g, (_, text, url) => keep(link(url, back(emph(esc(text))))))
    .replace(/(^|[\s(])(https?:\/\/[^\s<>"')\u0001]*[^\s<>"').,;:!?*\u0001])/g, (_, pre, url) => pre + keep(link(url, esc(url))));
  return back(emph(esc(s)));
}
/* ===== chat: math and diagrams =====
   KaTeX and Mermaid load only once a reply holds math or a diagram. Until then,
   and whenever one can't be drawn, the source shows as text or code. */
const KATEX = '/static/vendor/katex-0.19.1/', MERMAID = '/static/vendor/mermaid-12.3.0/';
/* No shared macros object: \gdef in one formula would write into it. */
const KATEX_OPTS = { throwOnError: true, strict: 'ignore', trust: false, maxSize: 20, maxExpand: 1000, output: 'htmlAndMathml' };
const MATH = { state: '', cache: new Map() };
/* A $ opens inline math only after these (or at a line start), and nothing
   word-like may touch either $: so $5 and $10, $100-$200 and US$5 stay text. */
const MATH_OPEN = /[\s([{"'“‘«*~]/, MATH_WORD = /[\p{L}\p{N}_$]/u, CODE_SPAN = /`[^`\n]+`/y;
/* findClose is where delim next starts from k, skipping backslash pairs (\$, \\), or -1. */
function findClose(s, k, delim, oneLine) {
  for (; k < s.length; k++) {
    if (s.startsWith(delim, k)) return k;
    if (oneLine && s[k] === '\n') return -1;
    if (s[k] === '\\' && s[k + 1] !== '\n') k++;
  }
  return -1;
}
/* takeMath swaps each closed $$…$$, \[…\], \(…\) and $…$ for \u0002n\u0002
   (pushing it to math), leaving inline code, code-block placeholders and
   quoted lines (md() reads those itself) alone. An unclosed delimiter stays
   text, so a formula still streaming in shows as source, never half drawn.
   live: a closing $ at the very end isn't trusted yet (a letter may follow). */
function takeMath(s, math, live) {
  let out = '', from = 0;
  const usable = (a, b) => { const t = s.slice(a, b); return t.trim() && !/[`\u0000]/.test(t); };
  const put = (a, b, tex, d) => { out += s.slice(from, a) + `\u0002${math.length}\u0002`; math.push({ tex, d, raw: s.slice(a, b) }); from = b; };
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (c === '>' && (i === 0 || s[i - 1] === '\n')) { const e = s.indexOf('\n', i); if (e < 0) break; i = e; continue; }
    if (c === '`') { CODE_SPAN.lastIndex = i; if (CODE_SPAN.test(s)) i = CODE_SPAN.lastIndex - 1; continue; }
    if (c === '\\') {
      const n = s[i + 1];
      if (n === '[' || n === '(') {
        const e = findClose(s, i + 2, n === '[' ? '\\]' : '\\)', false);
        if (e > 0 && usable(i + 2, e) && (n === '[' || !s.slice(i + 2, e).includes('\n\n'))) { put(i, e + 2, s.slice(i + 2, e), n === '['); i = e + 1; continue; }
      }
      if (n === '$' || n === '\\' || n === '[' || n === '(') i++;
      continue;
    }
    if (c !== '$') continue;
    if (s[i + 1] === '$') {
      const e = findClose(s, i + 2, '$$', false);
      if (e > 0 && usable(i + 2, e)) { put(i, e + 2, s.slice(i + 2, e), true); i = e + 1; } else i++;
      continue;
    }
    const p = s[i - 1], n = s[i + 1];
    if ((p === undefined || MATH_OPEN.test(p)) && n && !/[\s\d$]/.test(n)) {
      const e = findClose(s, i + 1, '$', true);
      if (e > 0 && !/\s/.test(s[e - 1]) && usable(i + 1, e) && (e + 1 < s.length ? !MATH_WORD.test(s[e + 1]) : !live)) { put(i, e + 1, s.slice(i + 1, e), false); i = e; }
    }
  }
  return out + s.slice(from);
}
const mathSrc = (x, pending) => `<span class="math-src${x.d ? ' d' : ''}"${pending ? ` data-tex="${esc(x.tex)}"${x.d ? ' data-d="1"' : ''}` : ''}>${esc(x.raw)}</span>`;
/* mathHtml draws one formula, or shows its source while KaTeX loads (marked
   data-tex, so fillMath can draw it in place later) and when it doesn't parse. */
function mathHtml(x) {
  if (MATH.state !== 'ready') { ensureKatex(); return mathSrc(x, MATH.state !== 'failed'); }
  const key = (x.d ? 'D' : 'I') + x.tex;
  let h = MATH.cache.get(key);
  if (h === undefined) {
    try { h = katex.renderToString(x.tex, { ...KATEX_OPTS, displayMode: x.d }); } catch (_) { h = null; }
    if (MATH.cache.size >= 500) MATH.cache.delete(MATH.cache.keys().next().value);
    MATH.cache.set(key, h);
  }
  // KaTeX with trust off emits only its own markup (no links, scripts or styles from the TeX).
  return h === null ? mathSrc(x) : h;
}
function ensureKatex() {
  if (MATH.state) return;
  MATH.state = 'loading';
  const load = (tag, attrs) => new Promise((ok, fail) => { const el = Object.assign(document.createElement(tag), attrs); el.onload = ok; el.onerror = () => fail(new Error((attrs.src || attrs.href) + " didn't load")); document.head.appendChild(el); });
  Promise.all([load('link', { rel: 'stylesheet', href: KATEX + 'katex.min.css' }), load('script', { src: KATEX + 'katex.min.js' })])
    .then(() => { if (!window.katex) throw new Error('katex.min.js defined no katex'); MATH.state = 'ready'; fillMath(); })
    .catch(e => { MATH.state = 'failed'; console.warn("KaTeX didn't load, so formulas stay as text:", e); $$('.math-src[data-tex]').forEach(el => el.removeAttribute('data-tex')); });
}
/* fillMath draws the formulas rendered as source while KaTeX was loading. */
function fillMath() {
  $$('.math-src[data-tex]').forEach(el => { el.outerHTML = mathHtml({ tex: el.dataset.tex, d: !!el.dataset.d, raw: el.textContent }); });
}

/* Mermaid draws after a reply has finished (not while it streams), one
   diagram at a time, cached by theme and source. */
const MMD = { lib: null, failed: false, cache: new Map(), bad: new Set(), n: 0, queue: Promise.resolve(), theme: '' };
const mmdTheme = () => document.documentElement.getAttribute('data-theme') === 'light' ? 'default' : 'dark';
const mmdKey = src => mmdTheme() + '\u0000' + src;
const codeHtml = (code, lang) => `<div class="codeblock"><div class="codeblock-head"><span>${esc(lang || 'code')}</span><button class="btn btn-sm btn-ghost" data-copycode>${icon('copy')}Copy</button></div><pre><code>${hl(code, lang)}</code></pre></div>`;
const mmdHint = () => `<div class="mmd-hint">${MMD.failed ? "Diagram couldn't be drawn: this browser can't run the diagram library (Safari 17.4 or newer, or a current Chrome or Firefox, can)." : "Diagram couldn't be drawn"}</div>`;
const mmdPlain = (src, failed) => `<div class="mmd"${failed ? ' data-state="failed"' : ''} data-src="${esc(src)}">${codeHtml(src, 'mermaid')}${failed ? mmdHint() : ''}</div>`;
/* mmdDrawn is a drawn diagram with its code a click away. The SVG isn't
   escaped: it is markup, made by mermaid at securityLevel 'strict', which
   sanitizes labels and leaves out scripts and click handlers. Its min-width
   keeps a wide diagram from shrinking below 60%: it scrolls instead. */
function mmdDrawn(src, svg) {
  const w = +((svg.match(/max-width:\s*([\d.]+)px/) || [])[1] || 0);
  return `<div class="mmd" data-state="done" data-src="${esc(src)}"><div class="codeblock"><div class="codeblock-head"><span>mermaid</span><span class="mmd-acts"><button class="btn btn-sm btn-ghost" data-mmdview>${icon('term')}Code</button><button class="btn btn-sm btn-ghost" data-copycode>${icon('copy')}Copy</button></span></div><div class="mmd-svg"${w ? ` style="--mmd-w:${Math.round(w)}px"` : ''}>${svg}</div><pre hidden><code>${hl(src, 'mermaid')}</code></pre></div></div>`;
}
function mmdHtml(src) {
  const svg = MMD.cache.get(mmdKey(src));
  return svg ? mmdDrawn(src, svg) : mmdPlain(src, MMD.failed || MMD.bad.has(src));
}
const mermaidLib = () => MMD.lib || (MMD.lib = import(MERMAID + 'mermaid.esm.min.mjs').then(m => m.default));
function renderMermaid(root) {
  if (!root || MMD.failed) return;
  const els = $$('.mmd:not([data-state]), .mmd[data-state="stale"]', root).filter(el => !el.closest('.md.caret'));
  if (!els.length) return;
  els.forEach(el => { el.dataset.state = 'queued'; });
  MMD.queue = MMD.queue.then(async () => {
    let mm;
    try { mm = await mermaidLib(); } catch (e) {
      MMD.failed = true; console.warn("Mermaid didn't load, so diagrams stay as code:", e);
      $$('.mmd:not([data-state="failed"])').forEach(el => { el.outerHTML = mmdPlain(el.dataset.src, true); });
      return;
    }
    for (const el of els) if (el.isConnected) await drawMermaid(mm, el);
  });
}
async function drawMermaid(mm, el) {
  const src = el.dataset.src, theme = mmdTheme(), key = mmdKey(src);
  let svg = MMD.cache.get(key);
  if (!svg && !MMD.bad.has(src)) {
    if (MMD.theme !== theme) {
      const font = getComputedStyle(document.documentElement).getPropertyValue('--font-sans').trim();
      mm.initialize({ startOnLoad: false, securityLevel: 'strict', suppressErrorRendering: true, layout: 'dagre', look: 'classic', theme, fontFamily: font });
      MMD.theme = theme;
    }
    const id = 'mmd' + (++MMD.n);
    try {
      if (await mm.parse(src, { suppressErrors: true }) === false) throw new Error('not a diagram');
      ({ svg } = await mm.render(id, src));
      if (MMD.cache.size >= 100) MMD.cache.delete(MMD.cache.keys().next().value);
      MMD.cache.set(key, svg);
    } catch (_) {
      MMD.bad.add(src); svg = '';
      const left = document.getElementById('d' + id); if (left) left.remove();
    }
  }
  if (el.isConnected) el.outerHTML = svg ? mmdDrawn(src, svg) : mmdPlain(src, true);
}
/* rethemeMermaid redraws drawn diagrams in the new theme (the old one shows until then). */
function rethemeMermaid() {
  const els = $$('.mmd[data-state="done"]'); if (!els.length) return;
  els.forEach(el => { el.dataset.state = 'stale'; });
  renderMermaid(document);
}

/* md renders a reply. live: it is still streaming. ctx is shared with the
   quotes it renders inside itself. */
function md(src, live, ctx) {
  const top = !ctx; ctx = ctx || { math: [] };
  const blocks = [];
  src = String(src || '').replace(/\r\n/g, '\n');
  if (top) src = src.replace(/[\u0000\u0002]/g, ''); // our placeholders, below
  src = src.replace(/(^|\n)```([\w+#.-]*)[^\n]*\n([\s\S]*?)(?:\n```[ \t]*(?=\n|$)|$(?![\s\S]))/g, (_, pre, lang, code) => { blocks.push({ lang, code }); return `${pre}\u0000${blocks.length - 1}\u0000`; });
  src = takeMath(src, ctx.math, live);
  const L = src.split('\n'), out = []; let para = [];
  const flush = () => { if (para.length) { out.push(`<p>${para.map(inline).join('<br>')}</p>`); para = []; } };
  for (let i = 0; i < L.length; i++) {
    const l = L[i]; let m;
    if ((m = l.match(/^\u0000(\d+)\u0000$/))) { flush(); const b = blocks[+m[1]]; out.push(b.lang.toLowerCase() === 'mermaid' ? mmdHtml(b.code) : codeHtml(b.code, b.lang)); continue; }
    if (!l.trim()) { flush(); continue; }
    if ((m = l.match(/^(#{1,4})\s+(.*)$/))) { flush(); const h = Math.min(5, m[1].length + 2); out.push(`<h${h}>${inline(m[2])}</h${h}>`); continue; }
    if (/^\s*(-{3,}|\*{3,}|_{3,})\s*$/.test(l)) { flush(); out.push('<hr>'); continue; }
    if (l.trim().startsWith('|') && L[i + 1] && /^\s*\|?\s*:?-{2,}/.test(L[i + 1])) {
      flush(); const row = r => r.trim().replace(/^\||\|$/g, '').split('|').map(c => c.trim());
      const head = row(l); i += 2; const body = [];
      while (i < L.length && L[i].trim().startsWith('|')) body.push(row(L[i++]));
      i--; out.push(`<div class="tbl"><table><thead><tr>${head.map(c => `<th>${inline(c)}</th>`).join('')}</tr></thead><tbody>${body.map(r => `<tr>${r.map(c => `<td>${inline(c)}</td>`).join('')}</tr>`).join('')}</tbody></table></div>`); continue;
    }
    if ((m = l.match(/^(\s*)([-*+]|\d+[.)])\s+/))) {
      flush(); const ordered = /\d/.test(m[2]), items = [];
      while (i < L.length && (m = L[i].match(/^(\s*)([-*+]|\d+[.)])\s+(.*)$/))) {
        let text = m[3]; const ind = m[1].length; i++;
        while (i < L.length && L[i].trim() && !/^\s*([-*+]|\d+[.)])\s+/.test(L[i]) && /^\s{2,}/.test(L[i])) text += ' ' + L[i++].trim();
        const task = text.match(/^\[([ xX])\]\s+(.*)$/);
        items.push(`<li${ind >= 2 ? ' style="margin-left:1.2em"' : ''}>${task ? `<input type="checkbox" disabled ${task[1] !== ' ' ? 'checked' : ''}> ${inline(task[2])}` : inline(text)}</li>`);
      }
      i--; out.push(`<${ordered ? 'ol' : 'ul'}>${items.join('')}</${ordered ? 'ol' : 'ul'}>`); continue;
    }
    if (l.startsWith('>')) { flush(); const q = []; while (i < L.length && L[i].startsWith('>')) q.push(L[i++].replace(/^>\s?/, '')); i--; out.push(`<blockquote>${md(q.join('\n'), false, ctx)}</blockquote>`); continue; }
    para.push(l);
  }
  flush();
  const html = out.join('');
  return top ? html.replace(/\u0002(\d+)\u0002/g, (_, n) => ctx.math[+n] ? mathHtml(ctx.math[+n]) : '') : html;
}


/* ===== chat: rendering ===== */
function relTime(t) { const d = NOW() - t; if (d < HOUR) return Math.max(1, Math.round(d / MIN)) + 'm'; if (d < DAY) return Math.round(d / HOUR) + 'h'; if (d < 7 * DAY) return Math.round(d / DAY) + 'd'; return new Date(t).toLocaleDateString(undefined, { month: 'short', day: 'numeric' }); }
function groupOf(c) {
  if (c.pinned) return 'Pinned';
  const start = new Date(); start.setHours(0, 0, 0, 0); const t0 = start.getTime();
  if (c.updated_at >= t0) return 'Today'; if (c.updated_at >= t0 - DAY) return 'Yesterday';
  if (c.updated_at >= t0 - 7 * DAY) return 'Previous 7 days'; if (c.updated_at >= t0 - 30 * DAY) return 'Previous 30 days'; return 'Older';
}
function markQ(text, q) { const t = esc(text); if (!q) return t; return t.replace(new RegExp(esc(q).replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'ig'), x => `<mark>${x}</mark>`); }
/* histRow is one chat in the history: chip shows its folder (search results), pin marks a pinned chat inside a folder. */
function histRow(c, q, { chip = false, pin = false } = {}) {
  const f = chip ? folderById(c.folder_id) : null, pj = chip && inProject(c) ? projById(c.project_id) : null;
  const fc = f ? `<span class="fchip" title="In the folder ${esc(f.name)}">${icon('folder')}<span>${esc(f.name)}</span></span>` : pj ? `<span class="fchip" title="In the project ${esc(pj.name)}">${icon('files')}<span>${esc(pj.name)}</span></span>` : '';
  return `<div class="hist-item${c.id === C.cur ? ' on' : ''}" data-id="${esc(c.id)}"${!q && fineDrag() ? ' draggable="true"' : ''}>
      <button class="open" data-open="${esc(c.id)}" title="${esc(c.title)}"><span class="t">${c.streaming ? '<span class="gen-dot" title="Replying"></span>' : ''}${pin && c.pinned ? icon('pin') : ''}<span class="tt">${markQ(c.title, q)}</span>${fc}</span>${q && c.snippet ? `<span class="snip">${markQ(c.snippet, q)}</span>` : ''}</button>
      <button class="icon-btn more" data-hmenu="${esc(c.id)}" aria-label="Actions for ${esc(c.title)}" aria-haspopup="menu">${icon('more', 'i')}</button>
    </div>`;
}
function renderHist() {
  // Don't pull a rename field or a dragged row out from under the user; finishing re-renders.
  const ae = document.activeElement;
  if (C.drag || (C.inlineEdit && ae && ae.classList.contains('hist-rename'))) return;
  const q = C.q.trim(), list = $('#hist-list');
  if (q) {
    list.innerHTML = C.list.length ? '<div class="hist-group">Results</div>' + C.list.map(c => histRow(c, q, { chip: true })).join('')
      : `<div class="empty" style="padding:30px 10px">No chat mentions “${esc(q)}”.</div>`;
    return;
  }
  if (!C.list.length && !C.folders.length) { list.innerHTML = '<div class="empty" style="padding:30px 10px">Your chats will show up here.</div>'; return; }
  const inFolder = {}, loose = [], inProj = {};
  C.list.forEach(c => inProject(c) ? (inProj[c.project_id] ||= []).push(c) : folderById(c.folder_id) ? (inFolder[c.folder_id] ||= []).push(c) : loose.push(c));
  const draftIn = !C.cur && C.draft && folderById(C.draft.folder) ? C.draft.folder : '';
  const curIn = draftIn || ((C.cur && C.list.find(c => c.id === C.cur)) || {}).folder_id || '', drag = fineDrag();
  const folders = C.folders.map(f => {
    const open = FOPEN.has(f.id), chats = (inFolder[f.id] || []).sort((a, b) => (b.pinned - a.pinned) || (b.updated_at - a.updated_at));
    const draft = draftIn === f.id ? '<div class="hist-item on"><button class="open" data-draft="1"><span class="t"><span class="tt">New chat</span></span></button></div>' : '';
    const body = draft + chats.map(c => histRow(c, '', { pin: true })).join('') || `<div class="hist-fempty">${drag ? 'Drag chats here, or use' : 'Use'} “Move to folder” in a chat's menu.</div>`;
    return `<div class="hist-fold${open ? ' open' : ''}${curIn === f.id ? ' has-cur' : ''}" data-fid="${esc(f.id)}">
      <div class="hist-fhead" data-fdrop="${esc(f.id)}"${drag ? ' draggable="true"' : ''}>
        <button class="fopen" data-ftoggle="${esc(f.id)}" aria-expanded="${open}" title="${esc(f.name)}">${icon('chev', 'i chev')}${icon('folder', 'i fi')}<span class="nm">${esc(f.name)}</span><span class="n">${f.chats || ''}</span></button>
        <button class="icon-btn more" data-fmenu="${esc(f.id)}" aria-label="Actions for the folder ${esc(f.name)}" aria-haspopup="menu">${icon('more', 'i')}</button>
      </div>${open ? `<div class="hist-fchats" data-fdrop="${esc(f.id)}">${body}</div>` : ''}
    </div>`;
  }).join('');
  const groups = {}; loose.forEach(c => (groups[groupOf(c)] ||= []).push(c));
  const looseHtml = ['Pinned', 'Today', 'Yesterday', 'Previous 7 days', 'Previous 30 days', 'Older'].filter(k => groups[k]).map(k => `<div class="hist-group">${k}</div>` + groups[k].map(c => histRow(c, '')).join('')).join('');
  // Project chats live in their project; the history links to the projects.
  const pids = Object.keys(inProj).sort((a, b) => Math.max(...inProj[b].map(c => c.updated_at)) - Math.max(...inProj[a].map(c => c.updated_at)));
  const docsHtml = pids.length ? '<div class="hist-group">Docs</div>' + pids.map(id => { const pj = projById(id), n = inProj[id].length;
    return `<div class="hist-item hist-proj"><button class="open" data-gproj="${esc(id)}" title="Open the project ${esc(pj ? pj.name : '')}"><span class="t">${icon('files')}<span class="tt">${esc(pj ? pj.name : 'Project')}</span><span class="n">${n}</span></span></button></div>`; }).join('') : '';
  list.innerHTML = (folders ? `<div class="hist-folders">${folders}</div>` : '') + docsHtml + `<div class="hist-loose">${looseHtml}</div>`;
}
async function propsOf(name) {
  if (isCloud(name)) return cloudProps(name);
  const x = byName(name); if (!x || (x.state !== 'running' && !sleeping(x)) || isImageGen(x)) return null;
  // A sleeping model answers with what its last run said (start -1).
  const start = x.state === 'running' ? Math.round(Date.now() / 1000 - (x.uptime_sec || 0)) : -1, c = C.props[name];
  if (c && Math.abs(c.start - start) < 10) return c.p;
  try { const p = await api(`/api/instances/${encodeURIComponent(name)}/props`); C.props[name] = { p, start }; return p; } catch (_) { if (start === -1) C.props[name] = { p: null, start }; return null; }
}
const cachedProps = name => isCloud(name) ? cloudProps(name) : (C.props[name] || {}).p || null;
function ctxUse() {
  const msgs = curMsgs();
  for (let i = msgs.length - 1; i >= 0; i--) {
    const m = msgs[i]; if (m.role !== 'assistant') continue;
    const s = variant(m).stats; if (s && s.prompt_tok) return s.prompt_tok + (s.tok || 0);
    break;
  }
  const chars = genSys(curParams()).length + (curParams().sys || '').length + msgs.reduce((a, m) => a + (m.role === 'user' ? m.content.length : variant(m).content.length), 0);
  const files = msgs.reduce((s, m) => s + (m.attachments || []).reduce((t, a) => t + (a.kind === 'file' ? Math.ceil((a.text_size || a.size) / 4) : 0), 0), 0);
  return Math.round(chars / 3.6) + files;
}
function renderHead() {
  const name = curInstance(), x = byName(name), pm = x ? parseModel(x.model) : null, p = cachedProps(name);
  const btn = $('#model-btn');
  const cl = !!(x && x.cloud);
  btn.querySelector('.dot').style.background = x ? stateOf(x.state)[1] : 'var(--danger)';
  btn.querySelector('.dot').hidden = cl; btn.querySelector('.cloud-ic').toggleAttribute('hidden', !cl);
  btn.querySelector('.nm').textContent = x ? (x.label || x.name) : name ? `${shown(name)} (${isCloud(name) ? 'not available' : 'removed'})` : admin() ? 'Pick an instance' : 'Pick a model';
  const cn = $('#comp-cloud'); cn.hidden = !cl;
  if (cl) {
    const c = S.cloud || {}, lim = c.mine && c.mine.tokens ? c.mine : c.server && c.server.tokens ? c.server : null;
    const low = lim && c.left != null && c.left < lim.tokens / 10 ? ` · about ${fmtTok(c.left)} cloud tokens left ${PERIOD_NOW[lim.period] || ''}` : '';
    cn.innerHTML = `${icon('cloud', 'i')}<span>Sent to Tokenetic AI Cloud${C.pid ? ", with this project's sources" : ''}${esc(low)}</span>`;
  }
  const q = btn.querySelector('.chip'); q.textContent = pm ? pm.quant : ''; q.hidden = !pm || !pm.quant;
  const used = ctxUse(), total = p && p.n_ctx ? p.n_ctx : 0, pc = total ? Math.min(100, used / total * 100) : 0;
  $('#ctx').hidden = !total;
  $('#ctx-ring').style.setProperty('--p', pc.toFixed(1)); $('#ctx-ring').style.setProperty('--ring', pc > 85 ? 'var(--danger)' : pc > 65 ? 'var(--warning)' : 'var(--accent)');
  $('#ctx-text').textContent = total ? `${kfmt(used)} of ${kctx(total)}` : '';
  $('#ctx').title = total ? `Context used: about ${used.toLocaleString()} of ${total.toLocaleString()} tokens` : '';
  const tt = $('#think-toggle'); tt.hidden = !(p && p.thinking); tt.setAttribute('aria-pressed', curParams().think !== false);
  renderToolToggles();
  const gen = isImageGen(x);
  $('#size-pick').hidden = !gen; if (gen) $('#img-size').value = curParams().size || '1024x1024';
  renderLoras(); renderEnhance();
  setPlaceholder();
  $('#conv-more').disabled = !C.detail;
  compWarn(); renderGpuStrip();
  if (C.pid) renderFit();
}
function setPlaceholder() {
  const x = byName(curInstance()), ref = C.att.some(a => a.kind === 'image');
  const edit = isImageGen(x) ? editsWith(x.name) : '';
  $('#chat-input').placeholder = !x || !canUse(x) ? (admin() ? 'Start an instance to chat' : anyUsable() ? 'Pick a model to chat' : 'No model is running')
    : !edit ? `Message ${x.label || x.name}` : ref && edit !== 'none' ? 'Say what to change in the attached image'
    : edit === 'only' ? 'Attach an image to edit, then say what to change' : edit === 'none' ? 'Describe the image' : 'Describe the image, or attach one and say what to change';
}
function compWarn() {
  const w = $('#comp-warn'), name = curInstance(), x = byName(name);
  let html = '';
  if (S.status && S.status.chat_history === false) html = `${icon('alert')}Chat history is off because the database couldn't be opened. See the AI Hub log.`;
  else if (C.warn) html = `${icon('alert')}<span>${esc(C.warn)}</span>`;
  else if (!admin() && !anyUsable()) html = `${icon('alert')}<span>No model is running. An admin starts the models; ask one to start a model, then come back.</span>`;
  else if (!x && isCloud(name)) html = `${icon('alert')}<span>The cloud model ${esc(shown(name))} isn't available${S.cloud && S.cloud.connected ? ' to you' : ': the cloud isn\'t connected'}. Pick a model above.</span>`;
  else if (!S.instances.length && !x) html = `${icon('alert')}<span>No model yet. Pick one on the Models page, under Recommended for this machine, to start chatting.</span>`;
  else if (!x) html = `${icon('alert')}<span>${name ? `${esc(name)} no longer exists. ` : ''}Pick an instance above.</span>`;
  else if (x.state === 'downloading') html = `${icon('download')}<span>${esc(x.name)} is downloading its model${x.dl && !x.dl.queued ? ` (${fmtSize(x.dl.done_mb)} of ${fmtSize(x.dl.total_mb)})` : x.dl && x.dl.queued ? ' after another model\'s download' : ''}. It starts by itself when that's done.</span>`;
  else if (sleeping(x) && !x.load_phase && curMsgs().length && !C.streamMsg) html = `${icon('moon')}<span>${esc(x.name)} is asleep: it loads when you send${esc(aboutLoad(x))}.</span>`;
  else if (canUse(x) && x.state !== 'running' && C.streamMsg) html = '';
  else if (canUse(x) && x.state !== 'running') html = `${icon('clock')}<span>${esc(x.name)} is loading. A message waits for it.</span>`;
  else if (x.state !== 'running' && !admin()) html = `${icon('alert')}<span>${esc(x.name)} isn't running. Pick a running model above, or ask an admin to start it.</span>`;
  else if (x.state !== 'running') html = `${icon('alert')}<span>${esc(x.name)} is ${esc(stateOf(x.state)[0].toLowerCase())}.</span>${x.state === 'stopped' || x.state === 'crashed' ? `<button type="button" class="btn btn-sm" data-start-inst="${esc(x.name)}" style="margin-left:auto">Start ${esc(x.name)}</button>` : ''}`;
  if (!html && C.pid && !docsSearch() && (!wide() || $('#chat-shell').classList.contains('hist-closed'))) { const f = fitInfo(); if (f && f.fit < f.total) html = `${icon('alert')}<span>Only about ${f.fit} of ${f.total} checked sources fit in ${esc(curInstance())}'s context; answers use those. Choose which in Sources.</span>`; }
  w.innerHTML = html; w.hidden = !html;
}
const plural = (n, w) => `${n} ${w}${n === 1 ? '' : 's'}`;
const anyUsable = () => S.instances.some(y => canUse(y) && !noChat(y)) || cloudModels().length > 0;
/* attSub is the second line of a chip: what the file is and what it costs. */
function attSub(a) {
  if (a.state === 'reading') return a.status || 'Reading';
  if (a.kind === 'image') return a.text ? `Image, described in about ${kfmt(a.tokens)} tokens` : 'Image';
  const doc = a.kind === 'doc' || a.extract, parts = [];
  if (doc) parts.push(a.label || DocRead.label(a));
  if (a.pages) parts.push(plural(a.pages, 'page')); else if (a.slides) parts.push(plural(a.slides, 'slide')); else if (a.sheets) parts.push(plural(a.sheets, 'sheet'));
  parts.push(a.tokens ? `about ${kfmt(a.tokens)} tokens` : fmtBytes(a.size));
  return parts.join(', ');
}
function attTitle(a) {
  if (a.state === 'reading') return a.name;
  if (a.kind === 'image') return [a.name, a.text ? 'Described by the image reader for models that can\'t see.' : '', a.note || ''].filter(Boolean).join(' ');
  const via = a.via || a.extract, t = [a.name];
  if (via) t.push(via === 'tika' ? 'Read by Tika.' : 'Read in the browser.');
  if (a.truncated) t.push('Only the first 2 MB of its text is sent.');
  if (a.note) t.push(a.note);
  return t.join(' ');
}
/* attChip draws a file in the composer (removable) or in a sent message, where
   a document links to the original and to the text the model read. */
function attChip(a, removable, i) {
  const reading = a.state === 'reading';
  const thumb = a.kind === 'image' && a.url ? `<img src="${esc(a.url)}" alt="">` : `<span class="ficon${reading ? ' busy' : ''}">${icon(a.kind === 'image' ? 'eye' : 'file', 'i')}</span>`;
  const body = `${thumb}<span class="nm">${esc(a.name)}<small>${esc(attSub(a))}</small></span>`;
  const cls = `att${a.over ? ' over' : ''}${reading ? ' reading' : ''}`;
  if (removable) return `<span class="${cls}" title="${esc(attTitle(a))}">${body}<button type="button" class="icon-btn" data-rmatt="${i}" aria-label="Remove ${esc(a.name)}">${icon('x')}</button></span>`;
  const src = `/api/attachments/${a.id}`;
  return `<span class="${cls}" title="${esc(attTitle(a))}"><a class="att-main" href="${src}" download>${body}</a>${a.extract ? `<a class="att-text" href="${src}?as=text" target="_blank" rel="noopener" title="Show the text the model read">Text</a>` : ''}</span>`;
}
/* imgBody is an image reply: the picture, or while it forms a frame with the
   step count and sd-server's rough preview. */
function imgBody(m, v) {
  const s = v.stats || {}, [pw, ph] = (curParams().size || '1024x1024').split('x').map(Number);
  const ratio = `${s.w || pw || 1} / ${s.h || ph || 1}`, prompt = promptOf(m);
  if (v.status === 'streaming') return `<div class="gen-img pending" style="aspect-ratio:${ratio}">${v.preview ? `<img src="${esc(v.preview)}" alt="">` : ''}<span class="gen-phase">${esc(v.phase || 'Starting')}<span class="think-dots"><i></i><i></i><i></i></span></span></div>`;
  let h = (v.images || []).map(a => `<a class="gen-img" href="/api/attachments/${a.id}" target="_blank" rel="noopener" style="aspect-ratio:${ratio}"><img src="/api/attachments/${a.id}" alt="${esc(prompt)}" loading="lazy"></a>`).join('');
  if (v.status === 'error') h += `<div class="msg-error">${icon('alert')}<span>${esc(v.error || 'The image failed.')}</span><button class="btn btn-sm" data-act="regen">Try again</button></div>`;
  return h;
}
const promptOf = m => { const msgs = curMsgs(), i = msgs.indexOf(m); return i > 0 ? msgs[i - 1].content : ''; };
const isImageReply = (m, v) => (v.images && v.images.length) || (v.status === 'streaming' && isImageGen(byName(m.instance)));
function msgBody(m) {
  const v = variant(m);
  if (isImageReply(m, v)) return imgBody(m, v);
  const live = v.status === 'streaming', thinking = live && !v.content && v.reasoning;
  const phase = live && !v.content && !v.reasoning && v.phase, searching = live && v.search && v.search.stage !== 'done';
  let h = stepsHtml(v);
  if (v.reasoning || (live && !v.content && !searching)) {
    const label = thinking || (live && !v.content) ? `<span class="think-label">${phase ? esc(phase) : 'Thinking'}<span class="think-dots"><i></i><i></i><i></i></span></span>` : `<span class="think-label">Thought for ${((v.reasoning_ms || 0) / 1000).toFixed(1)} s</span>`;
    h += `<details class="think${thinking || (live && !v.content) ? ' thinking' : ''}" data-vid="${esc(v.id || '')}" ${C.openThink.has(v.id) ? 'open' : ''}><summary>${icon('chev')}${label}</summary>${v.reasoning ? `<div class="think-body">${esc(v.reasoning)}</div>` : ''}</details>`;
  }
  if (v.content) h += `<div class="md${live ? ' caret' : ''}">${citeChips(md(v.content, live), citeMap(v))}</div>` + sourcesHtml(v);
  h += docsUsedHtml(v);
  if (v.status === 'error') h += `<div class="msg-error">${icon('alert')}<span>${esc(v.error || 'The reply failed.')}</span><button class="btn btn-sm" data-act="regen">Try again</button></div>`;
  return h;
}
function msgHtml(m, last) {
  if (m.role === 'user') {
    if (m.editing) return `<div class="msg user editing" data-id="${m.id}"><div class="edit-box"><textarea class="textarea" id="edit-${m.id}" aria-label="Edit message">${esc(m.content)}</textarea><div class="row"><button class="btn btn-sm btn-ghost" data-act="edit-cancel">Cancel</button><button class="btn btn-sm btn-primary" data-act="edit-send">Send</button></div></div></div>`;
    const atts = (m.attachments || []).map(a => a.kind === 'image' ? `<span class="msg-img"><a href="/api/attachments/${a.id}" target="_blank" rel="noopener"><img src="/api/attachments/${a.id}" alt="${esc(a.name)}" loading="lazy"></a>${a.extract === 'reader' ? `<a class="img-text" href="/api/attachments/${a.id}?as=text" target="_blank" rel="noopener" title="Show the description models that can't see were given">Text</a>` : ''}</span>` : attChip(a)).join('');
    return `<div class="msg user" data-id="${m.id}">${atts ? `<div class="msg-att">${atts}</div>` : ''}<div class="bubble">${esc(m.content)}</div>
      <div class="msg-actions"><button class="icon-btn" data-act="edit" title="Edit and resend" aria-label="Edit message">${icon('pencil', 'i')}</button><button class="icon-btn" data-act="copy" title="Copy" aria-label="Copy message">${icon('copy', 'i')}</button></div></div>`;
  }
  const v = variant(m), live = v.status === 'streaming', n = (m.variants || []).length, s = v.stats || {};
  const nav = n > 1 ? `<span class="variants"><button class="icon-btn" data-act="prev" aria-label="Previous version" ${m.vi === 0 || live ? 'disabled' : ''}>${icon('chevl', 'i')}</button>${m.vi + 1}/${n}<button class="icon-btn" data-act="next" aria-label="Next version" ${m.vi === n - 1 || live ? 'disabled' : ''}>${icon('chevr', 'i')}</button></span>` : '';
  const pic = (v.images || [])[0];
  const stats = s.tps ? `<span class="msg-stats"><span><b>${s.tps.toFixed(1)}</b> t/s</span><span><b>${s.tok}</b> tokens</span>${s.ttft ? `<span>first token <b>${s.ttft}</b> ms</span>` : ''}${s.wait_ms >= 1000 ? `<span title="The model was asleep and loaded for this reply; first token counts from then">loaded in <b>${esc(fmtSpan(s.wait_ms / 1000))}</b></span>` : ''}</span>`
    : pic && s.w ? `<span class="msg-stats"><span><b>${s.w}×${s.h}</b></span><span><b>${s.steps}</b> steps</span><span>seed <b>${s.seed}</b></span>${(s.loras || []).length ? `<span title="LoRAs and their strength">${icon('layers')}${s.loras.map(esc).join(', ')}</span>` : ''}<span><b>${(s.total_ms / 1000).toFixed(1)}</b> s</span></span>` : '';
  const stopped = v.status === 'stopped' ? `<span class="stopped">${icon('stop')}${v.error ? esc(v.error) : 'Stopped'}</span>` : s.finish === 'length' ? `<span class="stopped">${icon('alert')}Hit the max token limit</span>` : '';
  const acts = pic
    ? `<a class="icon-btn" href="/api/attachments/${pic.id}" download="${esc(pic.name)}" title="Download" aria-label="Download image">${icon('download', 'i')}</a><button class="icon-btn" data-act="imgedit" title="Edit this image: attach it to a new message" aria-label="Edit image">${icon('pencil', 'i')}</button><button class="icon-btn" data-act="regen" title="Make another one" aria-label="Make another image">${icon('restart', 'i')}</button>`
    : `${speakBtn(v)}<button class="icon-btn" data-act="copy" title="Copy" aria-label="Copy reply">${icon('copy', 'i')}</button><button class="icon-btn" data-act="regen" title="Regenerate" aria-label="Regenerate reply">${icon('restart', 'i')}</button>`;
  return `<div class="msg assistant${last ? ' last' : ''}" data-id="${m.id}">
    <div class="who"><span class="av"><svg><use href="#i-hub"/></svg></span>${isCloud(m.instance) ? icon('cloud', 'i cloud-ic') : ''}<b>${esc(shown(m.instance))}</b><span>${new Date(v.created_at || m.created_at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}</span></div>
    <div class="body">${msgBody(m)}</div>
    <div class="msg-actions">${live ? '' : acts}${nav}${stopped}${stats}</div>
  </div>`;
}
const STARTERS = [
  ['Help with homework', 'Understand a problem step by step', 'Help me understand this homework problem step by step. Explain the idea first and let me try before giving the answer.\n\n'],
  ['Plan a task', 'Turn rough notes into ordered steps', 'Turn these notes into a plan with ordered steps:\n\n'],
  ['Summarize a text', 'Paste an article or notes and get the key points', 'Summarize the key points of this text:\n\n'],
  ['Draft an email', 'Say what it should cover and get a clear draft', 'Draft a short, clear email that covers:\n'],
  ['Explain a topic', 'A plain explanation with an example', 'Explain in plain words, with one example: '],
  ['Brainstorm ideas', 'Options for a name, a plan or a problem', 'Give me 10 different ideas for: '],
];
const IMAGE_STARTERS = [
  ['A watercolor fox', 'Soft painting of an animal in a scene', 'A red fox sitting in fresh snow at dawn, loose watercolor painting, soft light'],
  ['Product photo', 'Clean studio shot of an object', 'Studio product photo of a ceramic coffee mug on a light grey background, soft shadows, sharp focus'],
  ['App icon', 'A flat, simple icon', 'Flat vector app icon of a paper plane, blue gradient background, rounded square, minimal'],
  ['City at night', 'A wide cinematic scene', 'A rainy city street at night with neon signs reflecting on wet asphalt, cinematic, wide shot'],
];
function draftFolderNote() { const f = !C.cur && C.draft && folderById(C.draft.folder); return f ? `<p class="in-folder">${icon('folder')}<span>New chat in ${esc(f.name)}</span></p>` : ''; }
function renderThread(keepScroll) {
  const t = $('#thread'), msgs = curMsgs(), name = curInstance(), x = byName(name);
  if (!msgs.length && isImageGen(x) && x.state === 'running') {
    const I = imageInfo(x.name) || {}, edit = I.edit || 'yes';
    const sub = [`${esc(I.model || parseModel(x.model).name)}, ${I.steps || 4} steps${admin() && (x.gpu_ids || []).length ? `, GPU ${x.gpu_ids.join(' + ')}` : ''}.`, IMAGE_EDIT_TEXT[edit] || '', I.license ? `<br><small>License: ${esc(I.license)}</small>` : ''].join(' ');
    t.innerHTML = `<div class="welcome"><div><h2>${esc(x.name)}</h2><p>${sub}</p>${draftFolderNote()}</div>${edit === 'only' ? '' : `<div class="starters">${IMAGE_STARTERS.map(([a, b], i) => `<button class="starter" data-imgstarter="${i}"><b>${a}</b><span>${b}</span></button>`).join('')}</div>`}</div>`;
    if (!keepScroll || stick) $('#scroller').scrollTop = $('#scroller').scrollHeight;
    renderHead(); renderStats(); return;
  }
  if (!msgs.length && C.pid && x && canUse(x)) {
    t.innerHTML = projectWelcome(x);
    if (!keepScroll || stick) $('#scroller').scrollTop = $('#scroller').scrollHeight;
    renderHead(); renderStats(); return;
  }
  if (!msgs.length) {
    const pm = x ? parseModel(x.model) : null, p = cachedProps(name), m = x && S.metrics[x.name];
    const sub = x && x.cloud ? `${icon('cloud')} Tokenetic AI Cloud, ${esc(cloudCaps(x.cm))}` : x && !admin() ? 'Ready when you are. Ask anything, or start with one of these.' : x ? [`${esc(pm.name)} ${esc(pm.quant)}`, admin() && (x.gpu_ids || []).length ? `GPU ${x.gpu_ids.join(' + ')}` : '', p && p.n_ctx ? `${kctx(p.n_ctx)} context` : '', m && m.predicted_tokens_sec ? `about ${Math.round(m.predicted_tokens_sec)} tokens/s` : ''].filter(Boolean).join(', ') : '';
    const ups = S.instances.filter(y => canUse(y) && !noChat(y));
    t.innerHTML = x && canUse(x)
      ? `<div class="welcome"><div><h2>${esc(x.label || x.name)}</h2><p>${sub}</p>${sleeping(x) ? `<p class="zz-note">${icon('moon')}Asleep: it loads when you send${esc(aboutLoad(x))}.</p>` : ''}${draftFolderNote()}</div><div class="starters">${STARTERS.map(([a, b], i) => `<button class="starter" data-starter="${i}"><b>${a}</b><span>${b}</span></button>`).join('')}</div></div>`
      : !admin() ? `<div class="welcome"><div><h2>${ups.length ? 'Pick a model' : 'No model is running'}</h2><p>${ups.length ? 'Choose one with the picker above.' : 'An admin starts the models. Ask one to start a model, then come back: your chats stay here.'}</p></div>
         ${ups.length ? `<div class="starters">${ups.slice(0, 4).map(y => `<button class="starter" data-pickinst="${esc(y.name)}"><b>${esc(y.label || y.name)}</b><span>${sleeping(y) ? 'Loads when you send' : 'Ready'}</span></button>`).join('')}</div>` : ''}</div>`
      : `<div class="welcome"><div><h2>${S.instances.some(y => canUse(y) && !noChat(y)) ? 'Pick an instance' : S.instances.some(y => !noChat(y)) ? 'No model is running' : 'No model yet'}</h2><p>${S.instances.some(y => !noChat(y)) ? 'Choose one with the picker above, or start one here.' : 'Pick one for this machine on the Models page: one tap downloads it and starts it.'}</p></div>
         <div class="starters">${S.instances.filter(y => !noChat(y)).slice(0, 4).map(y => `<button class="starter" data-pickinst="${esc(y.name)}"><b>${esc(y.name)}</b><span>${esc(stateView(y)[0])}${sleeping(y) ? ', loads when you send' : canUse(y) ? '' : ', tap to start'}</span></button>`).join('') || `<button class="starter" data-goto="models"><b>Pick a model for this machine</b><span>Recommended models, on the Models page</span></button><button class="starter" data-goto="instances"><b>Add an instance yourself</b><span>A model you have, on the GPUs you pick</span></button>`}</div></div>`;
  } else t.innerHTML = msgs.map((m, i) => msgHtml(m, i === msgs.length - 1)).join('');
  if (!keepScroll || stick) $('#scroller').scrollTop = $('#scroller').scrollHeight;
  renderHead(); renderStats(); renderMermaid(t);
}
let patchQueued = null;
function patchMsg(m) {
  if (patchQueued) return; patchQueued = requestAnimationFrame(() => {
    patchQueued = null;
    const el = $(`#thread .msg[data-id="${m.id}"]`); if (!el) return renderThread(true);
    const msgs = curMsgs(); el.outerHTML = msgHtml(m, msgs[msgs.length - 1] === m);
    if (stick) $('#scroller').scrollTop = $('#scroller').scrollHeight;
    renderHead(); renderMermaid($(`#thread .msg[data-id="${m.id}"]`));
  });
}
function renderStats() {
  const vs = curMsgs().filter(m => m.role === 'assistant').map(variant).filter(v => v.stats && v.stats.tps);
  const tok = vs.reduce((a, v) => a + (v.stats.tok || 0), 0);
  const d = (k, v, hl) => `<dt>${k}</dt><dd class="${hl ? 'hl' : ''}">${v}</dd>`;
  $('#stats-total').innerHTML = d('Replies', vs.length) + d('Context used', `${ctxUse().toLocaleString()} tokens`) + d('Reply tokens', tok.toLocaleString()) + d('Average speed', vs.length ? (vs.reduce((a, v) => a + v.stats.tps, 0) / vs.length).toFixed(1) + ' t/s' : '–', 1);
}
/* SAMPLING: [field id, chat param, general setting and /props key, decimals, llama-server's default]. */
const SAMPLING = [['p-temp', 'temp', 'temperature', 2, 0.8], ['p-topp', 'top_p', 'top_p', 2, 0.95], ['p-minp', 'min_p', 'min_p', 2, 0.05], ['p-topk', 'top_k', 'top_k', 0, 40], ['p-rep', 'rep', 'repeat_penalty', 2, 1]];
const fmtNum = (v, d) => d ? (+v).toFixed(d) : String(Math.round(+v));
const ownNum = v => v === '' || v == null || isNaN(+v) ? null : +v;
/* inheritedOf is a sampling value this chat doesn't set: the general setting, else the instance's own (from /props). */
function inheritedOf(gk) {
  const g = chatGen()[gk]; if (g != null) return { v: g, from: 'the general chat settings' };
  const s = (cachedProps(curInstance()) || {}).sampling || {};
  return s[gk] != null ? { v: s[gk], from: `${curInstance()}'s own setting` } : null;
}
const setVal = (el, v) => { if (el.value !== String(v)) el.value = v; };
function renderParams() {
  const p = panelParams(), gen = chatGen();
  for (const [id, k, gk, d, dflt] of SAMPLING) {
    const own = ownNum(p[k]), inh = inheritedOf(gk), el = $('#' + id), r = $('#' + id + '-r');
    if (document.activeElement !== el) setVal(el, own == null ? '' : fmtNum(own, d));
    el.placeholder = inh ? fmtNum(inh.v, d) : 'Default';
    el.title = own != null ? 'Set for this chat' : inh ? `From ${inh.from}` : "The instance's own setting";
    if (r) { r.value = own ?? (inh ? inh.v : dflt); r.closest('.slider-field').classList.toggle('inherit', own == null); }
  }
  const max = ownNum(p.max), seed = ownNum(p.seed);
  if (document.activeElement !== $('#p-max')) setVal($('#p-max'), max == null ? '' : max);
  $('#p-max').placeholder = gen.max_tokens > 0 ? String(gen.max_tokens) : 'No limit';
  if (document.activeElement !== $('#p-seed')) setVal($('#p-seed'), seed == null ? '' : seed);
  setVal($('#p-sys'), p.sys || '');
  const gs = gen.system_prompt || '', on = p.sys_general !== false;
  $('#p-gsys').hidden = !gs; $('#p-gsys').classList.toggle('off', !on);
  $('#p-gsys-on').checked = on; $('#p-gsys-text').textContent = gs;
  $('#p-sys-hint').textContent = !gs ? 'Sent at the start of this chat.' : on ? 'Sent after the general prompt.' : 'This chat leaves the general prompt out.';
  renderSpeechPrefs(); renderLoras(); renderEditState();
}
function renderEditState() {
  const d = editsPending();
  $('#p-apply').disabled = !d; $('#p-discard').hidden = !d; $('#p-pending').hidden = !d;
  if (!d) $('#p-pending').textContent = PENDING_NOTE;
  $('#params-toggle').classList.toggle('dirty', d);
}
function renderAtt() {
  const name = curInstance() || 'This instance', p = cachedProps(curInstance()), n = p && p.n_ctx;
  const pend = C.att.reduce((s, a) => s + (a.tokens || 0), 0), used = ctxUse();
  C.att.forEach(a => { a.over = !!(n && a.tokens && a.tokens > n); });
  $('#att-row').innerHTML = C.att.map((a, i) => attChip(a, true, i)).join('');
  setPlaceholder();
  const warn = [];
  const R = readerInfo(), gen = isImageGen(byName(curInstance())), gi = gen ? imageInfo(curInstance()) || {} : {}, imgs = C.att.filter(a => a.kind === 'image').length;
  if (gen && C.att.some(a => a.kind !== 'image')) warn.push(`${esc(name)} uses attached images as references; it can't read documents or text files. Remove them before sending.`);
  if (gen && imgs && gi.edit === 'none') {
    const ed = imageModels().filter(m => m.edit !== 'none').map(m => m.instance);
    warn.push(`${esc(name)} (${esc(gi.model || '')}) makes images from a description only and can't edit the attached image.${ed.length ? ` Pick ${ed.map(esc).join(' or ')} to edit it.` : ''}`);
  }
  if (gen && gi.max_refs && imgs > gi.max_refs) warn.push(`${esc(name)} takes at most ${gi.max_refs} images at once.`);
  if (!gen && C.att.some(a => a.kind === 'image') && !(p && p.vision)) {
    if (!R) warn.push(`${esc(name)} can't read images. Pick an instance with a vision projector (mmproj), or turn on the image reader (see Settings, Documents, images and speech).`);
    else if (R.state !== 'running' && R.state !== 'unhealthy') warn.push(`${esc(name)} can't see images, and ${esc(R.instance)}, which describes them, is ${esc(stateOf(R.state)[0].toLowerCase())}.${R.state === 'starting' || R.state === 'restarting' ? ' Images are described once it is up.' : ' Start it on the Instances page.'}`);
  }
  if (n && pend && used + pend + 256 > n) {
    warn.push(`${C.att.length > 1 ? 'These files are' : 'This file is'} about ${kfmt(pend)} tokens, but ${esc(name)} has room for ${kfmt(n)} in its context${used > 512 ? `, and this chat already uses about ${kfmt(used)}` : ''}. llama-server will refuse a message that doesn't fit: remove some files${used > 512 ? ', start a new chat' : ''} or use an instance with a longer context.`);
  }
  $('#att-warn').hidden = !warn.length;
  $('#att-warn').innerHTML = warn.map(w => `<div>${icon('alert')}<span>${w}</span></div>`).join('');
}

/* ===== chat: data and streaming ===== */
let stick = true;
async function loadChatList() {
  const [list, folders, projects] = await Promise.all([api('/api/chats' + (C.q.trim() ? '?q=' + encodeURIComponent(C.q.trim()) : '')).catch(() => null), api('/api/folders').catch(() => null),
    docsOn() ? api('/api/projects').catch(() => null) : null]);
  if (list) C.list = list; if (folders) C.folders = folders; if (projects) DOCS.list = projects;
  renderHist();
  if (C.pid && S.page === 'chat') loadProject(true);
}
const searchChats = debounce(loadChatList, 200);
function defaultInstance() {
  const last = pref('aihub-last-inst'), chat = x => !isReader(x) && !noChat(x) && !isEnhancer(x);
  // A cloud model is the default only when it was picked last (it costs),
  // or for a user who has nothing else.
  if (isCloud(last) && byName(last)) return last;
  if (!admin() && !S.instances.some(x => canUse(x) && chat(x)) && cloudModels().length) return CLOUD + cloudModels()[0].id;
  const run = S.instances.filter(x => x.state === 'running' && chat(x)), wake = S.instances.filter(x => x.state !== 'running' && canUse(x) && chat(x));
  const def = chatGen().new_chat_model;
  const mine = run.find(x => x.name === last) || wake.find(x => x.name === last) || (def && (run.find(x => x.name === def) || wake.find(x => x.name === def))) || run.find(x => !isImageGen(x)) || run[0] || wake[0];
  if (!admin()) return (mine || S.instances.find(x => x.state === 'running' && !noChat(x)) || {}).name || '';
  return (mine || (noChat(byName(last)) ? null : byName(last)) || S.instances.find(x => !noChat(x)) || {}).name || '';
}
function newDraft() { C.cur = null; C.detail = null; C.draft = { instance: defaultInstance(), params: {}, project: C.pid || '' }; }
async function openChat(id, opts = {}) {
  closeStream(); stopSpeak();
  if (editsPending()) { C.edit = {}; toast("Your Chat settings changes weren't applied"); }
  if (!id) { newDraft(); } else {
    try { C.detail = await api(`/api/chats/${id}`); C.cur = id; } catch (e) { if (e.status === 404) { pref(curKey(), null); newDraft(); } else return toastErr("Couldn't open the chat", e); }
  }
  if (C.detail) { const pj = C.detail.chat.project_id || null; if (pj !== C.pid && (!pj || docsOn())) adoptProject(pj); }
  pref(curKey(), C.cur); dropAtts(); C.warn = null; stick = true;
  $('#chat-input').value = pref('aihub-draft-' + (C.cur || 'new')) || ''; autoGrow();
  if (C.detail) C.detail.messages.forEach(m => delete m.editing);
  renderHist(); renderParams(); renderAtt(); renderThread(); setSendMode(false);
  warmUp(curInstance());
  propsOf(curInstance()).then(() => { renderHead(); renderAtt(); renderParams(); if (!curMsgs().length) renderThread(true); });
  if (C.detail && (C.detail.chat.streaming || curMsgs().some(m => m.role === 'assistant' && variant(m).status === 'streaming'))) subscribe(C.cur);
  if (!opts.keepPanels) openHist(false);
}
function closeStream() { if (C.es) { C.es.close(); C.es = null; } C.streamMsg = null; }
function findVariant(mid, vid) { const m = curMsgs().find(x => x.id === mid); return m ? [m, (m.variants || []).find(v => v.id === vid)] : [null, null]; }
function subscribe(id) {
  closeStream();
  const es = new EventSource(`/api/chats/${id}/events`); C.es = es;
  const on = (ev, fn) => es.addEventListener(ev, e => { if (C.es !== es || C.cur !== id) return; let d = {}; try { d = JSON.parse(e.data || '{}'); } catch (_) {} fn(d); });
  on('snapshot', d => {
    let [m, v] = findVariant(d.message_id, d.variant_id);
    if (!v) { reloadDetail(); return; }
    v.content = d.content; v.reasoning = d.reasoning; v.steps = d.steps || []; v.phase = d.status || ''; v.preview = d.preview || ''; if (d.status && !d.preview) C.described = true; if (!d.done) v.status = 'streaming';
    v.search = searchState(d.search);
    C.streamMsg = { mid: m.id, vid: v.id }; m.vi = m.variants.indexOf(v); setSendMode(!d.done); patchMsg(m);
  });
  on('status', d => {
    const s = C.streamMsg; if (!s) return; const [m, v] = findVariant(s.mid, s.vid); if (!v) return;
    v.phase = d.text || ''; if (d.preview) v.preview = d.preview; else if (d.text && !isImageGen(byName(m.instance))) C.described = true; patchMsg(m);
  });
  on('search', d => {
    const s = C.streamMsg; if (!s) return; const [m, v] = findVariant(s.mid, s.vid); if (!v) return;
    v.search = searchState(d); patchMsg(m);
  });
  on('delta', d => {
    const s = C.streamMsg; if (!s) return; const [m, v] = findVariant(s.mid, s.vid); if (!v) return;
    if (d.r) v.reasoning = (v.reasoning || '') + d.r; if (d.c) v.content = (v.content || '') + d.c; patchMsg(m);
  });
  on('step', d => {
    const s = C.streamMsg; if (!s) return; const [m, v] = findVariant(s.mid, s.vid); if (!v) return;
    v.steps = [...(v.steps || []), d]; v.content = ''; v.reasoning = ''; patchMsg(m);
  });
  on('tool', d => {
    const s = C.streamMsg; if (!s || !d.call) return; const [m, v] = findVariant(s.mid, s.vid); if (!v) return;
    const st = (v.steps || []).find(x => x.round === d.round); if (!st) { reloadDetail(); return; }
    const i = st.calls.findIndex(c => c.id === d.call.id); if (i < 0) st.calls.push(d.call); else st.calls[i] = d.call;
    patchMsg(m);
  });
  on('tool_approval', d => { if (document.hidden || !stick) toast(`The model asks to use ${d.tool}. Answer in the chat.`); });
  on('done', d => {
    const [m, v] = findVariant(d.message_id, d.variant_id);
    if (v) Object.assign(v, { status: d.status, error: d.error || '', content: d.content, reasoning: d.reasoning || '', reasoning_ms: d.reasoning_ms || 0, stats: d.stats || {}, images: d.images || [], steps: d.steps || [], preview: '', search: null });
    C.streamMsg = null; setSendMode(false);
    if (C.described) { C.described = false; reloadDetail(); } else if (m) patchMsg(m); else reloadDetail();
    if (d.status === 'error') toast(d.error || 'The reply failed', true);
    // Talk mode: the reply to a spoken message is read aloud.
    if (C.talk) { const t = C.talk; C.talk = null; if (t.chat === C.cur && m && v && d.status !== 'error') toggleSpeak(m, v, t.ac); else if (t.ac) t.ac.close().catch(() => {}); }
    loadChatList();
    if (m && (byName(m.instance) || {}).state !== 'running') refresh(); // it was loaded for this reply
  });
  on('title', d => { if (C.detail && d.title) { C.detail.chat.title = d.title; renderHead(); } loadChatList(); });
  // A reply can finish (or fail at once) before the stream opens: then it
  // answers idle, and only a reload shows how it ended.
  const end = () => { if (C.es === es) { es.close(); C.es = null; if (C.streamMsg || curMsgs().some(m => m.role === 'assistant' && variant(m).status === 'streaming')) reloadDetail(); setSendMode(false); } };
  on('end', end); on('idle', end);
}
async function reloadDetail() { if (!C.cur) return; const id = C.cur; try { const d = await api(`/api/chats/${id}`); if (C.cur !== id) return; C.detail = d; renderThread(true); if (d.chat.streaming && !C.es) subscribe(id); } catch (_) {} }
function chatResync() { loadChatList(); if (C.cur && (C.streamMsg || (C.detail && C.detail.chat.streaming) || !C.es)) reloadDetail(); }
function applyDetail(d) { C.detail = d; C.cur = d.chat.id; pref(curKey(), C.cur); stick = true; renderThread(); subscribe(C.cur); loadChatList(); }
function chatFail(e) {
  if (e.status === 409 && /start it|doesn't exist/.test(e.message)) { C.warn = e.message; compWarn(); return; }
  toastErr(e.status === 409 ? '' : "The message wasn't sent", e);
}
async function ensureChat() {
  if (C.cur) return C.cur;
  const project = C.draft.project || '';
  const c = await api('/api/chats', { method: 'POST', body: { instance: C.draft.instance, params: C.draft.params, folder_id: !project && folderById(C.draft.folder) ? C.draft.folder : '', project_id: project } });
  C.detail = { chat: c, messages: [] }; C.cur = c.id; pref(curKey(), c.id);
  return c.id;
}
/* nudgeApply: a message waits until the user applies or discards Chat settings changes, so none is sent with settings they didn't mean. */
const PENDING_NOTE = 'Not applied yet. Apply them to use them from the next message.';
function nudgeApply() {
  openParams();
  $('#p-pending').textContent = 'Apply or discard these changes, then send your message.';
  const f = $('.params-foot'); f.classList.remove('shake'); void f.offsetWidth; f.classList.add('shake');
}
async function sendMsg(text) {
  if (C.sending || C.streamMsg) return;
  if (editsPending()) { nudgeApply(); return; }
  if (EN.busy) { toast('The prompt is being enhanced. Wait for it, or press Enhance again to cancel.'); return; }
  text = text.trim(); if (!text && !C.att.length) return;
  const x = byName(curInstance());
  if (!x || !canUse(x)) { C.warn = null; compWarn(); $('#comp-warn').classList.add('shake'); setTimeout(() => $('#comp-warn').classList.remove('shake'), 400); return; }
  C.sending = true; $('#send').disabled = true;
  try {
    if (C.att.some(a => a.state === 'reading')) {
      toast('Sending once the attached files are read');
      await Promise.allSettled(C.att.map(a => a.ready));
      if (!text && !C.att.length) return;
    }
    const L = limits(), total = C.att.reduce((s, a) => s + a.size + (a.text ? a.text.length : 0), 0);
    if (total > L.max_total_bytes) { toast(`The attached files add up to ${fmtBytes(total)}; one message can carry ${fmtBytes(L.max_total_bytes)}. Send some of them in another message.`, true); return; }
    const attachments = await Promise.all(C.att.map(async a => a.kind === 'doc'
      ? { kind: 'file', name: a.name, mime: a.mime || 'application/octet-stream', data: await fileToBase64(a.file), text: a.text, extract: a.via }
      : { kind: a.kind, name: a.name, mime: a.mime, data: await fileToBase64(a.file), ...(a.kind === 'image' && a.text ? { text: a.text, extract: 'reader' } : {}) }));
    const id = await ensureChat(); await saveParamsNow();
    const d = await api(`/api/chats/${id}/messages`, { method: 'POST', body: { content: text, instance: curInstance(), attachments } });
    $('#chat-input').value = ''; autoGrow(); pref('aihub-draft-new', null); pref('aihub-draft-' + id, null); EN.before = EN.after = null; renderEnhance();
    dropAtts(); renderAtt(); C.warn = null;
    applyDetail(d);
  } catch (e) { chatFail(e); }
  finally { C.sending = false; $('#send').disabled = false; }
}
async function stopGen() { if (!C.cur) return; try { await api(`/api/chats/${C.cur}/stop`, { method: 'POST' }); } catch (e) { toastErr("Couldn't stop the reply", e); } }
function setSendMode(on) { const b = $('#send'); b.classList.toggle('stop', on); b.innerHTML = icon(on ? 'stop' : 'send', 'i'); b.setAttribute('aria-label', on ? 'Stop reply' : 'Send'); b.type = on ? 'button' : 'submit'; }

$('#composer').addEventListener('submit', e => { e.preventDefault(); if (C.streamMsg) return stopGen(); sendMsg($('#chat-input').value); });
$('#send').addEventListener('click', e => { if (C.streamMsg) { e.preventDefault(); stopGen(); } });
function autoGrow() { const el = $('#chat-input'); el.style.height = 'auto'; el.style.height = Math.min(240, el.scrollHeight) + 'px'; el.style.overflowY = el.scrollHeight > 240 ? 'auto' : 'hidden'; }
$('#chat-input').addEventListener('input', () => { autoGrow(); pref('aihub-draft-' + (C.cur || 'new'), $('#chat-input').value || null); renderEnhance(); });
$('#chat-input').addEventListener('keydown', e => {
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && !matchMedia('(pointer: coarse)').matches) { e.preventDefault(); $('#composer').requestSubmit(); }
  if (e.key === 'ArrowUp' && !e.target.value) { const u = [...curMsgs()].reverse().find(m => m.role === 'user'); if (u && !C.streamMsg) { e.preventDefault(); startEdit(u); } }
});
document.addEventListener('keydown', e => {
  const mod = e.metaKey || e.ctrlKey;
  if (e.key === 'Escape' && C.streamMsg && S.page === 'chat' && !openEl && !$('#dialog').classList.contains('open')) { stopGen(); return; }
  if (mod && !e.shiftKey && e.key.toLowerCase() === 'k') { e.preventDefault(); go('chat'); openHist(true); $('#hist-q').focus(); $('#hist-q').select(); }
  if (mod && e.shiftKey && e.key.toLowerCase() === 'o') { e.preventDefault(); if (!(S.page === 'chat' && C.pid)) go('chat'); newChat(); }
});
function startEdit(m) { curMsgs().forEach(y => delete y.editing); m.editing = true; renderThread(true); const ta = $('#edit-' + m.id); if (ta) { ta.focus(); ta.setSelectionRange(ta.value.length, ta.value.length); } }
async function runReply(path, method, body) {
  if (C.streamMsg) return;
  if (editsPending()) { nudgeApply(); return; }
  try { await saveParamsNow(); applyDetail(await api(path, { method, body })); } catch (e) { chatFail(e); }
}
$('#thread').addEventListener('click', async e => {
  const dc = e.target.closest('[data-decide]'); if (dc) { decideTool(dc); return; }
  const sum = e.target.closest('details.think > summary'); if (sum) { const d = sum.parentElement, id = d.dataset.vid; if (id) { if (d.open) C.openThink.delete(id); else C.openThink.add(id); } return; }
  const is = e.target.closest('[data-imgstarter]'); if (is) { const inp = $('#chat-input'); inp.value = IMAGE_STARTERS[+is.dataset.imgstarter][2]; autoGrow(); inp.focus(); inp.setSelectionRange(inp.value.length, inp.value.length); return; }
  const dsrc = e.target.closest('[data-docsrc]'); if (dsrc) { const ds = dsrc.dataset; openSource(ds.pid, ds.docsrc, { start: +ds.start || 0, end: +ds.end || 0, page: +ds.page || 0, page_to: +ds.pageto || 0 }); return; }
  const dst = e.target.closest('[data-dstarter]'); if (dst) { const inp = $('#chat-input'); inp.value = DOC_STARTERS[+dst.dataset.dstarter][2]; autoGrow(); inp.focus(); inp.setSelectionRange(inp.value.length, inp.value.length); return; }
  const sq = e.target.closest('[data-sugg]'); if (sq) { const q = DOCS.sugg[+sq.dataset.sugg]; if (q) askInComposer(q); return; }
  const s = e.target.closest('[data-starter]'); if (s) { const inp = $('#chat-input'); inp.value = STARTERS[+s.dataset.starter][2]; autoGrow(); inp.focus(); inp.setSelectionRange(inp.value.length, inp.value.length); return; }
  const pi = e.target.closest('[data-pickinst]'); if (pi) { const x = byName(pi.dataset.pickinst); if (!x) return; setInstance(x.name); if (!canUse(x) && admin()) act(x.name, 'start'); return; }
  if (e.target.closest('[data-goto]') && admin()) { const to = e.target.closest('[data-goto]').dataset.goto || 'instances'; if (to === 'models') modelsView('library'); return go(to); }
  const cc = e.target.closest('[data-copycode]'); if (cc) { copy(cc.closest('.codeblock').querySelector('pre').innerText, 'Code copied'); return; }
  const mv = e.target.closest('[data-mmdview]'); if (mv) {
    const cb = mv.closest('.codeblock'), pre = $('pre', cb), toCode = pre.hidden;
    pre.hidden = !toCode; $('.mmd-svg', cb).hidden = toCode;
    mv.innerHTML = toCode ? icon('eye') + 'Diagram' : icon('term') + 'Code';
    return;
  }
  const b = e.target.closest('[data-act]'); if (!b) return;
  const msgEl = b.closest('.msg'); if (!msgEl) return;
  const m = curMsgs().find(y => y.id === msgEl.dataset.id), a = b.dataset.act; if (!m) return;
  if (a === 'copy') copy(m.role === 'user' ? m.content : variant(m).content, 'Copied');
  if (a === 'speak') toggleSpeak(m, variant(m));
  if (a === 'edit') startEdit(m);
  if (a === 'imgedit') editImage(variant(m).images[0]);
  if (a === 'edit-cancel') { delete m.editing; renderThread(true); }
  if (a === 'edit-send') { const val = $('#edit-' + m.id).value.trim(); if (val) runReply(`/api/chats/${C.cur}/messages/${m.id}`, 'PUT', { content: val, instance: curInstance() }); }
  if (a === 'regen' || a === 'edit-send') stopSpeak();
  if (a === 'regen') runReply(`/api/chats/${C.cur}/messages/${m.id}/regenerate`, 'POST', { instance: curInstance() });
  if ((a === 'prev' || a === 'next') && !C.streamMsg) {
    if (P && P.mid === m.id) stopSpeak();
    const vi = m.vi + (a === 'prev' ? -1 : 1);
    try { await api(`/api/chats/${C.cur}/messages/${m.id}`, { method: 'PATCH', body: { vi } }); m.vi = vi; patchMsg(m); } catch (er) { toastErr("Couldn't switch versions", er); }
  }
});
$('#thread').addEventListener('toggle', e => { const d = e.target; if (!d.matches || !d.matches('details.think') || !d.dataset.vid) return; if (d.open) C.openThink.add(d.dataset.vid); else C.openThink.delete(d.dataset.vid); }, true);
$('#thread').addEventListener('toggle', e => { const d = e.target; if (!d.matches || !d.matches('details.tool') || !d.dataset.tool) return; if (d.open) C.openTool.add(d.dataset.tool); else C.openTool.delete(d.dataset.tool); }, true);
$('#thread').addEventListener('input', e => { const card = e.target.matches('[data-reason]') && e.target.closest('[data-ask]'); if (card) C.toolReason[card.dataset.ask] = e.target.value; });
$('#thread').addEventListener('keydown', e => { if (e.target.matches('.edit-box textarea') && e.key === 'Enter' && (e.metaKey || e.ctrlKey)) { e.preventDefault(); e.target.closest('.msg').querySelector('[data-act="edit-send"]').click(); } });
$('#comp-warn').addEventListener('click', e => { const b = e.target.closest('[data-start-inst]'); if (b) { C.warn = null; act(b.dataset.startInst, 'start'); } });
$('#scroller').addEventListener('scroll', () => { const s = $('#scroller'); stick = s.scrollHeight - s.scrollTop - s.clientHeight < 80; $('#jump').classList.toggle('show', !stick); }, { passive: true });
$('#jump').addEventListener('click', () => { const s = $('#scroller'); s.scrollTo({ top: s.scrollHeight, behavior: 'smooth' }); });

/* ===== chat: tool calls =====
   A reply's steps (rounds in which the model called tools) show above the
   answer: one collapsed line per call, an approval card while a call asks
   first, and the results the answer cites as chips under it. The composer
   has a switch per tool source the server offers (/api/status chat_tools),
   saved per chat as params.tools like Think. */
C.openTool = new Set(); C.toolReason = {};
const toolToggles = () => ((S.status && S.status.chat_tools) || []).filter(t => t.key !== 'docs' || !!C.pid);
const toolOn = (t, p = curParams()) => { const v = (p.tools || {})[t.key]; return typeof v === 'boolean' ? v : !!t.on; };
/* With MCP servers the switches become one Tools button whose menu has a
   checkbox per built-in and per server, and a ▸ to pick a server's tools:
   params.tools.mcp.<server> is true, false or the picked tools' names. */
const mcpPick = (t, p = curParams()) => { const v = ((p.tools || {}).mcp || {})[t.server]; return typeof v === 'boolean' || Array.isArray(v) ? v : !!t.on; };
const mcpOn = (t, p) => { const v = mcpPick(t, p); return Array.isArray(v) ? v.length > 0 : v; };
const usableTools = t => (t.tools || []).filter(x => !x.held);
/* mcpCount is how many of server t's tools a reply gets; null while they aren't listed. */
function mcpCount(t, p = curParams()) {
  const v = mcpPick(t, p); if (!mcpOn(t, p)) return 0; if (!t.listed) return null;
  return usableTools(t).filter(x => v === true || v.includes(x.name)).length;
}
function toolCount(p = curParams()) {
  let n = 0, unknown = false;
  for (const t of toolToggles()) { if (!t.server) { n += toolOn(t, p) ? 1 : 0; continue; } const c = mcpCount(t, p); if (c === null) unknown = true; else n += c; }
  return { n, unknown };
}
const TOOLS_NA = m => `${m} can't call tools: its chat template has no tool calling, or the instance runs without --jinja. Pick another model to use tools.`;
const TOOLS_FAILED = m => `${m} failed AI Hub's tool test: web search, Docs and other tools may not work with it. An admin can test it again on the Instances page, or pick another model.`;
function renderToolToggles() {
  const box = $('#tool-toggles'), p = cachedProps(curInstance()), all = toolToggles();
  let html = '';
  if (all.length && p && !p.tools) html = `<button type="button" class="think-toggle tools-na" data-toolsna title="${esc(TOOLS_NA(curInstance()))}">${icon('zap')}<span>No tools</span></button>`;
  else if (p && p.tools && all.some(t => t.server)) {
    const { n, unknown } = toolCount();
    html = `<button type="button" class="think-toggle tools-btn${n > MAX_TOOLS ? ' over' : ''}" data-toolsmenu aria-haspopup="dialog" aria-expanded="${$('#tools-pop').classList.contains('open')}" aria-pressed="${n > 0 || unknown}" title="Tools the model may call">${icon('zap')}<span>Tools</span>${n || unknown ? `<b class="tools-count">${n}${unknown ? '+' : ''}</b>` : ''}</button>`;
  } else if (p && p.tools) html = all.map(t => `<button type="button" class="think-toggle" data-tooltoggle="${esc(t.key)}" aria-pressed="${toolOn(t)}" title="${esc(t.title)}">${icon(t.icon || 'zap')}<span>${esc(t.label)}</span></button>`).join('');
  // The template says yes, but the model failed AI Hub's tool test.
  if (html && p && p.tools && p.check && p.check.answers.status === 'pass' && !usesTools(p.check)) html = `<button type="button" class="think-toggle tools-na" data-toolsfailed title="${esc(TOOLS_FAILED(curInstance()))}">${icon('alert')}<span>Tools may fail</span></button>` + html;
  if (box.innerHTML !== html) box.innerHTML = html;
  box.hidden = !html;
  if (!box.querySelector('[data-toolsmenu]')) $('#tools-pop').classList.remove('open');
  else if ($('#tools-pop').classList.contains('open')) renderToolsPop();
}
$('#tool-toggles').addEventListener('click', e => {
  if (e.target.closest('[data-toolsna]')) return toast(TOOLS_NA(curInstance()));
  if (e.target.closest('[data-toolsfailed]')) return toast(TOOLS_FAILED(curInstance()));
  if (e.target.closest('[data-toolsmenu]')) return toggleToolsPop();
  const b = e.target.closest('[data-tooltoggle]'), t = b && toolToggles().find(x => x.key === b.dataset.tooltoggle); if (!t) return;
  setParam('tools', { ...(curParams().tools || {}), [t.key]: !toolOn(t) }); renderHead();
});
const MAX_TOOLS = 32, EFFECT = { read: ['read-only', 'accent'], write: ['changes things', ''], destructive: ['may change things', ''] };
const effectChip = e => EFFECT[e] ? `<span class="chip ${EFFECT[e][1]}">${EFFECT[e][0]}</span>` : '';
C.toolsOpen = new Set();
let toolsPopSig = '', toolsLoading = false;
/* loadChatTools lists the tools of every server this user may use (starting servers that aren't running). */
async function loadChatTools() {
  if (toolsLoading) return; toolsLoading = true;
  try { const r = await api('/api/tools'); if (r && S.status) { S.status.chat_tools = r.toggles || []; renderToolToggles(); } } catch (_) {} finally { toolsLoading = false; }
}
function toggleToolsPop() {
  const pop = $('#tools-pop'); if (pop.classList.contains('open')) { pop.classList.remove('open'); renderToolToggles(); return; }
  toolsPopSig = ''; pop.classList.add('open'); renderToolToggles(); loadChatTools();
  const first = pop.querySelector('input'); if (first) first.focus({ preventScroll: true });
}
function placeToolsPop() {
  const pop = $('#tools-pop'), b = $('#tool-toggles [data-toolsmenu]'); if (!b) return;
  const r = b.getBoundingClientRect(), room = r.top - 16;
  pop.style.maxHeight = Math.max(160, Math.min(room, 520)) + 'px';
  pop.style.left = Math.max(8, Math.min(r.left, innerWidth - pop.offsetWidth - 8)) + 'px';
  pop.style.top = Math.max(8, r.top - pop.offsetHeight - 8) + 'px';
}
function renderToolsPop() {
  const pop = $('#tools-pop'), p = curParams(), { n, unknown } = toolCount(p);
  const row = t => {
    if (!t.server) return `<label class="tp-row"><input type="checkbox" data-tp-builtin="${esc(t.key)}" ${toolOn(t, p) ? 'checked' : ''}><span class="tp-main"><b>${esc(t.label)}</b><small>${esc(t.title)}</small></span></label>`;
    const pick = mcpPick(t, p), on = mcpOn(t, p), open = C.toolsOpen.has(t.server), c = mcpCount(t, p), all = usableTools(t).length;
    const sub = t.note ? esc(t.note) : !t.listed ? 'MCP server' : on && c !== all ? `MCP server · ${c} of ${plural(all, 'tool')}` : `MCP server · ${plural(all, 'tool')}`;
    const list = !open ? '' : !t.listed ? `<div class="tp-tools"><div class="hint">${toolsLoading ? 'Listing its tools…' : esc(t.note || 'Its tools aren\'t known yet.')}</div></div>`
      : `<div class="tp-tools">${t.tools.length ? t.tools.map(x => `<label class="tp-tool${x.held ? ' held' : ''}"><input type="checkbox" data-tp-tool="${esc(t.server)}" value="${esc(x.name)}"${x.held ? ' disabled' : ''}${!x.held && on && (pick === true || pick.includes(x.name)) ? ' checked' : ''}><span class="tp-main"><span class="tp-tool-h"><span class="mono">${esc(x.name)}</span>${effectChip(x.effect)}${x.held ? '<span class="chip warn">changed: waiting for an admin</span>' : x.asks ? '' : '<span class="chip">runs without asking</span>'}</span>${x.description ? `<small>${esc(x.description)}</small>` : ''}</span></label>`).join('') : '<div class="hint">This server has no tools.</div>'}</div>`;
    return `<div class="tp-srv"><div class="tp-row"><label class="tp-check"><input type="checkbox" data-tp-server="${esc(t.server)}"${on ? ' checked' : ''}${on && c !== null && c < all ? ' data-partial' : ''}><span class="tp-main"><b class="mono">${esc(t.server)}</b><small>${sub}</small></span></label><button type="button" class="icon-btn tp-more${open ? ' open' : ''}" data-tp-open="${esc(t.server)}" aria-expanded="${open}" aria-label="Pick the tools of ${esc(t.server)}" title="Pick tools">${icon('chevr')}</button></div>${list}</div>`;
  };
  const html = `<div class="tp-head"><b>Tools</b><span class="hint">${n}${unknown ? '+' : ''} on</span></div><div class="tp-list">${toolToggles().map(row).join('')}</div>`
    + (n > MAX_TOOLS ? `<div class="tp-warn">${icon('alert')}<span>${n} tools are on, but a reply gets at most ${MAX_TOOLS}: the rest are left out, and small models pick worse from long lists. Use ▸ to keep only the tools you need.</span></div>` : '');
  if (html !== toolsPopSig) { const sc = (pop.querySelector('.tp-list') || {}).scrollTop || 0; pop.innerHTML = html; toolsPopSig = html; const l = pop.querySelector('.tp-list'); if (l) l.scrollTop = sc; }
  pop.querySelectorAll('[data-partial]').forEach(i => { i.indeterminate = true; });
  placeToolsPop();
}
function setTools(fn) {
  const t = { ...(curParams().tools || {}) }; t.mcp = { ...(t.mcp || {}) }; fn(t);
  if (!Object.keys(t.mcp).length) delete t.mcp;
  setParam('tools', t); renderHead();
}
$('#tools-pop').addEventListener('change', e => {
  const i = e.target; if (!i.matches('input[type="checkbox"]')) return;
  const tg = k => toolToggles().find(x => x.key === k || x.server === k);
  if (i.dataset.tpBuiltin) return setTools(t => { t[i.dataset.tpBuiltin] = i.checked; });
  if (i.dataset.tpServer) return setTools(t => { t.mcp[i.dataset.tpServer] = i.checked; });
  if (i.dataset.tpTool) {
    const srv = tg(i.dataset.tpTool), names = $$(`#tools-pop [data-tp-tool="${CSS.escape(i.dataset.tpTool)}"]:checked`).map(x => x.value);
    setTools(t => { t.mcp[srv.server] = !names.length ? false : names.length === usableTools(srv).length ? true : names; });
  }
});
$('#tools-pop').addEventListener('click', e => {
  const b = e.target.closest('[data-tp-open]'); if (!b) return;
  const k = b.dataset.tpOpen; if (C.toolsOpen.has(k)) C.toolsOpen.delete(k); else C.toolsOpen.add(k);
  renderToolsPop(); loadChatTools();
});
document.addEventListener('pointerdown', e => { if ($('#tools-pop').classList.contains('open') && !e.target.closest('#tools-pop') && !e.target.closest('[data-toolsmenu]')) { $('#tools-pop').classList.remove('open'); renderToolToggles(); } });
window.addEventListener('resize', () => { if ($('#tools-pop').classList.contains('open')) placeToolsPop(); });
const CALL_ICON = { done: 'check', error: 'alert', interrupted: 'alert', denied: 'x', pending: 'clock', approved: 'clock' };
const safeHref = u => /^https?:\/\//i.test(String(u || '')) ? String(u) : '';
const hostOf = u => { try { return new URL(u).hostname.replace(/^www\./, ''); } catch (_) { return ''; } };
const prettyArgs = a => { try { return JSON.stringify(JSON.parse(a), null, 2); } catch (_) { return a || ''; } };
const callResults = c => c.display && Array.isArray(c.display.results) ? c.display.results : [];
/* unwrapResult takes off the <tool_result …> wrapper an MCP result gets for the model. */
const unwrapResult = s => { const m = /^<tool_result [^>]*>\n([\s\S]*)\n<\/tool_result>$/.exec(s || ''); return m ? m[1].replace(/&lt;\/tool_result/g, '</tool_result') : s; };
const mcpSource = c => c.source && c.source.startsWith('mcp:') ? c.source.slice(4) : '';
const EFFECT_LINE = { read: 'Read-only (the server says so)', write: 'Changes things, but not destructively (the server says so)', destructive: 'May change things' };
/* pageView is a fetch_url card's page: where the model went, and the start of what it read. */
function pageView(c) {
  const pg = c.display && c.display.page; if (!pg) return '';
  const u = safeHref(pg.url), n = x => Number(x || 0).toLocaleString();
  const bits = [pg.site, pg.published, pg.status ? `HTTP ${pg.status}` : '', pg.chars ? `characters ${n(pg.from)}–${n(pg.to)} of ${n(pg.chars)}` : '', pg.cached ? 'from the cache' : ''].filter(Boolean);
  return `<div class="tool-k">Page</div><div class="tool-page">${u ? `<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${esc(pg.title || u)}</a>` : esc(pg.title || '')}<small class="mono">${esc(pg.url)}</small>${pg.asked ? `<small>Asked for <span class="mono">${esc(pg.asked)}</span></small>` : ''}<small>${bits.map(esc).join(' · ')}</small></div>`
    + (pg.focus ? `<div class="hint">Only the parts about <em>${esc(pg.focus)}</em></div>` : '') + (pg.preview ? `<div class="tool-k">Start of the text</div><pre class="tool-pre">${esc(pg.preview)}${pg.to < pg.chars ? '…' : ''}</pre>` : '');
}
function callLine(c) {
  const srv = mcpSource(c), what = srv && c.name.startsWith(srv + '_') ? `${c.name.slice(srv.length + 1)} on ${srv}` : c.name;
  const ran = !!c.started, text = ['running', 'pending', 'approved'].includes(c.status) ? (c.doing || `Running ${what}`)
    : c.status === 'denied' || (c.status === 'interrupted' && !ran) ? `Asked to use ${what}` : !ran ? `Tried to call ${what}` : (c.label || `Used ${what}`), i = text.indexOf(': ');
  return i > 0 ? `${esc(text.slice(0, i))}: <em>${esc(text.slice(i + 2))}</em>` : esc(text);
}
function callMeta(c) {
  const bits = [c.status === 'denied' ? (c.decided === 'timeout' ? 'not answered' : 'denied') : c.status === 'error' ? 'failed' : c.status === 'interrupted' ? 'stopped' : c.asking ? 'waiting for you' : c.summary || ''];
  if (c.ms) bits.push(`${(c.ms / 1000).toFixed(1)} s`);
  return bits.filter(Boolean).map(esc).join(' · ');
}
function resultsList(c) {
  const rs = callResults(c); if (!rs.length) return '';
  const pid = (C.detail && C.detail.chat.project_id) || '';
  return `<ol class="tool-results">${rs.map(r => {
    if (r.doc) return `<li><span class="n">${esc(r.n ?? '')}</span><div><button type="button" class="tr-doc" ${docAttrs({ id: r.doc, start: r.start, end: r.end, page: r.page, page_to: r.page_to }, pid)}>${esc(r.title || 'Source')}</button><small>${esc([pageTxt(r), r.section].filter(Boolean).join(' · '))}</small>${r.snippet ? `<p>${esc(r.snippet)}</p>` : ''}</div></li>`;
    const u = safeHref(r.url); return `<li><span class="n">${esc(r.n ?? '')}</span><div>${u ? `<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${esc(r.title || u)}</a>` : esc(r.title || '')}<small>${esc(hostOf(u))}${r.date ? ` · ${esc(r.date)}` : ''}</small>${r.snippet ? `<p>${esc(r.snippet)}</p>` : ''}</div></li>`;
  }).join('')}</ol>`;
}
function callHtml(v, c) {
  const key = `${v.id}:${c.id}`, ic = c.status === 'running' ? '<span class="tool-spin" aria-hidden="true"></span>' : icon(CALL_ICON[c.status] || 'term'), meta = callMeta(c);
  let body = `<div class="tool-k">Arguments</div><pre class="tool-pre">${esc(prettyArgs(c.args))}</pre>`;
  if (c.status === 'denied') body += `<div class="tool-err">${icon('x')}<span>${c.decided === 'timeout' ? 'Nobody answered in time, so it didn\'t run.' : `You denied it${c.reason ? `: ${esc(c.reason)}` : '.'}`}</span></div>`;
  else if (c.error) body += `<div class="tool-err">${icon('alert')}<span>${esc(c.error)}</span></div>`;
  const list = resultsList(c), page = pageView(c);
  if (page) body += page;
  else if (list) body += `<div class="tool-k">Results</div>${list}`;
  else if (c.status === 'done' && c.result) { const r = unwrapResult(c.result); body += `<div class="tool-k">Result</div><pre class="tool-pre">${esc(r.length > 4000 ? r.slice(0, 4000) + '…' : r)}</pre>`; }
  if ((c.images || []).length) body += `<div class="tool-k">${c.images.length > 1 ? 'Pictures' : 'Picture'}${c.images_to === 'model' ? '' : ' <span class="tool-k-note">(the model got a description or a note instead)</span>'}</div><div class="tool-imgs">${c.images.map(im => `<a href="/api/attachments/${esc(im.id)}" target="_blank" rel="noopener"><img src="/api/attachments/${esc(im.id)}" alt="Picture from ${esc(c.name)}" loading="lazy"></a>`).join('')}</div>`;
  if (mcpSource(c) && EFFECT_LINE[c.effect]) body = `<div class="tool-fx fx-${esc(c.effect)}">${esc(EFFECT_LINE[c.effect])}</div>` + body;
  return `<details class="tool ts-${esc(c.status)}" data-tool="${esc(key)}" ${C.openTool.has(key) ? 'open' : ''}><summary>${ic}<span class="tool-line">${callLine(c)}</span>${meta ? `<span class="tool-meta">${meta}</span>` : ''}${icon('chev')}</summary><div class="tool-body">${body}</div></details>`;
}
function askHtml(c) {
  const src = c.source && c.source !== 'builtin' ? c.source.replace(/^mcp:/, '') : '', mcp = mcpSource(c), tg = mcp && toolToggles().find(t => t.server === mcp);
  const fx = mcp && EFFECT_LINE[c.effect] ? `<div class="tool-fx fx-${esc(c.effect)}">${icon(c.effect === 'read' ? 'eye' : 'alert')}<span>${esc(EFFECT_LINE[c.effect])}</span></div>` : '';
  const where = tg && tg.where ? `<details class="tool-where"><summary>${/^https?:/i.test(tg.where) ? 'Address' : 'Command'} of ${esc(mcp)}${icon('chev')}</summary><pre class="tool-pre">${esc(tg.where)}</pre></details>` : '';
  return `<div class="tool-ask" data-ask="${esc(c.id)}" role="group" aria-label="Allow ${esc(c.name)}?">
    <div class="tool-ask-head">${icon('lock')}<span>Allow the model to use <b>${esc(mcp ? c.name.slice(mcp.length + 1) || c.name : c.name)}</b>${src ? ` from ${mcp ? 'the MCP server ' : ''}<b>${esc(src)}</b>` : ''}?</span></div>
    ${c.desc ? `<p class="tool-ask-desc">${esc(c.desc)}</p>` : ''}${fx}<pre class="tool-pre">${esc(prettyArgs(c.args))}</pre>${where}
    <div class="tool-ask-acts"><button type="button" class="btn btn-sm btn-primary" data-decide="once">Allow once</button><button type="button" class="btn btn-sm" data-decide="chat_tool" title="Don't ask again for ${esc(c.name)} in this chat">${mcp ? 'Allow this tool in this chat' : 'Allow in this chat'}</button>${src ? `<button type="button" class="btn btn-sm" data-decide="chat_source" title="Don't ask again for any tool of ${esc(src)} in this chat">${mcp ? 'Allow this server in this chat' : `Allow all of ${esc(src)}`}</button>` : ''}
      <span class="tool-deny"><input class="input" data-reason maxlength="500" placeholder="Reason (optional)" aria-label="Why you deny it (optional)" value="${esc(C.toolReason[c.id] || '')}"><button type="button" class="btn btn-sm btn-danger" data-decide="deny">Deny</button></span></div>
  </div>`;
}
/* searchState keeps a search step with when its stage began here, so a re-render doesn't restart the ranking bar. */
const searchState = d => d ? { ...d, t0: performance.now() - (d.elapsed_ms || 0) } : null;
/* searchStepHtml: while a project chat's reply searches its sources, a step like a tool call's says where it is: reading the question (the query plan of a follow-up), searching (for what the plan wrote), ranking N passages (a bar over the time that should take), then what it found. The queries are model output: esc() below. */
function searchStepHtml(v) {
  const s = v.search; if (!s || v.status !== 'streaming') return '';
  const done = s.stage === 'done', ranking = s.stage === 'ranking', qs = (s.queries || []).map(q => `“${q}”`).join(' and ');
  const text = done ? (s.no_search ? 'No search needed for this message' : s.weak ? 'No close match found' : s.count ? `Found ${plural(s.count, 'passage')} in ${plural(s.sources || 1, 'source')}` : 'No passage matched this message')
    : s.stage === 'planning' ? 'Reading the question…' : ranking ? `Ranking ${plural(s.count || 0, 'passage')}${qs ? ` for ${qs}` : ''}…` : qs ? `Searching the sources for ${qs}…` : 'Searching the sources…';
  const meta = done ? (s.ms ? `${(s.ms / 1000).toFixed(1)} s` : '') : ranking && s.eta_ms >= 1500 ? `about ${Math.round(s.eta_ms / 1000)} s` : '';
  const gone = ranking && s.eta_ms > 0 ? Math.round(Math.max(0, Math.min(performance.now() - s.t0, s.eta_ms))) : -1;
  const bar = gone >= 0 ? `<span class="ds-bar" aria-hidden="true"><i style="animation-duration:${Math.round(s.eta_ms)}ms;animation-delay:-${gone}ms"></i></span>` : '';
  return `<div class="tool ds-step ts-${done ? 'done' : 'running'}" role="status"><div class="tool-sum">${done ? icon('check') : '<span class="tool-spin" aria-hidden="true"></span>'}<span class="tool-line">${esc(text)}</span>${meta ? `<span class="tool-meta">${esc(meta)}</span>` : ''}</div>${bar}</div>`;
}
function stepsHtml(v) {
  let h = searchStepHtml(v);
  for (const st of v.steps || []) {
    if (st.reasoning) { const id = `${v.id}:r${st.round}`; h += `<details class="think" data-vid="${esc(id)}" ${C.openThink.has(id) ? 'open' : ''}><summary>${icon('chev')}<span class="think-label">Thought for ${((st.reasoning_ms || 0) / 1000).toFixed(1)} s</span></summary><div class="think-body">${esc(st.reasoning)}</div></details>`; }
    if (st.content) h += `<div class="md step-text">${md(st.content)}</div>`;
    for (const c of st.calls || []) h += callHtml(v, c) + (c.asking && v.status === 'streaming' ? askHtml(c) : '');
  }
  return h ? `<div class="tools">${h}</div>` : '';
}
/* sourcesHtml: chips for the numbered results the answer cites as [n] or [n, m]. */
function sourcesHtml(v) {
  const byN = new Map();
  for (const st of v.steps || []) for (const c of st.calls || []) for (const r of callResults(c)) if (r && r.n != null && safeHref(r.url) && !byN.has(+r.n)) byN.set(+r.n, r);
  if (!byN.size) return '';
  const cited = [...new Set([...v.content.matchAll(/\[(\d{1,3}(?:\s*[,;]\s*\d{1,3})*)\]/g)].flatMap(x => x[1].split(/[,;]/).map(n => +n.trim())))].filter(n => byN.has(n));
  if (!cited.length) return '';
  return `<div class="sources" aria-label="Sources">${cited.map(n => { const r = byN.get(n), u = safeHref(r.url); return `<a class="src-chip" href="${esc(u)}" target="_blank" rel="noopener noreferrer" title="${esc(r.title || u)}"><b>${n}</b><span>${esc(hostOf(u) || r.title || u)}</span></a>`; }).join('')}</div>`;
}
async function decideTool(btn) {
  const card = btn.closest('[data-ask]'); if (!card || !C.cur) return;
  const id = card.dataset.ask, body = { decision: btn.dataset.decide };
  if (body.decision === 'deny') body.reason = ($('[data-reason]', card) || {}).value || '';
  card.querySelectorAll('button, input').forEach(b => b.disabled = true);
  try {
    const r = await api(`/api/chats/${C.cur}/tools/${encodeURIComponent(id)}`, { method: 'POST', body });
    if (r && r.params && C.detail) C.detail.chat.params = r.params;
    delete C.toolReason[id];
  } catch (e) {
    card.querySelectorAll('button, input').forEach(b => b.disabled = false);
    toastErr("Couldn't send your answer", e);
    if (e.status === 409) reloadDetail();
  }
}

/* ===== chat: read aloud =====
   The play button under a reply asks the server for one part at a time and
   queues each in Web Audio, so the first sentence plays while the next part
   is being spoken. The voice is the chat's own (Chat settings), else the
   general one (Settings, Chat), else the first running voice model's first. */
const LANGS = { en: 'English', ru: 'Russian', zh: 'Chinese', ja: 'Japanese', ko: 'Korean', de: 'German', fr: 'French', es: 'Spanish', it: 'Italian', pt: 'Portuguese', nl: 'Dutch', da: 'Danish', sv: 'Swedish', fi: 'Finnish', pl: 'Polish', tr: 'Turkish', el: 'Greek', ar: 'Arabic', he: 'Hebrew' };
let P = null, speechSig = '';
function voiceFrom(pick) {
  const ms = speechModels(); if (!ms.length) return null;
  const [mi, vi] = (pick || '').split('|');
  const m = ms.find(x => x.instance === mi) || ms.find(x => x.state === 'running') || ms[0];
  const v = (m.voices || []).find(x => x.id === vi) || (m.voices || [])[0] || {};
  return { model: m, voice: v.id || '', label: v.label || v.id || '' };
}
const curVoice = (p = curParams()) => voiceFrom(p.voice || chatGen().voice);
/* voiceLang is the chat's language, else the general one, or auto when the voice's model doesn't speak it. */
const voiceLang = (cv, p = curParams()) => { const l = p.vlang || chatGen().voice_lang || 'auto'; return (cv.model.langs || []).includes(l) ? l : 'auto'; };
function speakBtn(v) {
  if (!speechModels().length || !v.content || v.status === 'streaming') return '';
  const on = !!P && P.vid === v.id;
  return `<button class="icon-btn speak${on ? ' on' : ''}${on && P.loading ? ' loading' : ''}" data-act="speak" title="${on ? 'Stop reading' : 'Read aloud'}" aria-label="${on ? 'Stop reading the reply' : 'Read the reply aloud'}" aria-pressed="${on}">${icon(on ? 'stop' : 'volume', 'i')}</button>`;
}
function repaintSpeak(mid) { const m = curMsgs().find(x => x.id === mid); if (m) patchMsg(m); }
function stopSpeak() {
  if (!P) return;
  const p = P; P = null;
  p.ctl.abort();
  p.sources.forEach(src => { try { src.stop(); } catch (_) {} });
  p.ac.close().catch(() => {});
  repaintSpeak(p.mid);
}
async function toggleSpeak(m, v, ac0) {
  if (P && P.vid === v.id) return stopSpeak();
  stopSpeak();
  const cv = curVoice(); if (!cv || !C.cur) { if (ac0) ac0.close().catch(() => {}); return; }
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) return toast("This browser can't play audio from AI Hub", true);
  // Made and resumed inside the click, so browsers allow it to play; talk
  // mode brings one made in the microphone's tap (ac0).
  const p = P = { vid: v.id, mid: m.id, ac: ac0 || new AC(), ctl: new AbortController(), sources: [], loading: true };
  p.ac.resume().catch(() => {});
  repaintSpeak(m.id);
  const url = `/api/chats/${C.cur}/messages/${m.id}/speech`, lang = voiceLang(cv);
  const part = async n => {
    const r = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, signal: p.ctl.signal,
      body: JSON.stringify({ variant_id: v.id, part: n, model: cv.model.instance, voice: cv.voice, lang }) });
    if (!r.ok) throw new ApiError(((await r.text()) || r.statusText).trim(), r.status);
    const total = +r.headers.get('X-Speech-Parts') || 1;
    return { total, buf: await p.ac.decodeAudioData(await r.arrayBuffer()) };
  };
  try {
    let at = 0, total = 1, next = part(0);
    for (let n = 0; n < total; n++) {
      const got = await next;
      if (P !== p) return;
      total = got.total;
      if (n + 1 < total) next = part(n + 1);
      const src = p.ac.createBufferSource();
      src.buffer = got.buf; src.connect(p.ac.destination);
      at = Math.max(at, p.ac.currentTime + 0.05); src.start(at); at += got.buf.duration;
      p.sources.push(src);
      if (n + 1 === total) src.onended = () => { if (P === p) stopSpeak(); };
      if (p.loading) { p.loading = false; repaintSpeak(m.id); }
    }
  } catch (e) {
    if (P !== p) return;
    stopSpeak();
    if (e.name !== 'AbortError') toastErr("Couldn't read the reply aloud", e);
  }
}
/* ===== chat: microphone =====
   Speak instead of typing: the recording is turned into text by a model on
   this machine that hears speech, and the words go into the message box.
   With talk mode on, a spoken message is sent at once and its reply read
   aloud. Recording live needs HTTPS or localhost; on plain http:// the
   phone's own recorder is used (voice.js). */
const MIC = { rec: null, t0: 0, timer: 0, busy: false, ac: null };
const MIC_LIMIT = 120, MIC_MAX_BYTES = 10 << 20;
const talkOn = () => pref('aihub-talk') === '1' && speechModels().length > 0;
function renderMic() {
  const b = $('#mic-btn'); if (!b) return;
  const hears = !!(S.status && S.status.hears);
  b.hidden = !hears && !MIC.rec && !MIC.busy;
  const t = $('#talk-btn'); t.hidden = !hears || !speechModels().length; t.setAttribute('aria-pressed', String(talkOn()));
  b.classList.toggle('rec', !!MIC.rec); b.classList.toggle('busy', MIC.busy); b.disabled = MIC.busy;
  b.title = MIC.rec ? 'Stop, and turn it into text' : MIC.busy ? 'Turning the recording into text…' : 'Speak instead of typing';
  b.setAttribute('aria-label', b.title);
  $('#mic-rec').hidden = !MIC.rec;
}
function micTick() {
  const s = Math.floor((Date.now() - MIC.t0) / 1000);
  $('#mic-time').textContent = `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
  if (s >= MIC_LIMIT) micStop();
}
/* talkContext is made and resumed inside the tap, so the reply may play when
   it arrives (browsers allow sound only after a tap). */
function talkContext() {
  if (!talkOn()) return;
  const AC = window.AudioContext || window.webkitAudioContext; if (!AC) return;
  if (MIC.ac) MIC.ac.close().catch(() => {});
  MIC.ac = new AC(); MIC.ac.resume().catch(() => {});
}
async function micStart() {
  stopSpeak();
  if (!AIHubVoice.canRecordLive()) { talkContext(); $('#mic-file').value = ''; $('#mic-file').click(); return; }
  try {
    const rec = await AIHubVoice.record();
    MIC.rec = rec; MIC.t0 = Date.now(); micTick(); MIC.timer = setInterval(micTick, 500);
    renderMic();
    const blob = await rec.done;
    clearInterval(MIC.timer); MIC.rec = null; renderMic();
    if (blob) await micText(blob);
  } catch (e) { toast(AIHubVoice.micError(e), true); }
  finally { clearInterval(MIC.timer); MIC.rec = null; renderMic(); }
}
function micStop() { if (MIC.rec) { talkContext(); MIC.rec.stop(); } }
async function micText(blob) {
  MIC.busy = true; renderMic();
  try {
    const wav = await AIHubVoice.toWav(blob);
    if (wav.size > MIC_MAX_BYTES) throw new Error('The recording is too long. Keep it under two minutes.');
    const r = await fetch('/api/transcribe', { method: 'POST', headers: { 'Content-Type': 'audio/wav' }, body: wav });
    const body = await r.text();
    if (!r.ok) throw new ApiError((body || r.statusText).trim(), r.status);
    const text = (JSON.parse(body).text || '').trim();
    if (!text) { toast('No words were heard. Try again, a little closer to the microphone.'); return; }
    const el = $('#chat-input'), before = el.value.trimEnd();
    el.value = before ? `${before} ${text}` : text;
    autoGrow(); el.dispatchEvent(new Event('input'));
    if (talkOn() && !before && !C.att.length) {
      const ac = MIC.ac; MIC.ac = null;
      await sendMsg(el.value);
      // Sent (the box is empty again): read this chat's reply aloud when it's done.
      if (!el.value && C.cur) C.talk = { chat: C.cur, ac }; else if (ac) ac.close().catch(() => {});
    } else el.focus();
  } catch (e) { toastErr("The recording wasn't turned into text", e); }
  finally { MIC.busy = false; renderMic(); }
}
$('#mic-btn').addEventListener('click', () => { if (MIC.busy) return; if (MIC.rec) micStop(); else micStart(); });
$('#mic-cancel').addEventListener('click', () => { if (MIC.rec) MIC.rec.cancel(); });
$('#mic-file').addEventListener('change', e => { const f = e.target.files && e.target.files[0]; if (f) micText(f); });
$('#talk-btn').addEventListener('click', () => {
  const on = !talkOn(); pref('aihub-talk', on ? '1' : null); renderMic();
  toast(on ? 'Replies to spoken messages will be read aloud' : 'Replies are no longer read aloud');
});
const upState = m => m.state === 'running' || m.state === 'unhealthy';
/* voiceOptions lists every voice model's voices, grouped by model, for a <select>. */
const voiceOptions = sel => speechModels().map(m => `<optgroup label="${esc(m.model)}${upState(m) ? '' : ` (${esc(stateOf(m.state)[0].toLowerCase())})`}">${(m.voices || []).map(v => `<option value="${esc(m.instance + '|' + v.id)}"${m.instance + '|' + v.id === sel ? ' selected' : ''}>${esc(v.label)}</option>`).join('')}</optgroup>`).join('');
const langOptions = (langs, sel) => langs.map(l => `<option value="${esc(l)}"${l === sel ? ' selected' : ''}>${esc(LANGS[l] || l)}</option>`).join('');
function renderSpeechPrefs() {
  const ms = speechModels(), box = $('#speech-prefs');
  box.hidden = !ms.length; if (!ms.length) return;
  const p = panelParams(), gen = chatGen(), gv = voiceFrom(gen.voice), cv = curVoice(p), lang = voiceLang(cv, p);
  const sig = JSON.stringify([ms.map(m => [m.instance, m.state, m.voices, m.langs]), p.voice || '', p.vlang || '', gen.voice || '', gen.voice_lang || '', cv.model.instance, cv.voice, lang]);
  if (sig === speechSig) return; speechSig = sig;
  const own = p.voice ? `${cv.model.instance}|${cv.voice}` : '';
  $('#p-voice').innerHTML = `<option value=""${own ? '' : ' selected'}>General: ${esc(gv.label)} (${esc(gv.model.model)})</option>` + voiceOptions(own);
  const glang = gen.voice_lang && (cv.model.langs || []).includes(gen.voice_lang) ? LANGS[gen.voice_lang] || gen.voice_lang : 'same as the reply';
  $('#p-vlang').innerHTML = `<option value=""${p.vlang ? '' : ' selected'}>General: ${esc(glang)}</option><option value="auto"${p.vlang === 'auto' ? ' selected' : ''}>Same as the reply</option>` + langOptions(cv.model.langs || [], p.vlang);
  $('#p-voice-hint').textContent = `${cv.model.instance}${upState(cv.model) ? '' : ` is ${stateOf(cv.model.state)[0].toLowerCase()}`}. Speaks ${(cv.model.langs || []).map(l => LANGS[l] || l).join(', ')}.`;
}
$('#p-voice').addEventListener('change', e => { editParam('voice', e.target.value || null); renderSpeechPrefs(); });
$('#p-vlang').addEventListener('change', e => { editParam('vlang', e.target.value || null); renderSpeechPrefs(); });

/* ===== chat: LoRAs for image models =====
   Picked per chat and per image model: params.loras = { instance: [{id, w}] },
   id being the LoRA's path in the model's LoRA folder (from /api/status). */
const MAX_LORAS = 4;
const lorasIn = p => (((p.loras || {})[curInstance()]) || []).filter(x => x && x.id);
const loraPicks = () => lorasIn(curParams());
const panelLoras = () => lorasIn(panelParams());
function setLoraPicks(list) {
  const all = { ...(panelParams().loras || {}) };
  if (list.length) all[curInstance()] = list; else delete all[curInstance()];
  editParam('loras', all);
}
const fmtW = w => (+w).toFixed(2).replace(/\.?0+$/, '') || '0';
const curImage = () => { const x = byName(curInstance()); return isImageGen(x) ? imageInfo(x.name) : null; };
const loraOf = id => ((curImage() || {}).loras || []).find(c => c.id === id);
let loraSig = '';
function renderLoras() {
  const I = curImage(), name = curInstance();
  $('#lora-prefs').hidden = !I; renderLoraChip();
  if (!I) { loraSig = ''; return; }
  const cs = I.loras || [], picks = panelLoras();
  const sig = JSON.stringify([C.cur || 'draft', name, cs, picks.map(p => p.id), I.lora_dir, I.lora_fixed]);
  if (sig === loraSig) return; loraSig = sig;
  $('#lora-list').innerHTML = picks.map((p, i) => {
    const c = cs.find(c => c.id === p.id), del = n => `<button class="icon-btn" data-lora-del="${i}" aria-label="Remove ${esc(n)}">${icon('x', 'i')}</button>`;
    if (!c) return `<div class="lora-row gone"><div class="lora-top"><b title="${esc(p.id)}">${esc(p.id)}</b>${del(p.id)}</div><span class="hint">This LoRA is no longer in ${esc(name)}'s folder. Remove it to make images again.</span></div>`;
    const tips = [c.hint ? esc(c.hint) : '', c.trigger ? `Prompt with <code>${esc(c.trigger)}</code><button type="button" data-lora-trig="${i}">Add to message</button>` : ''].filter(Boolean).join(' ');
    return `<div class="lora-row"><div class="lora-top"><b title="${esc(c.id)}">${esc(c.name)}</b>${del(c.name)}</div>
      <div class="slider-field"><label for="lora-w-${i}">Strength<span class="hint">0 turns it off</span></label><input type="range" min="0" max="2" step="0.05" value="${+p.w}" data-lora-r="${i}" aria-label="${esc(c.name)} strength slider"><input class="input num" id="lora-w-${i}" inputmode="decimal" value="${fmtW(p.w)}" data-lora-w="${i}"></div>
      ${tips ? `<span class="hint">${tips}</span>` : ''}</div>`;
  }).join('');
  const left = cs.filter(c => !picks.some(p => p.id === c.id)), built = left.filter(c => c.key), own = left.filter(c => !c.key);
  const opt = c => `<option value="${esc(c.id)}">${esc(c.name)}${c.key ? '' : ` (${c.size_mb ? fmtSize(c.size_mb) : 'under 1 MB'})`}</option>`;
  const add = $('#lora-add');
  add.hidden = !left.length || picks.length >= MAX_LORAS;
  add.innerHTML = `<option value="">${picks.length ? 'Add another LoRA' : 'Add a LoRA'}</option>${built.length ? `<optgroup label="Built in">${built.map(opt).join('')}</optgroup>` : ''}${own.length ? `<optgroup label="Your files">${own.map(opt).join('')}</optgroup>` : ''}`;
  const hint = [];
  if (!cs.length) hint.push(`${esc(name)} has no LoRAs yet.`);
  if (I.lora_fixed) hint.push(`Always on: ${esc(I.lora_fixed)}.`);
  if (picks.length >= MAX_LORAS) hint.push(`Up to ${MAX_LORAS} at once.`);
  hint.push(I.lora_dir ? `Your own: put .safetensors files made for ${esc(I.model)} in <span class="mono">${esc(I.lora_dir)}</span> on the server; they show up here within a few seconds.`
    : `To use your own LoRAs, set <span class="mono">lora_dir</span> for ${esc(name)} in Settings, Add-ons, Image generation.`);
  $('#lora-hint').innerHTML = hint.join(' ');
}
function renderLoraChip() {
  const I = curImage(), ch = $('#lora-chip'), picks = loraPicks();
  ch.hidden = !I || !((I.loras || []).length || picks.length);
  if (ch.hidden) return;
  const names = picks.filter(p => p.w > 0).map(p => (loraOf(p.id) || { name: p.id }).name);
  $('#lora-chip-text').textContent = !names.length ? 'LoRA' : names.length === 1 ? names[0] : `${names.length} LoRAs`;
  ch.classList.toggle('on', names.length > 0);
  ch.title = names.length ? `LoRAs: ${names.join(', ')}. Change them in Chat settings.` : 'Add a LoRA: a style or skill for this image model';
}
const setLoraWeight = (i, v) => { const ps = panelLoras(); if (!ps[i]) return; ps[i] = { ...ps[i], w: v }; setLoraPicks(ps); };
$('#lora-add').addEventListener('change', e => {
  const c = loraOf(e.target.value); e.target.value = ''; if (!c) return;
  setLoraPicks([...panelLoras(), { id: c.id, w: c.weight || 1 }]); renderLoras();
});
$('#lora-list').addEventListener('input', e => {
  const i = e.target.dataset.loraR; if (i === undefined) return;
  setLoraWeight(+i, +e.target.value); $(`#lora-w-${i}`).value = fmtW(e.target.value);
});
$('#lora-list').addEventListener('change', e => {
  const i = e.target.dataset.loraW; if (i === undefined) return;
  let v = parseFloat(e.target.value); v = isNaN(v) ? 1 : Math.min(2, Math.max(0, v));
  setLoraWeight(+i, v); e.target.value = fmtW(v); $(`[data-lora-r="${i}"]`).value = v;
});
$('#lora-list').addEventListener('click', e => {
  const d = e.target.closest('[data-lora-del]'), t = e.target.closest('[data-lora-trig]');
  if (d) { const ps = panelLoras(); ps.splice(+d.dataset.loraDel, 1); setLoraPicks(ps); renderLoras(); }
  if (t) {
    const c = loraOf((panelLoras()[+t.dataset.loraTrig] || {}).id), inp = $('#chat-input'); if (!c || !c.trigger) return;
    if (!inp.value.includes(c.trigger)) { inp.value = c.trigger + ' ' + inp.value.trimStart(); inp.dispatchEvent(new Event('input')); }
    inp.focus();
  }
});
function openParams() {
  const sh = $('#chat-shell');
  if (wide()) pref('aihub-params', 'open'); else { sh.classList.add('params-m'); sh.classList.remove('hist-m'); }
  applyPanels(); loadChatGen();
}
$('#lora-chip').addEventListener('click', () => { openParams(); $('#lora-prefs').scrollIntoView({ block: 'nearest' }); });

/* attachments: picker, paste, drag and drop. Images go as they are; text
   files as UTF-8; documents (PDF, Word, Excel...) as the original plus its
   text, read by Tika when the server has it and by the browser otherwise. */
const IMG_TYPES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp'];
const limits = () => Object.assign({ max_doc_bytes: 32 << 20, max_text_bytes: 2 << 20, max_image_bytes: 10 << 20, max_files: 8, max_total_bytes: 64 << 20 }, S.status && S.status.documents);
const tikaInfo = () => (S.status && S.status.documents && S.status.documents.tika) || null;
const readerInfo = () => (S.status && S.status.documents && S.status.documents.images) || null;
/* The image reader describes images for a model that can't see; one that can
   gets the image itself. Unknown props (model stopped) count as can't see. */
const needsReader = name => !!readerInfo() && !(cachedProps(name) || {}).vision;
const readerUp = () => { const R = readerInfo(); return !!R && (R.state === 'running' || R.state === 'unhealthy'); };
const withName = (a, msg) => msg.includes(a.name) ? msg : `${a.name} ${msg}`;
function dropAtts() { C.att.forEach(a => { if (a.ctl) a.ctl.abort(); if (a.url) URL.revokeObjectURL(a.url); }); C.att = []; }
function failAtt(a, e) {
  const i = C.att.indexOf(a);
  if (i >= 0) C.att.splice(i, 1);
  renderAtt();
  if (e && e.name !== 'AbortError') toast(withName(a, e.message || String(e)), true);
}
/* track runs a file's reading; the chip shows it until it settles. */
function track(a, work) { C.att.push(a); run(a, work); }
function run(a, work) {
  a.state = 'reading'; a.ctl = new AbortController();
  a.ready = work(a).then(() => { if (a.state === 'reading') a.state = 'ready'; if (C.att.includes(a)) renderAtt(); }, e => failAtt(a, e));
}
/* fromWebp redraws a WebP image as PNG (JPEG if the PNG would be too big):
   llama-server can't decode WebP, for vision models or the image reader. */
async function fromWebp(a) {
  a.status = 'Converting from WebP'; renderAtt();
  const bmp = await createImageBitmap(a.file), c = document.createElement('canvas');
  c.width = bmp.width; c.height = bmp.height;
  const g = c.getContext('2d'); g.drawImage(bmp, 0, 0);
  const blob = (q, type) => new Promise(r => c.toBlob(r, type, q));
  let out = await blob(undefined, 'image/png'), type = 'image/png';
  if (out && out.size > limits().max_image_bytes) {
    g.globalCompositeOperation = 'destination-over'; g.fillStyle = '#fff'; g.fillRect(0, 0, c.width, c.height);
    out = await blob(0.9, 'image/jpeg'); type = 'image/jpeg';
  }
  bmp.close();
  if (!out) throw new Error("couldn't be converted from WebP. Save it as PNG or JPEG and attach that.");
  if (out.size > limits().max_image_bytes) throw new Error(`is over ${limits().max_image_bytes >> 20} MB once converted from WebP. Attach a smaller image.`);
  const name = a.name.replace(/\.webp$/i, '') + (type === 'image/png' ? '.png' : '.jpg');
  if (a.url) URL.revokeObjectURL(a.url);
  Object.assign(a, { file: new File([out], name, { type }), name, mime: type, size: out.size, url: URL.createObjectURL(out) });
}
/* describeImage asks the image reader what an image shows. A failure keeps
   the image: the server tries again when the message is sent. */
async function describeImage(a) {
  const R = readerInfo(); a.status = `Reading with ${R ? R.instance : 'the image reader'}`; renderAtt();
  let r = null, j = {};
  try {
    r = await fetch('/api/describe', { method: 'POST', body: a.file, signal: a.ctl.signal, headers: { 'Content-Type': a.mime } });
    j = await r.json().catch(() => ({}));
  } catch (e) { if (e.name === 'AbortError') throw e; }
  if (!r || !r.ok || !j.text) {
    const why = (j.error || (r ? `the image reader answered ${r.status}` : "it didn't reach AI Hub")).replace(/\.$/, '');
    a.note = `Not described yet (${why}).`;
    toast(`${a.name} wasn't described: ${why}. It is tried again when you send it.`, true);
    return;
  }
  Object.assign(a, { text: j.text, via: 'reader', tokens: DocRead.tokens(j.text), truncated: !!j.truncated });
}
function addFiles(list) {
  const L = limits();
  for (const f of list) {
    if (C.att.length >= L.max_files) { toast(`Attach at most ${L.max_files} files per message`, true); break; }
    if (f.type.startsWith('image/') && !DocRead.where(f)) {
      if (!IMG_TYPES.includes(f.type)) { toast(`${f.name}: images must be PNG, JPEG, GIF or WebP`, true); continue; }
      if (f.size > L.max_image_bytes) { toast(`${f.name} is over ${L.max_image_bytes >> 20} MB. Attach a smaller image.`, true); continue; }
      const img = { kind: 'image', name: f.name || 'pasted-image.png', mime: f.type, size: f.size, file: f, url: URL.createObjectURL(f) };
      const webp = f.type === 'image/webp', describe = !isImageGen(byName(curInstance())) && needsReader(curInstance()) && readerUp();
      if (webp || describe) track(img, async a => { if (webp) await fromWebp(a); if (describe) await describeImage(a); });
      else C.att.push(img);
    } else if (f.size > L.max_doc_bytes) toast(`${f.name} is over ${L.max_doc_bytes >> 20} MB. Attach a smaller file.`, true);
    else if (DocRead.where(f)) track({ kind: 'doc', name: f.name, mime: f.type, size: f.size, file: f, label: DocRead.label(f) }, readDoc);
    else track({ kind: 'file', name: f.name || 'pasted.txt', mime: 'text/plain', size: f.size, file: f, status: 'Checking' }, readText);
  }
  renderAtt(); $('#chat-input').focus();
}
/* decodeText returns the file as text, or null if it isn't UTF-8 or UTF-16. */
function decodeText(u8) {
  let enc = 'utf-8', start = 0;
  if (u8[0] === 0xEF && u8[1] === 0xBB && u8[2] === 0xBF) start = 3;
  else if (u8[0] === 0xFF && u8[1] === 0xFE) { enc = 'utf-16le'; start = 2; }
  else if (u8[0] === 0xFE && u8[1] === 0xFF) { enc = 'utf-16be'; start = 2; }
  try {
    const t = new TextDecoder(enc, { fatal: true }).decode(u8.subarray(start));
    return t.includes('\0') ? null : t;
  } catch (_) { return null; }
}
async function readText(a) {
  const L = limits(), text = decodeText(new Uint8Array(await a.file.arrayBuffer()));
  if (text === null) {
    // Not UTF-8: a binary file, or text in an older encoding that Tika can detect.
    if (tikaInfo()) { Object.assign(a, { kind: 'doc', label: DocRead.label(a.file), mime: a.file.type }); return readDoc(a); }
    throw new Error("isn't a UTF-8 text file or a document AI Hub can read. If it is text in another encoding, save it as UTF-8 or set up Tika (see Settings, Documents), which detects encodings.");
  }
  const [t, cut] = DocRead.cut(text, L.max_text_bytes);
  a.file = new File([t], a.name, { type: 'text/plain' }); a.size = a.file.size;
  a.tokens = DocRead.tokens(t); a.truncated = cut;
  if (cut) toast(`${a.name} is over ${L.max_text_bytes >> 20} MB; only the first ${L.max_text_bytes >> 20} MB is sent.`);
}
async function extractTika(a) {
  let r;
  try {
    r = await fetch('/api/extract', { method: 'POST', body: a.file, signal: a.ctl.signal, headers: { 'Content-Type': a.file.type || 'application/octet-stream', 'X-File-Name': encodeURIComponent(a.name) } });
  } catch (e) { if (e.name === 'AbortError') throw e; throw Object.assign(new Error("didn't reach AI Hub"), { reason: 'unreachable' }); }
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw Object.assign(new Error(j.error || `Tika failed (${r.status})`), { reason: j.reason || 'unreachable' });
  return j;
}
// Tika jumbles the slide order of some .pptx files and drops slide numbers;
// the browser keeps both, so it reads those first even when Tika is set up.
const BROWSER_FIRST = /^(pptx|pptm|ppsx|ppsm|potx)$/;
async function readDoc(a) {
  const L = limits(), t = tikaInfo(), inBrowser = DocRead.where(a.file) === 'browser';
  let res = null, tikaErr = null;
  if (t && inBrowser && BROWSER_FIRST.test(DocRead.typeOf(a.file))) {
    a.status = 'Reading'; renderAtt();
    try { return await useDoc(a, await DocRead.read(a.file, a.ctl.signal, L.max_text_bytes)); } catch (e) {
      if (e.name === 'AbortError' || e.reason === 'encrypted') throw e;
    }
  }
  // Skip a Tika that is known to be down when the browser can do the job.
  if (t && !(t.checked && !t.ok && inBrowser)) {
    a.status = 'Reading with Tika'; renderAtt();
    try { res = await extractTika(a); } catch (e) {
      if (e.name === 'AbortError' || e.reason === 'encrypted' || e.reason === 'too_large') throw e;
      if (!inBrowser) throw new Error(`can't be read right now: ${e.message}`);
      tikaErr = e;
    }
  }
  if (!res) {
    if (!inBrowser) {
      const office = /^(doc|dot|ppt|pps|pot)$/.test(DocRead.typeOf(a.file));
      throw new Error(t ? `can't be read: Tika isn't answering, and the browser can't read ${a.label} files.`
        : `can't be read here: ${a.label} files need Tika, which isn't set up on this server. ${office ? 'Save it as .docx or .pptx (or PDF), or see' : 'See'} Settings, Documents.`);
    }
    a.status = 'Reading'; renderAtt();
    res = await DocRead.read(a.file, a.ctl.signal, L.max_text_bytes);
    if (tikaErr) a.note = `Tika didn't read it (${tikaErr.message.replace(/\.$/, '')}), so the browser did.`;
  }
  return useDoc(a, res);
}
function useDoc(a, res) {
  if (!res.text) return pagesAsImages(a);
  Object.assign(a, { text: res.text, via: res.via, pages: res.pages, slides: res.slides, sheets: res.sheets, truncated: res.truncated, tokens: DocRead.tokens(res.text) });
  if (res.truncated) toast(`${a.name} has more text than one message carries; only the first ${limits().max_text_bytes >> 20} MB of it is sent.`);
}
/* A PDF without text is usually a scan: models with a vision projector can
   read its pages as images. */
async function pagesAsImages(a) {
  const pdf = DocRead.typeOf(a.file) === 'pdf', name = curInstance() || 'this instance', p = cachedProps(curInstance());
  if (!pdf) throw new Error('has no text in it for the model to read.');
  const R = needsReader(curInstance()) ? readerInfo() : null;
  if (!(p && p.vision) && !R) throw new Error(`has no text layer (it looks like a scan). Pick an instance with a vision projector to send its pages as images, turn on the image reader${tikaInfo() ? ", or run Tika's -full image, which reads scans" : ''}.`);
  a.status = 'Turning pages into images'; renderAtt();
  const free = limits().max_files - C.att.length + 1;
  const { files, total } = await DocRead.pdfImages(a.file, free, a.ctl.signal);
  const i = C.att.indexOf(a);
  if (i < 0) return;
  const imgs = files.map(f => ({ kind: 'image', name: f.name, mime: f.type, size: f.size, file: f, url: URL.createObjectURL(f) }));
  C.att.splice(i, 1, ...imgs);
  a.state = 'replaced';
  if (R && readerUp()) imgs.forEach(img => run(img, describeImage));
  renderAtt();
  toast(`${a.name} has no text layer (it looks like a scan), so ${files.length === total ? (total === 1 ? 'its page was' : `its ${total} pages were`) : `the first ${files.length} of its ${total} pages were`} attached as ${files.length === 1 ? 'an image' : 'images'} for ${R ? `${R.instance} to describe` : `${name} to read`}.`);
}
$('#att-file').addEventListener('change', e => { addFiles([...e.target.files]); e.target.value = ''; });
$('#att-row').addEventListener('click', e => { const b = e.target.closest('[data-rmatt]'); if (b) { const [a] = C.att.splice(+b.dataset.rmatt, 1); if (a && a.ctl) a.ctl.abort(); if (a && a.url) URL.revokeObjectURL(a.url); renderAtt(); } });
$('#chat-input').addEventListener('paste', e => { const fs = [...((e.clipboardData && e.clipboardData.files) || [])]; if (fs.length) { e.preventDefault(); addFiles(fs); } });
const conv = $('#conv'); let dragN = 0;
conv.addEventListener('dragenter', e => { if ([...e.dataTransfer.types].includes('Files')) { e.preventDefault(); dragN++; conv.classList.add('dragging'); } });
conv.addEventListener('dragover', e => { if (conv.classList.contains('dragging')) e.preventDefault(); });
conv.addEventListener('dragleave', () => { if (--dragN <= 0) { dragN = 0; conv.classList.remove('dragging'); } });
conv.addEventListener('drop', e => { e.preventDefault(); dragN = 0; conv.classList.remove('dragging'); addFiles([...e.dataTransfer.files]); });

/* ===== chat: history, picker, panels, params ===== */
function newChat() {
  if (!C.cur && !curMsgs().length) { if (C.draft && C.draft.folder) { C.draft.folder = ''; renderHist(); renderThread(true); } $('#chat-input').focus(); openHist(false); return; }
  openChat(null); $('#chat-input').focus();
}
$('#new-chat').addEventListener('click', newChat); $('#new-chat-m').addEventListener('click', newChat);
$('#new-folder').addEventListener('click', () => newFolder(null));
$('#hist-q').addEventListener('input', e => { C.q = e.target.value; searchChats(); });
$('#hist-q').addEventListener('keydown', e => { if (e.key === 'Escape') { e.target.value = ''; C.q = ''; loadChatList(); } });
async function patchChat(id, body) { try { const c = await api(`/api/chats/${id}`, { method: 'PATCH', body }); if (C.detail && C.cur === id) Object.assign(C.detail.chat, c); return c; } catch (e) { toastErr("Couldn't save the chat", e); return null; } }
/* showHist opens the history for an inline edit and reports whether it was a closed phone overlay (closed again after). */
function showHist() {
  // The narrow-screen history panel is slid off with a transform, so check
  // the panel state rather than the row's layout.
  const sh = $('#chat-shell'), overlay = !wide() && !sh.classList.contains('hist-m');
  if (wide() ? sh.classList.contains('hist-closed') : overlay) openHist(true);
  return overlay;
}
async function clearSearch() { if (C.q) { C.q = ''; $('#hist-q').value = ''; await loadChatList(); } }
/* inlineEdit puts a text field in a history row: Enter or leaving it saves, Esc cancels. */
function inlineEdit(host, { value = '', label, placeholder = '', max = 80, save, overlay }) {
  host.removeAttribute('draggable'); host.scrollIntoView({ block: 'nearest' });
  host.innerHTML = `<input class="hist-rename" value="${esc(value)}" aria-label="${esc(label)}" placeholder="${esc(placeholder)}" maxlength="${max}">`;
  const inp = host.querySelector('input'); inp.focus(); inp.select(); C.inlineEdit = true;
  let done = false;
  const finish = async ok => {
    if (done) return; done = true; C.inlineEdit = false;
    const v = inp.value.trim(); if (ok && v && v !== value) await save(v);
    await loadChatList(); renderHead(); if (overlay) openHist(false);
  };
  inp.addEventListener('keydown', e => { e.stopPropagation(); if (e.isComposing) return; if (e.key === 'Enter') finish(true); if (e.key === 'Escape') finish(false); });
  inp.addEventListener('click', e => e.stopPropagation());
  inp.addEventListener('blur', () => finish(true));
}
async function renameChat(c) {
  const rowOf = () => $(`.hist-item[data-id="${c.id}"]`), overlay = showHist();
  if (!rowOf()) await clearSearch();
  if (!rowOf() && folderById(c.folder_id)) { setFolderOpen(c.folder_id, true); renderHist(); }
  const host = rowOf(); if (!host) return;
  inlineEdit(host, { value: c.title, label: 'Chat name', max: 120, overlay, save: v => patchChat(c.id, { title: v }) });
}
async function moveChat(c, fid) {
  if (!await patchChat(c.id, { folder_id: fid })) return;
  const f = folderById(fid); toast(f ? `Moved to ${f.name}` : 'Removed from the folder');
  await loadChatList();
}
/* newFolder asks for a name in the history; given a chat, it moves the chat into the new folder. */
async function newFolder(c) {
  const overlay = showHist(); await clearSearch();
  const list = $('#hist-list'), empty = $('.empty', list); if (empty) empty.remove();
  let box = $('.hist-folders', list); if (!box) { box = document.createElement('div'); box.className = 'hist-folders'; list.prepend(box); }
  const host = document.createElement('div'); host.className = 'hist-fold'; box.appendChild(host);
  inlineEdit(host, { label: 'New folder name', placeholder: 'Folder name', overlay, save: async v => {
    let f;
    try { f = await api('/api/folders', { method: 'POST', body: { name: v } }); } catch (e) { return toastErr("Couldn't make the folder", e); }
    C.folders.push(f); setFolderOpen(f.id, true);
    if (c) await moveChat(c, f.id);
  } });
}
async function renameFolder(f) {
  const overlay = showHist(); await clearSearch();
  const host = $(`.hist-fold[data-fid="${f.id}"] .hist-fhead`); if (!host) return;
  inlineEdit(host, { value: f.name, label: 'Folder name', overlay, save: async v => {
    try { await api(`/api/folders/${f.id}`, { method: 'PATCH', body: { name: v } }); } catch (e) { toastErr("Couldn't rename the folder", e); }
  } });
}
async function deleteFolder(f) {
  const n = f.chats || 0, chats = n === 1 ? '1 chat' : `${n} chats`;
  const r = n ? await confirmDlg(`Delete the folder “${f.name}”?`, `It holds ${chats}. Move ${n === 1 ? 'it' : 'them'} out to the chat list, or delete ${n === 1 ? 'it' : 'them'} with the folder.`, 'Delete the folder and its chats', `Move its ${chats} out`)
    : await confirmDlg(`Delete the folder “${f.name}”?`, 'The folder is empty.', 'Delete folder');
  if (!r) return;
  const del = n > 0 && r === true, gone = del ? C.list.filter(c => c.folder_id === f.id).map(c => c.id) : [];
  try { await api(`/api/folders/${f.id}?chats=${del ? 'delete' : 'move'}`, { method: 'DELETE' }); } catch (e) { return toastErr("Couldn't delete the folder", e); }
  toast(del ? `Folder and ${chats} deleted` : 'Folder deleted');
  gone.forEach(id => pref('aihub-draft-' + id, null));
  setFolderOpen(f.id, false);
  if (C.draft && C.draft.folder === f.id) C.draft.folder = '';
  if (C.cur && (gone.includes(C.cur) || (del && C.detail && C.detail.chat.folder_id === f.id))) openChat(null);
  else if (C.detail && C.detail.chat.folder_id === f.id) C.detail.chat.folder_id = '';
  else if (!C.cur) renderThread(true);
  await loadChatList();
}
function newChatIn(f) {
  if (C.cur || curMsgs().length || !C.draft) openChat(null);
  C.draft.folder = f.id; setFolderOpen(f.id, true); renderHist(); renderThread(true);
  $('#chat-input').focus(); openHist(false);
}
const folderMenu = f => [['plus', 'New chat here', () => newChatIn(f)], ['pencil', 'Rename', () => renameFolder(f)], null, ['trash', 'Delete folder', () => deleteFolder(f), 'danger']];
function moveMenu(c, anchor) {
  if (!anchor.isConnected) anchor = $(`[data-hmenu="${c.id}"]`) || $('#conv-more');
  openMenu(anchor, ['Move to folder', ...C.folders.map(f => [f.id === c.folder_id ? 'check' : 'folder', f.name, () => { if (f.id !== c.folder_id) moveChat(c, f.id); }]), C.folders.length ? null : undefined, ['folder-plus', 'New folder…', () => newFolder(c)]].filter(x => x !== undefined));
}
function deleteChat(c) {
  confirmDlg(`Delete “${c.title}”?`, 'The chat and its messages are removed from the history on this server.', 'Delete chat').then(async ok => {
    if (!ok) return;
    try { await api(`/api/chats/${c.id}`, { method: 'DELETE' }); toast('Chat deleted'); } catch (e) { return toastErr("Couldn't delete the chat", e); }
    pref('aihub-draft-' + c.id, null);
    if (C.cur === c.id) openChat(null); await loadChatList();
  });
}
const chatMenu = (c, anchor) => [['pencil', 'Rename', () => renameChat(c)], ...(c.project_id ? [] : [['pin', c.pinned ? 'Unpin' : 'Pin to top', async () => { await patchChat(c.id, { pinned: !c.pinned }); loadChatList(); }],
  ['folder', 'Move to folder', () => moveMenu(c, anchor)], ...(folderById(c.folder_id) ? [['folder-minus', 'Remove from folder', () => moveChat(c, '')]] : [])]),
  ['download', 'Export as Markdown', () => { location.href = `/api/chats/${c.id}/export`; }], null, ['trash', 'Delete chat', () => deleteChat(c), 'danger']];
$('#hist-list').addEventListener('click', e => {
  const o = e.target.closest('[data-open]'); if (o) return openChat(o.dataset.open);
  const gp = e.target.closest('[data-gproj]'); if (gp) return go('docs/' + gp.dataset.gproj);
  if (e.target.closest('[data-draft]')) { $('#chat-input').focus(); openHist(false); return; }
  const t = e.target.closest('[data-ftoggle]');
  if (t) { const id = t.dataset.ftoggle; setFolderOpen(id, !FOPEN.has(id)); renderHist(); const b = $(`[data-ftoggle="${id}"]`); if (b) b.focus(); return; }
  const fm = e.target.closest('[data-fmenu]'); if (fm) { const f = folderById(fm.dataset.fmenu); if (f) openMenu(fm, folderMenu(f)); return; }
  const mm = e.target.closest('[data-hmenu]'); if (mm) { const c = C.list.find(y => y.id === mm.dataset.hmenu); if (c) openMenu(mm, chatMenu(c, mm)); }
});
$('#conv-more').addEventListener('click', e => { if (C.detail) openMenu(e.currentTarget, chatMenu(C.detail.chat, e.currentTarget)); });

/* Desktop drag and drop: a chat onto a folder (or out to the chat list), a folder above or below another. Phones use the menus. */
{
  const HL = $('#hist-list'), MARKS = ['drop-in', 'drop-before', 'drop-after', 'drop-out'];
  const unmark = keep => $$('.' + MARKS.join(', .'), HL).forEach(x => { if (x !== keep) x.classList.remove(...MARKS); });
  const target = e => {
    const d = C.drag; if (!d) return null;
    if (d.kind === 'chat') {
      const f = e.target.closest('[data-fdrop]');
      if (f) return f.dataset.fdrop !== d.c.folder_id ? { fid: f.dataset.fdrop, el: f.closest('.hist-fold'), mark: 'drop-in' } : null;
      const lo = e.target.closest('.hist-loose');
      return lo && folderById(d.c.folder_id) ? { fid: '', el: lo, mark: 'drop-out' } : null;
    }
    const fold = e.target.closest('.hist-fold[data-fid]'); if (!fold || fold.dataset.fid === d.id) return null;
    const h = fold.querySelector('.hist-fhead').getBoundingClientRect(), before = e.clientY < h.top + h.height / 2;
    return { fold: fold.dataset.fid, before, el: fold, mark: before ? 'drop-before' : 'drop-after' };
  };
  const end = () => { unmark(null); $$('.dragging', HL).forEach(x => x.classList.remove('dragging')); HL.classList.remove('drag-chat'); C.drag = null; };
  HL.addEventListener('dragstart', e => {
    const row = e.target.closest && e.target.closest('.hist-item[data-id], .hist-fhead[data-fdrop]'); if (!row || C.q.trim()) return;
    if (row.classList.contains('hist-item')) { const c = C.list.find(x => x.id === row.dataset.id); if (!c) return; C.drag = { kind: 'chat', c }; }
    else C.drag = { kind: 'folder', id: row.dataset.fdrop };
    e.dataTransfer.effectAllowed = 'move'; e.dataTransfer.setData('text/plain', C.drag.kind === 'chat' ? C.drag.c.title : (folderById(C.drag.id) || {}).name || '');
    const el = C.drag.kind === 'chat' ? row : row.closest('.hist-fold');
    requestAnimationFrame(() => { if (!C.drag) return; el.classList.add('dragging'); if (C.drag.kind === 'chat') HL.classList.add('drag-chat'); });
  });
  HL.addEventListener('dragover', e => {
    const t = target(e); unmark(t && t.el); if (!t) return;
    e.preventDefault(); e.dataTransfer.dropEffect = 'move';
    if (!t.el.classList.contains(t.mark)) { t.el.classList.remove(...MARKS); t.el.classList.add(t.mark); }
  });
  HL.addEventListener('dragleave', e => { if (!HL.contains(e.relatedTarget)) unmark(null); });
  HL.addEventListener('drop', async e => {
    const t = target(e), d = C.drag; end(); if (!t) { renderHist(); return; }
    e.preventDefault();
    if (d.kind === 'chat') return moveChat(d.c, t.fid);
    const rest = C.folders.filter(f => f.id !== d.id), pos = rest.findIndex(f => f.id === t.fold) + (t.before ? 0 : 1);
    C.folders = [...rest.slice(0, pos), folderById(d.id), ...rest.slice(pos)]; renderHist();
    try { await api(`/api/folders/${d.id}`, { method: 'PATCH', body: { sort: pos } }); } catch (err) { toastErr("Couldn't move the folder", err); }
    loadChatList();
  });
  HL.addEventListener('dragend', () => { if (C.drag) { end(); renderHist(); } });
}

/* warmUp asks the server to start loading a sleeping on-request model as
   soon as it's picked or its chat opened (once per 10 s per model from this
   browser). The server loads it only if that unloads nothing busy or
   recently used; otherwise the message loads it as before. */
const warmAt = {};
function warmUp(name) {
  const x = byName(name);
  if (!x || !sleeping(x) || x.load_phase || !odOn()) return;
  const now = Date.now();
  if (warmAt[name] && now - warmAt[name] < 10000) return;
  warmAt[name] = now;
  api(`/api/instances/${encodeURIComponent(name)}/warm`, { method: 'POST' }).then(r => { if (r && (r.status === 'warming' || r.status === 'running')) refresh(); }).catch(() => {});
}
function setInstance(name) {
  pref('aihub-last-inst', name);
  warmUp(name);
  if (C.detail) { C.detail.chat.instance = name; patchChat(C.cur, { instance: name }); } else C.draft.instance = name;
  C.warn = null; renderHead(); renderAtt(); if (!curMsgs().length) renderThread(true);
  propsOf(name).then(() => { renderHead(); renderAtt(); if (!curMsgs().length) renderThread(true); });
}
$('#model-btn').addEventListener('click', async e => {
  const p = $('#picker'); if (p.classList.contains('open')) { p.classList.remove('open'); return; }
  const r = e.currentTarget.getBoundingClientRect(), cur = curInstance();
  const row = x => {
    const pm = parseModel(x.model), on = x.state === 'running', zz = !on && canUse(x), pr = cachedProps(x.name), m = S.metrics[x.name];
    const ck = pr && pr.check;
    const caps = [isReader(x) ? 'image reader' : '', enhances(x) ? 'prompt enhancer' : '', isImageGen(x) ? ({ none: 'makes images', yes: 'makes and edits images', only: 'edits images' })[editsWith(x.name)] : '', pr && pr.vision ? 'reads images' : '', pr && pr.thinking ? 'thinks' : '', ck ? (usesTools(ck) ? 'uses tools' : "can't use tools") : ''].filter(Boolean).join(', ');
    const mark = zz && sleeping(x) ? `<span class="zzz" title="Asleep">${icon('moon', 'i')}</span>` : `<span class="dot" style="background:${stateOf(x.state)[1]}"></span>`;
    const side = on && !admin() ? '' : on ? `<span class="side">${m && m.predicted_tokens_sec ? Math.round(m.predicted_tokens_sec) + ' t/s<br>' : ''}${pr && pr.n_ctx ? kctx(pr.n_ctx) + ' ctx' : ''}</span>`
      : zz ? `<span class="side">${sleeping(x) && !x.load_phase ? `loads when you send${x.load_sec ? `<br>about ${esc(fmtSpan(x.load_sec))}` : ''}` : x.warming ? 'warming up…' : 'loading…'}</span>`
      : `<span class="side"><span class="btn btn-sm" data-pstart="${esc(x.name)}" role="button" tabindex="0">Start</span></span>`;
    return `<button class="pick${on || zz ? '' : ' off'}" role="option" aria-checked="${x.name === cur}" data-pick="${esc(x.name)}">${mark}<b>${esc(x.label || x.name)}</b>${side}<small>${admin() ? `${x.label ? esc(x.name) + ' · ' : ''}${esc(pm.name)} ${esc(pm.quant)}${caps ? ', ' + caps : ''}` : caps ? caps[0].toUpperCase() + caps.slice(1) : 'Chat'}</small></button>`;
  };
  const crow = m => {
    const caps = [m.vision ? 'reads images' : '', m.reasoning ? 'thinks' : '', m.tools ? 'tools' : ''].filter(Boolean).join(', ');
    return `<button class="pick" role="option" aria-checked="${CLOUD + m.id === cur}" data-pick="${esc(CLOUD + m.id)}">${icon('cloud', 'i cloud-ic')}<b>${esc(m.name)}</b><span class="side">${kctx(m.context)} ctx</span><small>${esc(caps || 'Tokenetic AI Cloud')}</small></button>`;
  };
  const draw = () => {
    const ins = S.instances.filter(x => !noChat(x)), run = ins.filter(x => x.state === 'running'), wake = ins.filter(x => x.state !== 'running' && canUse(x)), rest = admin() ? ins.filter(x => !canUse(x)) : [];
    const cl = cloudModels(), cloudHtml = cl.length ? `<div class="grp">Cloud</div>${cl.map(crow).join('')}` : '';
    if (cl.length && (!ins.length || (!admin() && !run.length && !wake.length))) { p.innerHTML = cloudHtml; return; }
    p.innerHTML = (!admin() && !run.length && !wake.length ? '<div class="hint" style="padding:10px">No model is running. Ask an admin to start one.</div>'
      : ins.length ? `<div class="grp">Running</div>${run.map(row).join('') || '<div class="hint" style="padding:6px 10px">Nothing is running</div>'}${wake.length ? `<div class="grp">Load on request</div>${wake.map(row).join('')}` : ''}${rest.length ? `<div class="grp">Not running</div>${rest.map(row).join('')}` : ''}`
      : '<div class="hint" style="padding:10px">No instances yet. Add one on the Instances page.</div>') + cloudHtml;
  };
  draw(); p.classList.add('open'); p.style.left = Math.max(8, Math.min(r.left, innerWidth - p.offsetWidth - 8)) + 'px'; p.style.top = (r.bottom + 6) + 'px';
  await Promise.all(S.instances.filter(x => x.state === 'running').map(x => propsOf(x.name)));
  if (p.classList.contains('open')) draw();
});
$('#picker').addEventListener('click', e => {
  const st = e.target.closest('[data-pstart]'); if (st && admin()) { e.stopPropagation(); act(st.dataset.pstart, 'start'); setInstance(st.dataset.pstart); $('#picker').classList.remove('open'); return; }
  const b = e.target.closest('[data-pick]'); if (!b || b.classList.contains('off')) return;
  setInstance(b.dataset.pick); $('#picker').classList.remove('open');
});
document.addEventListener('pointerdown', e => { if (!e.target.closest('#picker') && !e.target.closest('#model-btn')) $('#picker').classList.remove('open'); });
document.addEventListener('keydown', e => { if (e.key === 'Escape') $('#picker').classList.remove('open'); });

const wide = () => matchMedia('(min-width: 1100px)').matches;
function applyPanels() {
  const sh = $('#chat-shell'), histOpen = pref('aihub-hist') !== 'closed', parOpen = pref('aihub-params') === 'open';
  sh.classList.toggle('hist-closed', !histOpen); sh.classList.toggle('params-open', parOpen);
  $('#hist-toggle').setAttribute('aria-pressed', wide() ? histOpen : sh.classList.contains('hist-m'));
  $('#params-toggle').setAttribute('aria-pressed', wide() ? parOpen : sh.classList.contains('params-m'));
  const src = !wide() && sh.classList.contains('hist-m');
  if (C.pid && C.inited) compWarn();
  $$('#proj-bar [data-ptab]').forEach(b => b.setAttribute('aria-pressed', (b.dataset.ptab === 'sources') === src));
}
function openHist(force) { const sh = $('#chat-shell'); if (wide()) { if (force) { pref('aihub-hist', 'open'); applyPanels(); } return; } sh.classList.toggle('hist-m', !!force); sh.classList.remove('params-m'); applyPanels(); }
$('#hist-toggle').addEventListener('click', () => { if (wide()) { pref('aihub-hist', pref('aihub-hist') === 'closed' ? 'open' : 'closed'); applyPanels(); } else openHist(!$('#chat-shell').classList.contains('hist-m')); });
$('#params-toggle').addEventListener('click', () => { const sh = $('#chat-shell'); if (wide()) pref('aihub-params', pref('aihub-params') === 'open' ? 'closed' : 'open'); else { sh.classList.toggle('params-m'); sh.classList.remove('hist-m'); } applyPanels(); loadChatGen(); });
$('#params-close').addEventListener('click', () => { if (wide()) pref('aihub-params', 'closed'); $('#chat-shell').classList.remove('params-m'); applyPanels(); });
$('#chat-scrim').addEventListener('click', () => { $('#chat-shell').classList.remove('hist-m', 'params-m'); applyPanels(); });
window.addEventListener('resize', debounce(applyPanels, 100));

/* setParam changes the composer's own settings (thinking, image size) at once; Chat settings go through editParam and Apply. */
let paramsDirty = false;
const saveParamsNow = async () => { if (paramsDirty && C.detail) { paramsDirty = false; await patchChat(C.cur, { params: C.detail.chat.params }); } };
const saveParams = debounce(saveParamsNow, 500);
function setParam(k, v) {
  if (C.detail) { C.detail.chat.params = { ...(C.detail.chat.params || {}), [k]: v }; paramsDirty = true; saveParams(); } else C.draft.params[k] = v;
}
const unset = v => v == null || v === '' || (typeof v === 'object' && !Array.isArray(v) && !Object.keys(v).length);
function editParam(k, v) {
  const a = appliedParams()[k];
  if (unset(v) ? unset(a) : JSON.stringify(a) === JSON.stringify(v)) delete C.edit[k]; else C.edit[k] = unset(v) ? null : v;
  renderEditState();
}
async function applyEdits() {
  if (!editsPending()) return;
  const p = panelParams(), btn = $('#p-apply'); btn.disabled = true;
  if (C.detail) {
    paramsDirty = false;
    if (!await patchChat(C.cur, { params: p })) { renderEditState(); return; }
  } else C.draft.params = p;
  C.edit = {}; loraSig = '';
  renderParams(); renderHead();
  toast(curMsgs().length ? 'Applied: the next reply uses these settings' : 'Applied to this chat');
}
function discardEdits() { C.edit = {}; loraSig = ''; renderParams(); }
for (const [id, k, , d] of SAMPLING) {
  const el = $('#' + id), r = $('#' + id + '-r');
  if (r) r.addEventListener('input', () => { editParam(k, +r.value); el.value = fmtNum(r.value, d); r.closest('.slider-field').classList.remove('inherit'); });
  el.addEventListener('input', () => { const v = el.value.trim(), n = d ? parseFloat(v) : parseInt(v, 10); if (v === '') editParam(k, null); else if (!isNaN(n)) editParam(k, n); });
  el.addEventListener('change', () => renderParams());
}
for (const k of ['max', 'seed']) {
  const el = $('#p-' + k);
  el.addEventListener('input', () => { const v = el.value.trim(), n = parseInt(v, 10); if (v === '') editParam(k, null); else if (!isNaN(n) && n >= 0) editParam(k, n); });
  el.addEventListener('change', () => renderParams());
}
$('#p-sys').addEventListener('input', e => editParam('sys', e.target.value.trim() ? e.target.value : null));
$('#p-gsys-on').addEventListener('change', e => { editParam('sys_general', e.target.checked ? null : false); renderParams(); });
$('#p-reset').addEventListener('click', () => { for (const k of [...SAMPLING.map(x => x[1]), 'max', 'seed']) editParam(k, null); renderParams(); });
$('#p-discard').addEventListener('click', discardEdits);
$('#p-apply').addEventListener('click', applyEdits);
$('#p-gen-link').addEventListener('click', e => { e.preventDefault(); if (!admin()) return; go('config'); setTimeout(() => $('#s-chat').scrollIntoView({ behavior: 'smooth', block: 'start' }), 60); });
$('#think-toggle').addEventListener('click', () => { setParam('think', curParams().think === false); renderHead(); });
$('#img-size').addEventListener('change', e => { setParam('size', e.target.value); if (!curMsgs().length) renderThread(true); });
/* editImage attaches a made image to the next message, so it can be changed. */
async function editImage(a) {
  if (!a) return;
  try {
    const r = await fetch(`/api/attachments/${a.id}`); if (!r.ok) throw new Error(`the image answered ${r.status}`);
    const b = await r.blob();
    if (editsWith(curInstance()) === 'none' || !isImageGen(byName(curInstance()))) {
      const ed = imageModels().find(m => m.edit !== 'none' && (byName(m.instance) || {}).state === 'running');
      if (ed) { setInstance(ed.instance); toast(`Editing with ${ed.instance}`); }
    }
    addFiles([new File([b], a.name, { type: a.mime || b.type })]);
  } catch (e) { toastErr("Couldn't attach the image", e); }
}

function fixDraftInstance() {
  if (!C.draft || C.detail || curMsgs().length) return;
  const x = byName(C.draft.instance);
  if (!x || noChat(x) || (!canUse(x) && (!admin() || S.instances.some(y => canUse(y) && !noChat(y))))) C.draft.instance = defaultInstance();
}
function onChatPage() {
  applyPanels(); fixDraftInstance(); applyProjectMode();
  if (!C.inited) { C.inited = true; loadChatList(); loadChatGen(); openChat(pref(curKey()), { keepPanels: true }); return; }
  renderHead(); renderThread(true); loadChatList();
}
let lastInstSig = '';
function chatOnInstances() {
  const sig = S.instances.map(x => x.name + x.state + (x.usable ? '+' : '')).join();
  if (!C.inited) return;
  const before = C.draft && C.draft.instance; fixDraftInstance(); if (C.draft && before !== C.draft.instance) { lastInstSig = ''; }
  renderHead();
  if (sig !== lastInstSig) { lastInstSig = sig; propsOf(curInstance()).then(() => { renderHead(); renderAtt(); }); if (!curMsgs().length) renderThread(true); }
}
setInterval(() => { if (!document.hidden && S.page === 'chat' && C.list.some(c => c.streaming)) loadChatList(); }, 4000);

/* ===== chat: prompt enhancing ===== */
/* Enhance sends an image model's short prompt to prompt-enhancer and puts the
   detailed description in the composer (with the browser's own undo), to read
   and edit before sending. Attached images make it an edit instruction. */
const EN = { busy: null, before: null, after: null };
function renderEnhance() {
  const b = $('#enhance-btn'), x = byName(curInstance()), pe = enhancerInfo();
  b.hidden = !pe || !isImageGen(x); if (b.hidden) return;
  const undo = !EN.busy && EN.after !== null && $('#chat-input').value === EN.after;
  b.classList.toggle('busy', !!EN.busy); b.classList.toggle('undo', undo);
  $('#composer').classList.toggle('enhancing', !!EN.busy);
  $('#enhance-text').textContent = EN.busy ? 'Enhancing' : undo ? 'Undo' : 'Enhance';
  b.querySelector('use').setAttribute('href', undo ? '#i-undo' : '#i-sparkle');
  const label = EN.busy ? `${pe.instance} is writing a detailed prompt. Press to cancel.` : undo ? 'Put back the prompt you wrote'
    : `Enhance: ${pe.instance} turns a short prompt into a detailed description, which you can edit before sending`;
  b.title = label; b.setAttribute('aria-label', label);
}
function setComposerText(text) {
  const ta = $('#chat-input'); ta.focus(); ta.select();
  let ok = false; try { ok = document.execCommand('insertText', false, text); } catch (_) {}
  if (!ok || ta.value !== text) { ta.value = text; ta.dispatchEvent(new Event('input')); }
  ta.setSelectionRange(ta.value.length, ta.value.length);
}
async function enhancePrompt() {
  if (EN.busy) { EN.busy.abort(); return; }
  const ta = $('#chat-input'), pe = enhancerInfo();
  if (!pe) return;
  if (EN.after !== null && ta.value === EN.after) { const before = EN.before; EN.before = EN.after = null; setComposerText(before); renderEnhance(); return; }
  const prompt = ta.value.trim();
  if (!prompt) { toast('Write a short prompt first, like "a lake at dawn". Enhance adds the details.'); ta.focus(); return; }
  const name = curInstance(), key = C.cur || 'new', gi = imageInfo(name) || {}, ac = new AbortController();
  EN.busy = ac; ta.readOnly = true; renderEnhance();
  try {
    const imgs = gi.edit === 'none' ? [] : C.att.filter(a => a.kind === 'image');
    const images = await Promise.all(imgs.map(async a => ({ mime: a.mime, data: await fileToBase64(a.file) })));
    let r = null, j = {};
    try {
      r = await fetch('/api/enhance', { method: 'POST', signal: ac.signal, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ prompt, model: name, size: curParams().size || '1024x1024', images }) });
      j = await r.json().catch(() => ({}));
    } catch (e) { if (e.name === 'AbortError') return; }
    if (!r || !r.ok || !j.text) { toast(`Couldn't enhance the prompt: ${(j.error || (r ? `AI Hub answered ${r.status}` : "it didn't reach AI Hub")).replace(/\.$/, '')}.`, true); return; }
    if ((C.cur || 'new') !== key || curInstance() !== name) return;
    EN.busy = null; ta.readOnly = false; EN.before = ta.value; EN.after = j.text;
    setComposerText(j.text);
    if (j.truncated) toast('The enhanced prompt stopped at the length limit. Check its end before sending.', true);
  } finally { if (EN.busy === ac) EN.busy = null; ta.readOnly = false; renderEnhance(); }
}
$('#enhance-btn').addEventListener('click', enhancePrompt);

/* ===== chat: live GPU strip ===== */
function chatGpus() { const x = byName(curInstance()); return new Set(x ? x.gpu_ids || [] : []); }
function renderGpuStrip() {
  const el = $('#gstrip'), gs = admin() ? S.gpus || [] : []; // a user's page is only the chat
  el.hidden = !gs.length;
  if (!gs.length) { $('#gpu-pop').classList.remove('open'); return; }
  const mine = chatGpus(), sig = gs.map(g => g.index).join();
  if (el.dataset.sig !== sig) {
    el.dataset.sig = sig;
    el.innerHTML = gs.map(g => `<span class="gm"><span class="gm-top"><b class="gm-i">${g.index}</b><span class="gm-load"></span><span class="gm-temp"></span></span><span class="gm-bar"><i></i></span></span>`).join('');
  }
  gs.forEach((g, k) => {
    const c = el.children[k], u = Math.min(100, Math.round(g.util_pct || 0)), t = Math.round(g.temp_c || 0), te = c.querySelector('.gm-temp');
    c.classList.toggle('mine', mine.has(g.index)); c.classList.toggle('nt', !t);
    c.querySelector('.gm-load').textContent = u + '%';
    te.textContent = t ? t + '°' : ''; te.className = 'gm-temp ' + tempCls(t);
    c.querySelector('.gm-bar i').style.width = u + '%';
  });
  el.setAttribute('aria-label', gs.map(g => `GPU ${g.index}: ${Math.round(g.util_pct || 0)}% load${g.temp_c ? `, ${Math.round(g.temp_c)}°C` : ''}`).join('; ') + '. Show GPU details');
  if ($('#gpu-pop').classList.contains('open')) renderGpuPop();
}
/* renderGpuPop lays the cards side by side: load, temperature, power and the
   models on each. Tiles are rebuilt only when the cards or their models
   change, so the 2-second updates animate the bars instead of redrawing. */
function renderGpuPop() {
  const p = $('#gpu-pop'), gs = S.gpus || [], mine = chatGpus(), cur = curInstance(), ten = gs.map(onGpu);
  const sig = cur + '|' + gs.map((g, k) => `${g.index}${mine.has(g.index) ? '*' : ''}${g.vram ? 'v' : ''}:${ten[k].map(x => x.name + '/' + x.state).join(',')}`).join(';');
  if (p.dataset.sig !== sig) {
    p.dataset.sig = sig;
    p.innerHTML = `<div class="gp-list" style="--n:${gs.length}">${gs.map((g, k) => `<div class="gp${mine.has(g.index) ? ' mine' : ''}" role="group" aria-label="GPU ${g.index}">
      <div class="gp-top"><b class="gp-i">${g.index}</b><span class="gp-load"></span></div>
      <span class="gm-bar"><i></i></span>
      <div class="gp-vram"></div>
      <div class="gp-meta"><span class="gp-t">${icon('temp')}<span></span></span><span class="gp-w">${icon('zap')}<span></span></span></div>
      <div class="gp-ten">${ten[k].length ? ten[k].map(x => { const sl = g.vram ? slotOn(g.index, x.name) : -1, st = x.state === 'running' ? '' : stateOf(x.state)[0].toLowerCase();
        return `<button class="gp-m${x.name === cur ? ' cur' : ''}" data-goto-inst title="${esc(x.name)}: ${esc(stateOf(x.state)[0])}">${g.vram ? `<i class="sw${sl < 0 ? ' more' : ''}"${sl >= 0 ? ` style="--c:${VIZ[sl]}"` : ''}></i>` : `<span class="dot" style="background:${stateOf(x.state)[1]}"></span>`}<span>${esc(x.name)}</span>${st ? `<span class="t-st">${esc(st)}</span>` : ''}</button>`; }).join('') : '<span class="idle">Idle</span>'}</div>
    </div>`).join('')}</div>`;
  }
  const tiles = p.querySelectorAll('.gp');
  gs.forEach((g, k) => {
    const c = tiles[k], u = Math.min(100, Math.round(g.util_pct || 0)), t = Math.round(g.temp_c || 0), w = Math.round(g.power_w || 0);
    const te = c.querySelector('.gp-t'), pw = c.querySelector('.gp-w');
    c.querySelector('.gp-load').textContent = u + '%';
    c.querySelector('.gm-bar i').style.width = u + '%';
    te.hidden = !t; te.className = 'gp-t ' + tempCls(t); te.lastChild.textContent = t + '°C';
    pw.hidden = !w; pw.lastChild.textContent = w + ' W';
    c.querySelector('.gp-meta').hidden = !t && !w;
    const gv = c.querySelector('.gp-vram'), vh = g.vram ? `${vbarHtml(g, true)}<span>${(g.mem_used_mb / GB).toFixed(1)} / ${(g.mem_total_mb / GB).toFixed(0)} GB</span>` : '';
    gv.hidden = !vh; if (gv.innerHTML !== vh) gv.innerHTML = vh;
  });
}
function placeGpuPop() {
  const p = $('#gpu-pop'), r = $('#gstrip').getBoundingClientRect();
  p.style.top = (r.bottom + 8) + 'px';
  p.style.left = Math.max(8, Math.min(r.left + r.width / 2 - p.offsetWidth / 2, innerWidth - p.offsetWidth - 8)) + 'px';
}
$('#gstrip').addEventListener('click', () => {
  const p = $('#gpu-pop'); if (p.classList.contains('open')) { p.classList.remove('open'); return; }
  renderGpuPop(); p.classList.add('open'); placeGpuPop();
});
$('#gpu-pop').addEventListener('click', e => { if (e.target.closest('[data-goto-inst]') && admin()) { $('#gpu-pop').classList.remove('open'); go('instances'); } });
document.addEventListener('pointerdown', e => { if (!e.target.closest('#gpu-pop') && !e.target.closest('#gstrip')) $('#gpu-pop').classList.remove('open'); });
window.addEventListener('resize', () => { if ($('#gpu-pop').classList.contains('open')) placeGpuPop(); });
// While a model works, poll GPUs faster than the 5 s refresh so the strip
// follows prompt processing and generation; the server caches stats for 1.5 s.
let gpuInFlight = false;
const gpuActive = () => C.streamMsg || $('#gpu-pop').classList.contains('open') || S.gpus.some(g => g.util_pct >= 5)
  || S.instances.some(x => (S.metrics[x.name] || {}).requests_processing > 0);
setInterval(async () => {
  if (gpuInFlight || refreshing || document.hidden || S.page !== 'chat' || !admin() || !S.gpus.length || !gpuActive()) return;
  gpuInFlight = true;
  try { const gp = await api('/api/gpus'); S.gpus = gp.gpus || []; S.gpuBackend = gp.backend || ''; S.gpuErr = gp.error || ''; renderGpuStrip(); }
  catch (_) {} finally { gpuInFlight = false; }
}, 2000);

/* ===== docs: projects of documents to chat with =====
   The Docs page lists the account's projects. A project opens on the chat
   page: the history panel becomes the project's (its chats, its sources and
   the upload), new chats belong to it, and each reply lists the sources it
   was given. On narrow screens the panel is the Sources tab. */
const DOCS = { list: null, cur: null, pending: [], files: new Map(), retried: new Set(), poll: 0, idxPoll: 0, upId: 0, allChats: false, sumOpen: new Set(), sugg: [] };
const docsOn = () => !!(S.status && S.status.docs);
const docsLim = () => (S.status && S.status.docs) || { max_doc_bytes: 32 << 20, max_text_bytes: 2 << 20, max_sources: 2000, max_project_bytes: 2 << 30, max_user_bytes: 10 << 30 };
const inProject = c => !!c.project_id && docsOn();
const projById = id => (DOCS.cur && DOCS.cur.project.id === id ? DOCS.cur.project : null) || (DOCS.list || []).find(p => p.id === id) || null;
const fmtB = b => b >= 1 << 30 ? (b / (1 << 30)).toFixed(1).replace(/\.0$/, '') + ' GB' : fmtBytes(b);
const DOC_STARTERS = [
  ['Summarize the sources', 'The main points of each document', 'Summarize the main points of each source in a short paragraph, and cite it.'],
  ['Key facts and figures', 'Numbers, dates and names worth knowing', 'List the key facts, figures, dates and names in the sources, and cite each one.'],
  ['Compare the documents', 'Where they agree and where they differ', 'Compare the sources: where do they agree, and where do they differ?'],
  ['What can I ask?', 'Questions these documents answer', 'Suggest five questions these sources can answer well.'],
];
function applyDocsNav() {
  $$('.docs-only').forEach(el => el.hidden = !docsOn());
  if (!docsOn() && C.pid && S.page === 'chat') go('chat');
}

async function loadProjects() {
  if (!docsOn()) return;
  if (S.page === 'docs') loadDocsIndex();
  try { DOCS.list = await api('/api/projects'); } catch (e) { if (S.page === 'docs' && !DOCS.list) toastErr("Couldn't load the projects", e); return; }
  if (S.page === 'docs') renderProjects();
  renderHist();
}
/* The search index, for admins: its size and queue, the Docs models
   (embedder, reranker) and how far embedding is, and Rebuild. */
const DOC_MODEL_STATE = { running: 'ready', starting: 'loading', restarting: 'loading', unhealthy: 'not answering', crashed: 'crashed', stopped: 'stopped' };
function docModelHtml(m) {
  const dl = m.state === 'downloading', st = dl ? (m.download && !m.download.queued ? `downloading, ${fmtSize(m.download.done_mb)} of ${fmtSize(m.download.total_mb)}` : 'waiting to download') : DOC_MODEL_STATE[m.state] || m.state;
  const tip = `${m.ref}, on GPU ${m.gpu}, about ${(m.vram_mb / 1024).toFixed(1)} GB of VRAM (an estimate)${m.error ? `. ${m.error}` : ''}`;
  return `<span class="di-model dm-${esc(m.state)}" title="${esc(tip)}"><i class="dm-dot" aria-hidden="true"></i><span>${m.kind === 'embed' ? 'Embedder' : 'Reranker'} <b>${esc(m.preset)}</b>: ${esc(st)}</span></span>`;
}
async function loadDocsIndex() {
  const el = $('#docs-index'); clearTimeout(DOCS.idxPoll);
  if (!admin() || !docsSearch()) { el.hidden = true; return; }
  let st;
  try { st = await api('/api/docs/index'); } catch (_) { el.hidden = true; return; }
  const models = st.models || [], emb = models.find(m => m.kind === 'embed');
  const settling = models.some(m => m.state !== 'running' && m.state !== 'crashed' && m.state !== 'stopped');
  const renewing = st.renewing || 0;
  const busy = st.queued > 0 || (!!emb && st.waiting + renewing > 0 && emb.state !== 'stopped' && emb.state !== 'crashed') || settling, bits = [`${st.chunks.toLocaleString()} ${st.chunks === 1 ? 'passage' : 'passages'} from ${plural(st.sources, 'source')}`, fmtB(st.bytes)];
  if (st.queued) bits.push(`${st.queued} waiting`); if (st.errors) bits.push(`${st.errors} failed`);
  let vec = 'Keyword search only: no embedder is set (Settings, Add-ons, Documents)';
  if (emb) {
    const total = st.embedded + st.waiting;
    vec = st.reembed ? `Embedding again for the new embedder: ${Math.max(0, st.reembed - st.waiting).toLocaleString()} of ${st.reembed.toLocaleString()} passages`
      : st.waiting ? `${st.embedded.toLocaleString()} of ${total.toLocaleString()} passages embedded` : 'Every passage embedded';
    if (st.skipped) vec += ` (${st.skipped.toLocaleString()} too long to embed, found by keywords only)`;
    if (renewing) vec += `; ${renewing.toLocaleString()} being embedded again with their sources' summaries (search uses the old vectors until a source is done)`;
    if ((st.waiting || renewing) && st.embed_wait) vec += `; waiting: ${st.embed_wait}`;
  }
  el.innerHTML = `<div class="di-row">${icon('search')}<span>Search index: ${esc(bits.join(' · '))}</span>${busy ? '<span class="tool-spin" aria-hidden="true"></span>' : ''}<button type="button" class="btn btn-sm btn-ghost" id="docs-reindex" title="Delete the index and index every project's sources again">Rebuild index</button></div>
    <div class="di-row di-models">${models.map(docModelHtml).join('')}<span class="di-vec">${esc(vec)}</span></div>`;
  el.hidden = false;
  DOCS.embedder = !!emb;
  if (busy && S.page === 'docs') DOCS.idxPoll = setTimeout(loadDocsIndex, 2000);
}
$('#docs-index').addEventListener('click', async e => {
  if (!e.target.closest('#docs-reindex')) return;
  if (!await confirmDlg('Rebuild the search index?', `Every project's sources are indexed again from their text, in the background${DOCS.embedder ? ', and every passage is embedded again' : ''}. Until a source is done, searches in its project don't find it.`, 'Rebuild')) return;
  try { const r = await api('/api/docs/index/rebuild', { method: 'POST' }); toast(`Indexing ${plural(r.queued, 'source')} again`); } catch (er) { toastErr("Couldn't rebuild the index", er); }
  loadDocsIndex();
});
function renderProjects() {
  const list = DOCS.list || [], used = list.reduce((a, p) => a + p.bytes, 0), L = docsLim();
  $('#docs-sub').textContent = list.length ? `${plural(list.length, 'project')}, ${fmtB(used)} of your ${fmtB(L.max_user_bytes)}` : 'Projects of documents to chat with';
  $('#new-project').hidden = !list.length;
  $('#proj-grid').innerHTML = list.length ? list.map(p => `<button class="proj-card" data-proj="${esc(p.id)}">
      <span class="pc-top"><span class="pc-icon">${icon('files', 'i')}</span><span class="pc-name">${esc(p.name)}</span></span>
      <span class="pc-meta">${[plural(p.sources, 'source') + (p.sources && p.checked < p.sources ? ` (${p.checked} checked)` : ''), plural(p.chats, 'chat'), p.sources ? fmtB(p.bytes) : ''].filter(Boolean).join(' · ')}</span>
      ${p.instructions ? `<span class="pc-instr">${esc(p.instructions)}</span>` : ''}
      <span class="pc-time">Changed ${esc(agoText(p.updated_at))}</span>
    </button>`).join('')
    : `<div class="docs-empty"><span class="de-icon">${icon('files', 'i')}</span><h2>Chat with your documents</h2>
        <p>Make a project, add the documents you work with, then ask about them in its chats. Answers come from those documents and say which ones they were given.</p>
        <button class="btn btn-primary" data-newproj>${icon('plus')}New project</button></div>`;
}
$('#proj-grid').addEventListener('click', e => {
  const c = e.target.closest('[data-proj]'); if (c) { go('docs/' + c.dataset.proj); return; }
  if (e.target.closest('[data-newproj]')) openProjDrawer(null);
});
$('#new-project').addEventListener('click', () => openProjDrawer(null));

/* adoptProject follows the open chat: a project's chat shows its project, any other chat the history. */
function adoptProject(pid) {
  if ((pid || null) === C.pid) return;
  C.pid = pid || null;
  const where = C.pid ? 'docs/' + C.pid : 'chat';
  pref('aihub-page', where); if (location.hash !== '#' + where) history.replaceState(null, '', '#' + where);
  navCurrent(C.pid ? 'docs' : 'chat');
  applyProjectMode();
}
function applyProjectMode() {
  const on = !!C.pid, sh = $('#chat-shell');
  sh.classList.toggle('proj', on); $('#proj-panel').hidden = !on; $('#proj-bar').hidden = !on;
  $('#hist').setAttribute('aria-label', on ? 'Project' : 'Chat history');
  $('#hist-toggle').setAttribute('aria-label', on ? 'Show the project' : 'Show chat history'); $('#hist-toggle').title = on ? 'Project' : 'Chat history';
  if (!on) { clearTimeout(DOCS.poll); return; }
  if (DOCS.cur && DOCS.cur.project.id !== C.pid) DOCS.cur = null;
  if (!DOCS.cur) { DOCS.allChats = false; renderProject(); loadProject(); }
}
async function loadProject(quiet) {
  const pid = C.pid; if (!pid) return;
  let d;
  try { d = await api(`/api/projects/${pid}`); } catch (e) {
    if (C.pid !== pid) return;
    if (e.status === 404) { pref('aihub-pchat-' + pid, null); toast("That project doesn't exist anymore", true); go('docs'); return; }
    if (!quiet) toastErr("Couldn't load the project", e);
    return;
  }
  if (C.pid !== pid) return;
  DOCS.cur = d; renderProject(); schedulePoll();
  if (!curMsgs().length) renderThread(true); else compWarn();
}

/* The project's panel: chats, then sources. */
function renderProject() {
  const d = DOCS.cur, p = d && d.project;
  $('#pp-name').textContent = p ? p.name : ''; $('#pb-name').textContent = p ? p.name : '';
  if (!d) { $('#pp-sub').textContent = ''; $('#pp-chats').innerHTML = ''; $('#pp-src').innerHTML = ''; $('#pp-fit').hidden = true; return; }
  const docs = d.docs, bytes = docs.reduce((a, x) => a + x.size, 0);
  $('#pp-sub').textContent = [plural(docs.length, 'source'), bytes ? fmtB(bytes) : '', p.instructions ? 'with instructions' : ''].filter(Boolean).join(' · ');
  const ae = document.activeElement, editing = C.inlineEdit && ae && ae.closest && ae.closest('#proj-panel');
  if (!editing) {
    const chats = d.chats, shown = DOCS.allChats ? chats : chats.slice(0, 5);
    const draft = !C.cur ? `<div class="hist-item on"><button class="open" data-pdraft="1"><span class="t"><span class="tt">New chat</span></span></button></div>` : '';
    $('#pp-chats').innerHTML = draft + shown.map(projChatRow).join('') + (chats.length > shown.length ? `<button class="pp-more-chats" data-allchats>Show ${chats.length - shown.length} more</button>` : '')
      || '<div class="pp-empty">No chats yet: ask a question to start one.</div>';
    $('#pp-src').innerHTML = DOCS.pending.filter(e => e.pid === C.pid).map(pendingRow).join('') + docs.map(docRow).join('');
  }
  $('#pp-src-n').textContent = docs.length ? String(docs.length) : '';
  const all = $('#pp-all'); $('#pp-all-l').hidden = docs.length < 2;
  all.checked = docs.length > 0 && docs.every(x => x.checked); all.indeterminate = !all.checked && docs.some(x => x.checked);
  $('#pp-drop').classList.toggle('big', !docs.length && !DOCS.pending.some(e => e.pid === C.pid));
  renderFit(); renderCtx();
}
/* ctxBusy: the project describes its passages and some still wait. */
const ctxBusy = () => { const d = DOCS.cur; return !!(d && d.project.contexts && d.contexts && d.contexts.done < d.contexts.total); };
/* renderCtx says how far the passages' descriptions are (model names are config, escaped anyway). */
function renderCtx() {
  const d = DOCS.cur, x = d && d.contexts, el = $('#pp-ctx');
  const on = !!(d && d.project.contexts), show = !!x && on && x.total > 0;
  el.hidden = !show; if (!show) return;
  const by = (x.models || []).length ? ` · written by ${x.models.map(esc).join(', ')}` : '';
  const none = x.done - x.described, tip = none > 0 ? ` title="${esc(`${plural(none, 'passage')} got no usable description and ${none === 1 ? 'is' : 'are'} searched with ${none === 1 ? 'its' : 'their'} source's summary`)}"` : '';
  el.innerHTML = ctxBusy()
    ? `<span class="tool-spin" aria-hidden="true"></span><span${tip}>Describing passages for search: ${x.done.toLocaleString()} of ${x.total.toLocaleString()}${by}<small>Whenever a model is idle; a source is searched with its descriptions once all of its passages have one.</small></span>`
    : `${icon('check')}<span${tip}>Every passage described for search (${x.total.toLocaleString()})${by}</span>`;
}
function projChatRow(c) {
  return `<div class="hist-item${c.id === C.cur ? ' on' : ''}" data-id="${esc(c.id)}"><button class="open" data-popen="${esc(c.id)}" title="${esc(c.title)}"><span class="t">${c.streaming ? '<span class="gen-dot" title="Replying"></span>' : ''}<span class="tt">${esc(c.title)}</span><span class="ago">${esc(relTime(c.updated_at))}</span></span></button>
    <button class="icon-btn more" data-pmenu="${esc(c.id)}" aria-label="Actions for ${esc(c.title)}" aria-haspopup="menu">${icon('more', 'i')}</button></div>`;
}
const docKind = x => { const k = DocRead.label({ name: x.name, type: x.mime }); return { MD: 'Markdown', MARKDOWN: 'Markdown', TXT: 'Text', HTM: 'HTML' }[k] || k; };
function docMeta(x) {
  if (x.status === 'reading') return `<span class="ds-busy"><span class="tool-spin" aria-hidden="true"></span>${x.extract === 'tika' ? 'Reading with Tika' : 'Reading'}</span>`;
  if (x.status === 'error') return `<span class="ds-err">${icon('alert')}${esc(x.error || "Couldn't be read")}</span>`;
  if (x.status === 'scan') return `<span class="ds-warn">${icon('alert')}Scanned pages, no text to read</span>`;
  if (x.index === 'queued' || x.index === 'indexing') return `<span class="ds-busy"><span class="tool-spin" aria-hidden="true"></span>Indexing for search${x.index_pct ? ` ${x.index_pct}%` : ''}</span>`;
  if (x.index === 'error') return `<span class="ds-warn" title="${esc(x.index_error || '')}">${icon('alert')}Read, but not searchable: ${esc(x.index_error || 'indexing failed')}</span>`;
  return esc([docKind(x), x.pages ? plural(x.pages, 'page') : '', `about ${kfmt(x.tokens)} tokens`, x.scan_pages ? `${x.scan_pages} scanned` : '', x.truncated ? 'cut at 2 MB' : ''].filter(Boolean).join(' · '));
}
/* sumOn: the project shows its sources' summaries and suggested questions. */
const sumOn = () => !!(DOCS.cur && DOCS.cur.project.summaries !== false);
const docSummary = x => sumOn() && x.status === 'ready' && x.summary ? x.summary : '';
function docRow(x) {
  const ready = x.status === 'ready', sum = docSummary(x), open = !!sum && DOCS.sumOpen.has(x.id);
  return `<div class="ds-row${x.checked ? '' : ' off'} st-${esc(x.status)}${open ? ' sum-open' : ''}" data-doc="${esc(x.id)}">
    <input type="checkbox" class="ds-check" ${x.checked ? 'checked' : ''} aria-label="Use ${esc(x.name)} in answers" title="${x.checked ? 'Used in answers' : 'Left out of answers'}">
    <button class="ds-open" type="button" ${ready ? `data-docview="${esc(x.id)}"` : 'tabindex="-1"'} title="${esc(x.name)}${ready ? ': show the text' : ''}${sum ? '\n\n' + esc(sum) : ''}"><span class="ds-name">${esc(x.name)}</span><span class="ds-meta">${docMeta(x)}</span></button>
    ${sum ? `<button class="icon-btn ds-sumbtn" type="button" data-docsum="${esc(x.id)}" aria-expanded="${open}" aria-label="${open ? 'Hide' : 'Show'} the summary of ${esc(x.name)}" title="${open ? 'Hide' : 'Show'} the summary">${icon('chev', 'i')}</button>` : ''}
    <button class="icon-btn more" data-docmenu="${esc(x.id)}" aria-label="Actions for ${esc(x.name)}" aria-haspopup="menu">${icon('more', 'i')}</button>
    ${open ? `<p class="ds-sum">${esc(sum)}</p>` : ''}
  </div>`;
}
const pendingText = e => e.state === 'error' ? e.error : e.state === 'reading' ? 'Reading in the browser' : e.state === 'uploading' ? `Uploading ${e.pct || 0}%` : 'Waiting';
function pendingRow(e) {
  const err = e.state === 'error';
  return `<div class="ds-row pending${err ? ' st-error' : ''}" data-pend="${e.id}">
    <span class="ds-spin">${err ? icon('alert') : '<span class="tool-spin" aria-hidden="true"></span>'}</span>
    <span class="ds-open"><span class="ds-name">${esc(e.name)}</span><span class="ds-meta${err ? ' ds-err' : ''}">${esc(pendingText(e))}</span></span>
    ${err ? `<button class="icon-btn" data-dismiss="${e.id}" aria-label="Dismiss">${icon('x', 'i')}</button>` : ''}
  </div>`;
}
/* fitInfo estimates how many checked sources fit in half the current model's context, as replies count them. */
function fitInfo() {
  const d = DOCS.cur, p = cachedProps(curInstance()), n = p && p.n_ctx; if (!d || !n) return null;
  let left = Math.floor(n / 2), fit = 0, total = 0;
  for (const x of d.docs) { if (!x.checked || x.status !== 'ready') continue; total++; const t = x.tokens + 24; if (t <= left) { left -= t; fit++; } }
  return { fit, total, n };
}
const docsSearch = () => !!docsLim().search;
const fitText = f => docsSearch()
  ? `Too big to give whole to ${curInstance()} (about ${f.fit} of ${f.total} checked sources fit in its ${kctx(f.n)} context), so each message gets the passages of the checked sources that match it, and answers cite those.`
  : `Too big for ${curInstance()}: about ${f.fit} of ${f.total} checked sources fit in its ${kctx(f.n)} context, and answers use only those. Uncheck sources to choose which, or pick a model with a longer context.`;
function renderFit() {
  const f = fitInfo(), el = $('#pp-fit'), over = !!f && f.fit < f.total;
  el.hidden = !over; el.classList.toggle('search', over && docsSearch());
  if (over) el.innerHTML = `${icon(docsSearch() ? 'search' : 'alert')}<span>${esc(fitText(f))}</span>`;
}
/* suggestions are the checked sources' questions, one from each source in turn, at most six. */
function suggestions() {
  const d = DOCS.cur; if (!d || !sumOn()) return [];
  const lists = d.docs.filter(y => y.checked && y.status === 'ready' && (y.questions || []).length).map(y => y.questions), out = [];
  for (let i = 0; out.length < 6 && lists.some(l => i < l.length); i++) for (const l of lists) if (i < l.length && out.length < 6 && !out.includes(l[i])) out.push(l[i]);
  return out;
}
function projectWelcome(x) {
  const d = DOCS.cur, docs = d ? d.docs : [], use = docs.filter(y => y.checked && y.status === 'ready').length;
  const sub = !d ? '' : !docs.length ? 'Add documents to its sources, then ask about them.'
    : use ? `Answers come from ${use === docs.length ? (use === 1 ? 'its source' : `its ${use} sources`) : `${use} of its ${docs.length} sources, the checked ones`}, with ${esc(x.name)}${d.project.strict ? ', and only from them' : ''}.`
    : 'None of its sources is checked and read yet.';
  DOCS.sugg = use ? suggestions() : [];
  const sugg = DOCS.sugg.length ? `<div class="sugg"><div class="sugg-h">${icon('sparkle')}Questions the sources answer</div><div class="sugg-list">${DOCS.sugg.map((q, i) => `<button type="button" class="sugg-q" data-sugg="${i}">${esc(q)}</button>`).join('')}</div></div>` : '';
  return `<div class="welcome"><div><h2>${esc(d ? d.project.name : 'Project')}</h2><p>${sub}</p>${sleeping(x) ? `<p class="zz-note">${icon('moon')}${esc(x.name)} is asleep: it loads when you send${esc(aboutLoad(x))}.</p>` : ''}</div>
    ${sugg}${use ? `<div class="starters">${DOC_STARTERS.map(([a, b], i) => `<button class="starter" data-dstarter="${i}"><b>${a}</b><span>${b}</span></button>`).join('')}</div>` : ''}</div>`;
}
/* Citations. A reply's [n] is a source or passage it was given (stats.docs),
   a passage or part a docs tool returned, or a web result; citeMap knows
   which, citeChips turns the numbers in the rendered reply into chips, and
   a chip for a document opens the viewer at the passage. */
const citedNums = s => new Set([...String(s || '').matchAll(/\[(\d{1,3}(?:\s*[,;]\s*\d{1,3})*)\]/g)].flatMap(x => x[1].split(/[,;]/).map(n => +n.trim())));
const pageTxt = r => r.page ? (r.page_to > r.page ? `pp. ${r.page}–${r.page_to}` : `p. ${r.page}`) : '';
const docAttrs = (r, pid) => `data-docsrc="${esc(r.id)}" data-pid="${esc(pid)}"${r.end ? ` data-start="${+r.start || 0}" data-end="${+r.end}"` : ''}${r.page ? ` data-page="${+r.page}"` : ''}${r.page_to > r.page ? ` data-pageto="${+r.page_to}"` : ''}`;
/* toolDocs are the passages and parts the reply's docs tools returned, as sources rows show them. */
function toolDocs(v) {
  const out = [];
  for (const st of v.steps || []) for (const c of st.calls || []) for (const r of callResults(c)) if (r && r.doc && r.n != null) out.push({ n: +r.n, id: r.doc, name: r.title || 'Source', page: r.page, page_to: r.page_to, start: r.start, end: r.end, section: r.section, tool: true });
  return out;
}
function citeMap(v) {
  const m = new Map(), d = (v.stats || {}).docs;
  for (const r of (d && d.given) || []) m.set(+r.n, r);
  for (const r of toolDocs(v)) if (!m.has(r.n)) m.set(r.n, r);
  for (const st of v.steps || []) for (const c of st.calls || []) for (const r of callResults(c)) if (r && r.n != null && !r.doc && safeHref(r.url) && !m.has(+r.n)) m.set(+r.n, { url: safeHref(r.url), name: r.title || hostOf(r.url) });
  return m;
}
const CITE_SKIP = /^<(\/?)(a|code|pre|button|math|annotation|svg|kbd)\b/i;
function citeChip(n, r, page) {
  const pid = (C.detail && C.detail.chat.project_id) || '';
  if (r.url) return `<a class="cite" href="${esc(r.url)}" target="_blank" rel="noopener noreferrer" title="${esc(r.name)}">${n}</a>`;
  const at = page && !r.end ? { ...r, page } : r, pg = pageTxt(at);
  return `<button type="button" class="cite" ${docAttrs(at, pid)} title="${esc(r.name)}${pg ? ', ' + pg : ''}${r.section ? ' · ' + esc(r.section) : ''}">${n}</button>`;
}
/* citeChips replaces [n], [n, m] and [n, p. 3] in the text of rendered HTML (not in links or code) with chips. */
function citeChips(html, map) {
  if (!map.size) return html;
  let skip = 0;
  return html.split(/(<[^>]+>)/).map(part => {
    if (part.startsWith('<')) { const m = CITE_SKIP.exec(part); if (m) skip = Math.max(0, skip + (m[1] ? -1 : 1)); return part; }
    if (skip) return part;
    return part.replace(/\[(\d{1,3})\s*,\s*(?:p\.|pp\.|page|pages)\s*(\d{1,5})(?:\s*[-–]\s*\d{1,5})?\]|\[(\d{1,3}(?:\s*[,;]\s*\d{1,3})*)\]/g, (all, pn, pg, list) => {
      if (pn) { const r = map.get(+pn); return r ? `<span class="cites">${citeChip(+pn, r, +pg)}</span>` : all; }
      const nums = list.split(/[,;]/).map(x => +x.trim());
      if (!nums.some(n => map.has(n))) return all;
      return `<span class="cites">${nums.map(n => map.has(n) ? citeChip(n, map.get(n)) : `<span class="cite off">${n}</span>`).join('')}</span>`;
    });
  }).join('');
}
/* docsUsedHtml lists what a reply was given from its project, numbered as the model saw it, and the passages its tools found that it cites; the cited ones are marked. */
function docsUsedHtml(v) {
  if (v.status === 'streaming') return '';
  const d = (v.stats || {}).docs, cited = citedNums(v.content), found = toolDocs(v).filter(r => cited.has(r.n));
  if (!d && !found.length) return '';
  const pid = (C.detail && C.detail.chat.project_id) || '', given = (d && d.given) || [], passages = !!d && d.mode === 'retrieval';
  const notes = [];
  if (d && d.left) notes.push(`${plural(d.left, 'checked source')} didn't fit in the model's context and ${d.left === 1 ? 'was' : 'were'} left out`);
  if (d && d.reading) notes.push(`${d.reading} ${d.reading === 1 ? 'was' : 'were'} still being read`);
  if (d && d.indexing) notes.push(`${d.indexing} ${d.indexing === 1 ? 'was' : 'were'} still being indexed and not searched`);
  const weak = !!d && d.weak && given.length > 0, none = !!d && d.no_search;
  if (weak) notes.push(`the closest ${given.length === 1 ? 'passage was' : `${given.length} passages were`} given as weak matches`);
  if (d && d.dropped) notes.push(`the passages of ${plural(d.dropped, 'earlier message')} were left out to fit the model's context (their citations still open)`);
  const srcs = new Set(given.map(r => r.id)).size;
  const head = !d ? `Cited ${plural(found.length, 'passage')} its search found`
    : passages ? (none ? 'No new search: the message needed none' : weak ? 'No close match found' : given.length ? `Given ${plural(given.length, 'passage')} from ${plural(srcs, 'source')}` : 'No passage matched this message')
    : given.length ? `Given ${plural(given.length, 'source')}` : 'No sources were given';
  const chip = r => { const pg = pageTxt(r), on = cited.has(+r.n);
    return `<button type="button" class="src-chip doc${on ? ' cited' : ''}${r.tool ? ' found' : ''}${weak && !r.tool ? ' weak' : ''}" ${docAttrs(r, pid)} title="${esc(r.name)}${pg ? ', ' + pg : !r.end && r.pages ? `, ${plural(r.pages, 'page')}` : ''}${r.section ? ' · ' + esc(r.section) : ''}${r.tool ? ', found by search' : ''}${weak && !r.tool ? ', a weak match' : ''}${on ? ', cited' : ''}"><b>${r.n}</b><span>${esc(r.name)}</span>${pg ? `<small>${pg}</small>` : ''}</button>`; };
  /* A message that needed no search keeps the earlier passages' numbers: only those its reply cites are shown. */
  const shown = none ? given.filter(r => cited.has(+r.n)) : given;
  const all = [...shown, ...found.filter(r => !given.some(g => +g.n === r.n))];
  /* How the passages were found; a stage that couldn't run (in brackets) is worth a warning. What the query plan searched for is model output. */
  const qs = d && (d.queries || []).length ? ` for ${d.queries.map(q => `“${esc(q)}”`).join(', ')}` : '';
  const how = d && d.search && !none ? `<span class="du-how${d.search.includes('(') ? ' warn' : ''}">found by ${esc(d.search)}</span>${d.search_ms || qs ? `<span class="du-how">searched${qs}${d.search_ms ? ` in ${esc((d.search_ms / 1000).toFixed(1))} s` : ''}</span>` : ''}` : '';
  return `<div class="docs-used"><div class="du-head">${icon('files')}<span>${head}</span>${how}${notes.length ? `<span class="du-note">${esc(notes.join('; '))}</span>` : ''}</div>${all.length ? `<div class="sources">${all.map(chip).join('')}</div>` : ''}</div>`;
}

/* Sources: upload (two at a time), read in the browser when Tika can't, poll while the server reads. */
const tikaUp = () => { const t = tikaInfo(); return !!t && t.ok; };
function addSources(files) {
  if (!C.pid || !files.length) return;
  const L = docsLim();
  for (const f of files) {
    const e = { id: ++DOCS.upId, pid: C.pid, file: f, name: f.name, state: 'queued', pct: 0, error: '' };
    if (f.size > L.max_doc_bytes) Object.assign(e, { state: 'error', error: `It is over ${fmtB(L.max_doc_bytes)}.` });
    else if (!f.size) Object.assign(e, { state: 'error', error: 'The file is empty.' });
    DOCS.pending.push(e);
  }
  renderProject(); pumpUploads();
}
function pumpUploads() {
  const busy = DOCS.pending.filter(e => e.state === 'uploading' || e.state === 'reading').length;
  DOCS.pending.filter(e => e.state === 'queued').slice(0, Math.max(0, 2 - busy)).forEach(uploadSource);
}
function setPending(e, patch) {
  Object.assign(e, patch);
  const el = $(`[data-pend="${e.id}"] .ds-meta`);
  if (el) el.textContent = pendingText(e); else if (C.pid === e.pid) renderProject();
}
async function uploadSource(e) {
  const f = e.file, where = DocRead.where(f);
  try {
    let text = null, pages = 0;
    if (where === 'browser' && !tikaUp()) {
      setPending(e, { state: 'reading' });
      const r = await DocRead.read(f, null, docsLim().max_text_bytes);
      text = r.text || ''; pages = r.pages || 0;
    } else if (where === 'tika' && !tikaUp()) {
      throw new Error(tikaInfo() ? `Tika isn't answering, and only Tika reads ${DocRead.label(f)} files.` : `Only Tika reads ${DocRead.label(f)} files, and this server has none.`);
    }
    setPending(e, { state: 'uploading', pct: 0 });
    const fd = new FormData();
    if (text !== null) { fd.append('text', text); fd.append('pages', String(pages)); }
    fd.append('file', f, f.name);
    const doc = await xhrUpload(`/api/projects/${e.pid}/docs`, fd, pct => setPending(e, { pct }));
    DOCS.files.set(doc.id, f);
    DOCS.pending = DOCS.pending.filter(x => x !== e);
    if (DOCS.cur && DOCS.cur.project.id === e.pid) DOCS.cur.docs.push(doc);
  } catch (er) {
    e.state = 'error'; e.error = er.reason ? `It ${er.message}` : er.message || String(er);
  }
  if (C.pid === e.pid) { renderProject(); schedulePoll(); if (!curMsgs().length) renderThread(true); }
  pumpUploads();
}
function xhrUpload(url, fd, progress) {
  return new Promise((resolve, reject) => {
    const x = new XMLHttpRequest();
    x.open('POST', url);
    x.upload.onprogress = ev => { if (ev.lengthComputable) progress(Math.min(99, Math.round(ev.loaded / ev.total * 100))); };
    x.onload = () => {
      if (x.status === 401) location.reload();
      if (x.status >= 200 && x.status < 300) { try { resolve(JSON.parse(x.responseText)); } catch (_) { reject(new Error('AI Hub sent an answer the page can\'t read')); } return; }
      reject(new ApiError((x.responseText || x.statusText || 'The upload failed').trim(), x.status));
    };
    x.onerror = () => reject(new ApiError("Can't reach AI Hub. Check that it's running.", 0));
    x.send(fd);
  });
}
const busyDoc = x => x.status === 'reading' || x.index === 'queued' || x.index === 'indexing';
/* A read source still waits for its summary: it comes whenever a chat model is idle, so this polls slowly. */
const sumWait = x => sumOn() && x.status === 'ready' && !x.summary_at;
function schedulePoll() {
  clearTimeout(DOCS.poll);
  if (!C.pid || !DOCS.cur) return;
  if (DOCS.cur.docs.some(busyDoc)) DOCS.poll = setTimeout(pollDocs, document.hidden ? 5000 : 1500);
  else if (DOCS.cur.docs.some(sumWait) || ctxBusy()) DOCS.poll = setTimeout(pollDocs, document.hidden ? 30000 : 8000);
}
const suggSig = docs => docs.map(x => x.checked && x.summary_at ? x.id + x.summary_at : '').join();
async function pollDocs() {
  const pid = C.pid; if (!pid || !DOCS.cur) return;
  if (ctxBusy() && !DOCS.cur.docs.some(busyDoc)) { await loadProject(true); return; }
  try {
    const docs = await api(`/api/projects/${pid}/docs`);
    if (C.pid !== pid || !DOCS.cur) return;
    const was = DOCS.cur.docs.filter(x => x.status === 'reading').length, sig = suggSig(DOCS.cur.docs);
    DOCS.cur.docs = docs; renderProject(); retryInBrowser(docs);
    if ((was || sig !== suggSig(docs)) && !curMsgs().length) renderThread(true);
  } catch (_) {}
  schedulePoll();
}
/* retryInBrowser reads a document the server couldn't (Tika down or busy) in the browser, while this page still has the file. */
async function retryInBrowser(docs) {
  for (const x of docs) {
    const f = DOCS.files.get(x.id);
    if (x.status !== 'error' || !f || DOCS.retried.has(x.id) || !['unreachable', 'busy', 'timeout'].includes(x.reason) || DocRead.where(f) !== 'browser') continue;
    DOCS.retried.add(x.id);
    try {
      const r = await DocRead.read(f, null, docsLim().max_text_bytes);
      const doc = await api(`/api/projects/${x.project_id}/docs/${x.id}/text`, { method: 'PUT', body: { text: r.text || '', pages: r.pages || 0 } });
      if (DOCS.cur) { const i = DOCS.cur.docs.findIndex(y => y.id === doc.id); if (i >= 0) { DOCS.cur.docs[i] = doc; renderProject(); } }
    } catch (_) {}
  }
}
$('#pp-file').addEventListener('change', e => { addSources([...e.target.files]); e.target.value = ''; });
{
  const pp = $('#proj-panel'); let n = 0;
  pp.addEventListener('dragenter', e => { if ([...e.dataTransfer.types].includes('Files')) { e.preventDefault(); n++; pp.classList.add('dragging'); } });
  pp.addEventListener('dragover', e => { if (pp.classList.contains('dragging')) { e.preventDefault(); e.stopPropagation(); } });
  pp.addEventListener('dragleave', () => { if (--n <= 0) { n = 0; pp.classList.remove('dragging'); } });
  pp.addEventListener('drop', e => { e.preventDefault(); e.stopPropagation(); n = 0; pp.classList.remove('dragging'); addSources([...e.dataTransfer.files]); });
}
$('#pp-src').addEventListener('change', async e => {
  const cb = e.target.closest('.ds-check'); if (!cb || !DOCS.cur) return;
  const x = DOCS.cur.docs.find(y => y.id === cb.closest('[data-doc]').dataset.doc); if (!x) return;
  x.checked = cb.checked; renderProject(); compWarn(); if (!curMsgs().length) renderThread(true);
  try { await api(`/api/projects/${x.project_id}/docs/${x.id}`, { method: 'PATCH', body: { checked: x.checked } }); }
  catch (er) { x.checked = !x.checked; renderProject(); toastErr("Couldn't save that", er); }
});
$('#pp-all').addEventListener('change', async e => {
  if (!DOCS.cur) return; const on = e.target.checked, pid = C.pid;
  DOCS.cur.docs.forEach(x => x.checked = on); renderProject(); compWarn(); if (!curMsgs().length) renderThread(true);
  try { await api(`/api/projects/${pid}/docs`, { method: 'PATCH', body: { checked: on } }); } catch (er) { toastErr("Couldn't save that", er); loadProject(true); }
});
$('#pp-src').addEventListener('click', e => {
  const v = e.target.closest('[data-docview]'); if (v) { openSource(C.pid, v.dataset.docview); return; }
  const sb = e.target.closest('[data-docsum]'); if (sb) { const id = sb.dataset.docsum; if (DOCS.sumOpen.has(id)) DOCS.sumOpen.delete(id); else DOCS.sumOpen.add(id); renderProject(); $(`[data-docsum="${id}"]`)?.focus(); return; }
  const dm = e.target.closest('[data-docmenu]'); if (dm && DOCS.cur) { const x = DOCS.cur.docs.find(y => y.id === dm.dataset.docmenu); if (x) openMenu(dm, docMenu(x)); return; }
  const ds = e.target.closest('[data-dismiss]'); if (ds) { DOCS.pending = DOCS.pending.filter(p => p.id !== +ds.dataset.dismiss); renderProject(); }
});
const docMenu = x => [...(x.status === 'ready' ? [['eye', 'Show the text', () => openSource(x.project_id, x.id)]] : []),
  ['download', 'Download the original', () => { location.href = `/api/projects/${x.project_id}/docs/${x.id}/original`; }],
  ['pencil', 'Rename', () => renameDoc(x)], null, ['trash', 'Remove', () => removeDoc(x), 'danger']];
function renameDoc(x) {
  const host = $(`[data-doc="${x.id}"] .ds-open`); if (!host) return;
  inlineEdit(host, { value: x.name, label: 'Source name', max: 200, save: async v => {
    try { const d = await api(`/api/projects/${x.project_id}/docs/${x.id}`, { method: 'PATCH', body: { name: v } }); Object.assign(x, d); } catch (e) { toastErr("Couldn't rename it", e); }
  } });
}
async function removeDoc(x) {
  if (!await confirmDlg(`Remove “${x.name}”?`, 'The file and its text are deleted from this project. Answers already written stay as they are.', 'Remove')) return;
  try { await api(`/api/projects/${x.project_id}/docs/${x.id}`, { method: 'DELETE' }); } catch (e) { return toastErr("Couldn't remove the source", e); }
  DOCS.files.delete(x.id);
  if (DOCS.cur) { DOCS.cur.docs = DOCS.cur.docs.filter(y => y.id !== x.id); renderProject(); compWarn(); if (!curMsgs().length) renderThread(true); }
}

/* The source viewer: the text a model reads, page by page, and the original to download.
   at {start, end} highlights a cited passage (byte offsets in the text, as the
   server counts them) and scrolls to it; at.page alone scrolls to a page. */
const u16At = (bytes, b) => { b = Math.max(0, Math.min(b, bytes.length)); while (b > 0 && b < bytes.length && (bytes[b] & 0xC0) === 0x80) b--; return new TextDecoder().decode(bytes.subarray(0, b)).length; };
function srcPageHtml(pg, at) {
  if (!pg.text) return '<span class="hint">No text on this page: it may be a scan.</span>';
  if (!at || !(at.end > at.start)) return esc(pg.text);
  const bytes = new TextEncoder().encode(pg.text), s = at.start - (pg.start || 0), e = at.end - (pg.start || 0);
  if (e <= 0 || s >= bytes.length) return esc(pg.text);
  const a = u16At(bytes, s), b = u16At(bytes, e);
  return `${esc(pg.text.slice(0, a))}<mark class="src-hl">${esc(pg.text.slice(a, b))}</mark>${esc(pg.text.slice(b))}`;
}
/* srcSummaryHtml is a source's summary and questions at the top of the viewer (model output, escaped); a question fills the composer. */
function srcSummaryHtml(x) {
  if (!sumOn() || x.status !== 'ready') return '';
  if (!x.summary) return `<div class="src-sum wait">${icon('sparkle')}<span>No summary yet. A chat model that is loaded and idle writes one in the background.</span></div>`;
  const qs = x.questions || [];
  return `<section class="src-sum" aria-label="Summary"><div class="ss-head">${icon('sparkle')}<b>Summary</b>${x.summary_by ? `<span>by ${esc(x.summary_by)}</span>` : ''}</div>
    <p>${esc(x.summary)}</p>${qs.length ? `<div class="ss-q">${qs.map(q => `<button type="button" class="sugg-q" data-ask="${esc(q)}" title="Ask this in the chat">${esc(q)}</button>`).join('')}</div>` : ''}</section>`;
}
$('#src-body').addEventListener('click', e => { const q = e.target.closest('[data-ask]'); if (q) { closeDrawer(); askInComposer(q.dataset.ask); } });
function askInComposer(text) {
  const inp = $('#chat-input'); inp.value = text; autoGrow(); if (!wide()) openHist(false);
  inp.focus(); inp.setSelectionRange(inp.value.length, inp.value.length);
}
async function openSource(pid, id, at) {
  if (!pid || !id) return;
  const base = `/api/projects/${pid}/docs/${id}`;
  let x = DOCS.cur && DOCS.cur.docs.find(y => y.id === id);
  $('#src-title').textContent = x ? x.name : 'Source'; $('#src-sub').textContent = '';
  $('#src-dl').href = base + '/original'; $('#src-dl').setAttribute('download', x ? x.name : '');
  $('#src-txt').href = base + '/text?as=plain'; $('#src-note').textContent = '';
  $('#src-body').innerHTML = '<div class="hint">Loading the text…</div>';
  openDrawer('#src-drawer');
  try {
    if (!x) { x = await api(base); $('#src-title').textContent = x.name; $('#src-dl').setAttribute('download', x.name); }
    $('#src-sub').textContent = [docKind(x), x.pages ? plural(x.pages, 'page') : '', `about ${kfmt(x.tokens)} tokens`, x.extract === 'tika' ? 'read by Tika' : x.extract === 'browser' ? 'read in the browser' : ''].filter(Boolean).join(' · ');
    const r = await api(base + '/text');
    $('#src-body').innerHTML = srcSummaryHtml(x) + r.pages.map(pg => `${pg.n ? `<div class="src-page" data-page="${pg.n}"><span>Page ${pg.n}</span></div>` : ''}<div class="src-text">${srcPageHtml(pg, at)}</div>`).join('');
    const hl = $('#src-body mark.src-hl'), pg = at && at.page && $(`#src-body .src-page[data-page="${at.page}"]`);
    const note = hl ? `The cited passage is highlighted${at.page ? ` (${pageTxt(at)})` : ''}.` : at && at.end > at.start ? "The cited passage isn't in this text anymore: the source was read again since." : pg ? `The answer cites ${pageTxt(at)}.` : '';
    $('#src-note').textContent = [note, r.truncated ? 'Only the first 2 MB of its text is used.' : ''].filter(Boolean).join(' ');
    requestAnimationFrame(() => {
      if (hl) hl.scrollIntoView({ block: hl.getBoundingClientRect().height > $('#src-body').clientHeight * 0.6 ? 'start' : 'center' });
      else if (pg) pg.scrollIntoView({ block: 'start' });
    });
  } catch (e) { $('#src-body').innerHTML = `<div class="r-error">${icon('alert')}<span>${esc(e.message)}</span></div>`; }
}

/* The project's chats, menu and settings. */
$('#pp-chats').addEventListener('click', e => {
  const o = e.target.closest('[data-popen]'); if (o) { openChat(o.dataset.popen); return; }
  if (e.target.closest('[data-pdraft]')) { $('#chat-input').focus(); openHist(false); return; }
  if (e.target.closest('[data-allchats]')) { DOCS.allChats = true; renderProject(); return; }
  const m = e.target.closest('[data-pmenu]'); if (m && DOCS.cur) { const c = DOCS.cur.chats.find(y => y.id === m.dataset.pmenu); if (c) openMenu(m, chatMenu(c, m)); }
});
$('#pp-newchat').addEventListener('click', newChat);
$('#pp-back').addEventListener('click', () => go('docs'));
$('#pb-back').addEventListener('click', () => go('docs'));
$('#proj-bar').addEventListener('click', e => { const b = e.target.closest('[data-ptab]'); if (b) openHist(b.dataset.ptab === 'sources'); });
$('#pp-more').addEventListener('click', e => {
  const d = DOCS.cur; if (!d) return;
  openMenu(e.currentTarget, [['pencil', 'Project settings', () => openProjDrawer(d.project)],
    ...(admin() && docsSearch() ? [['search', 'Evaluate search', () => openEval(d.project)]] : []), null, ['trash', 'Delete project', () => deleteProject(d.project), 'danger']]);
});
let pjEditing = null;
function openProjDrawer(p) {
  pjEditing = p || null;
  $('#pj-title').textContent = p ? 'Project settings' : 'New project';
  $('#pj-sub').textContent = p ? p.name : 'Documents to chat with, only yours';
  $('#pj-name').value = p ? p.name : ''; $('#pj-instr').value = p ? p.instructions || '' : '';
  $('#pj-strict').checked = !!(p && p.strict); $('#pj-sum').checked = !p || p.summaries !== false;
  $('#pj-ctx').checked = !!(p && p.contexts); $('#pj-ctx-row').hidden = !docsSearch();
  $('#pj-save').textContent = p ? 'Save' : 'Create project'; $('#pj-err').hidden = true;
  openDrawer('#proj-drawer'); setTimeout(() => $('#pj-name').focus(), 80);
}
$('#pj-form').addEventListener('submit', async e => {
  e.preventDefault();
  const btn = $('#pj-save'); btn.disabled = true; $('#pj-err').hidden = true;
  const body = { name: $('#pj-name').value, instructions: $('#pj-instr').value, strict: $('#pj-strict').checked, summaries: $('#pj-sum').checked };
  if (docsSearch()) body.contexts = $('#pj-ctx').checked;
  try {
    if (pjEditing) {
      const p = await api(`/api/projects/${pjEditing.id}`, { method: 'PATCH', body });
      if (DOCS.cur && DOCS.cur.project.id === p.id) DOCS.cur.project = p;
      closeDrawer(); renderProject(); loadProjects(); toast('Saved: the next reply uses it');
      if (!!p.contexts !== !!pjEditing.contexts) loadProject(true);
      if (!curMsgs().length) renderThread(true);
    } else {
      const p = await api('/api/projects', { method: 'POST', body });
      closeDrawer(); DOCS.list = [p, ...(DOCS.list || [])]; go('docs/' + p.id);
      if (!wide()) openHist(true);
    }
  } catch (er) { $('#pj-err span').textContent = er.message; $('#pj-err').hidden = false; }
  finally { btn.disabled = false; }
});
async function deleteProject(p) {
  const n = DOCS.cur && DOCS.cur.project.id === p.id ? DOCS.cur.chats.length : p.chats || 0, chats = plural(n, 'chat');
  const ns = DOCS.cur && DOCS.cur.project.id === p.id ? DOCS.cur.docs.length : p.sources || 0;
  const srcs = !ns ? 'It has no sources.' : ns === 1 ? 'Its source is deleted with it.' : `Its ${ns} sources are deleted with it.`;
  const r = n ? await confirmDlg(`Delete the project “${p.name}”?`, `${srcs} It has ${chats}: keep ${n === 1 ? 'it' : 'them'} in the chat list, or delete ${n === 1 ? 'it' : 'them'} too.`, n === 1 ? 'Delete the project and its chat' : 'Delete the project and its chats', `Keep its ${chats}`)
    : await confirmDlg(`Delete the project “${p.name}”?`, srcs, 'Delete project');
  if (!r) return;
  const del = n > 0 && r === true;
  try { await api(`/api/projects/${p.id}?chats=${del ? 'delete' : 'move'}`, { method: 'DELETE' }); } catch (e) { return toastErr("Couldn't delete the project", e); }
  toast(del ? `Project and ${chats} deleted` : n ? `Project deleted; its ${chats} ${n === 1 ? 'is' : 'are'} in the chat list` : 'Project deleted');
  pref('aihub-pchat-' + p.id, null);
  if (DOCS.cur && DOCS.cur.project.id === p.id) DOCS.cur = null;
  DOCS.list = (DOCS.list || []).filter(x => x.id !== p.id);
  if (C.pid === p.id) go('docs'); else if (S.page === 'docs') renderProjects();
  loadProjects();
}

/* The search eval (admins): a questions file is searched with each stage of
   the live search; the table says how often the expected passages were found,
   the misses are listed, and the scores are there for choosing a floor. */
const EV = { pid: null, name: '', body: null, poll: 0, result: null };
const EV_STAGE = { keyword: 'Keyword', keyword_nosum: 'Keyword, no added context', vector: 'Meaning', hybrid: 'Both', rerank: 'Reranked', rerank_nosum: 'Reranked, no added context', rerank_chat: 'In a chat',
  followup: 'Follow-up as is', plan: 'Query plan' };
const EV_FORMAT = `{
  "name": "Tides, first set",
  "questions": [
    { "question": "How often does the tidal current turn?",
      "source": "tides.pdf", "quote": "turns twice a day" },
    { "question": "Which knot makes a fixed loop?",
      "expect": [{ "source": "knots.md", "quote": "the bowline" },
                 { "source": "sailing-handbook.pdf" }] },
    { "question": "And how do I untie it?",
      "after": [{ "role": "user", "content": "Which knot makes a fixed loop?" },
                { "role": "assistant", "content": "The bowline makes one." }],
      "source": "knots.md", "quote": "push the bight" },
    { "question": "What does it say about solar panels?" }
  ]
}`;
/* evDepthText says what the reranker's depth rule did in a row's searches. */
const evDepthText = dp => `Depth: kept ${dp.kept} of ${dp.best} on average, cut ${dp.cut} of ${dp.ran}; ${dp.lost} expected cut away; no close match for ${dp.weak} of ${dp.answerable}${dp.no_answer ? ` (and ${dp.weak_no_answer} of ${dp.no_answer} without an answer)` : ''}`;
function openEval(p) {
  clearTimeout(EV.poll);
  Object.assign(EV, { pid: p.id, name: p.name, body: null, result: null });
  $('#ev-sub').textContent = p.name; $('#ev-picked').textContent = ''; $('#ev-run').disabled = true; $('#ev-dl').hidden = true; $('#ev-stop').hidden = true;
  $('#ev-body').innerHTML = '<div class="hint">Loading…</div>';
  openDrawer('#eval-drawer');
  loadEval();
}
async function loadEval() {
  clearTimeout(EV.poll);
  const pid = EV.pid; if (!pid) return;
  let st;
  try { st = await api(`/api/projects/${pid}/eval`); } catch (e) { $('#ev-body').innerHTML = `<div class="r-error ev-err">${icon('alert')}<span>${esc(e.message)}</span></div>`; return; }
  if (EV.pid !== pid) return;
  renderEval(st);
  if (st.state === 'running' && openEl && openEl.id === 'eval-drawer') EV.poll = setTimeout(loadEval, 700);
}
function evalIntro() {
  return `<p class="hint ev-intro">Measures how well this project's search finds the passages that answer your questions, with its index and search models as they are now. Write about 30 questions over your documents, each with the source that answers it and a short quote of the passage (copy it from the source viewer), and a few the sources don't answer. Each is searched the way a chat searches: by keywords, by meaning, both, and reranked, once with all the time the reranker needs and once within a chat's time limit. When the index holds added context (the sources' summaries, the passages' own descriptions), keyword search and reranking also run without it, to show what it adds. A follow-up question (one with earlier turns) is also searched the way a chat searches its second and later messages: a chat model that is running rewrites it first; no model is loaded for this.</p>
    <details class="disclose ev-fmt"><summary>The questions file${icon('chev')}</summary><div class="ev-fmt-body"><pre class="ev-pre">${esc(EV_FORMAT)}</pre>
    <p class="hint"><b>source</b> is a source's name (or a part only it has); <b>quote</b>, best given, is a few words of the passage, matched ignoring case and spacing; <b>expect</b> lists several places, any of them a hit. A question with neither has no answer in the sources. <b>after</b> makes it a follow-up: the conversation before it, user first, assistant last. Optional: <b>id</b>, <b>note</b>, <b>budget</b> (tokens of passages, default 6,000) and <b>model</b> (the chat model that rewrites follow-ups; default: a running one, the project's chats' first).</p></div></details>`;
}
function renderEval(st) {
  const running = st.state === 'running';
  $('#ev-stop').hidden = !running; $('#ev-run').disabled = running || !EV.body;
  EV.result = st.result || null; $('#ev-dl').hidden = !EV.result;
  let h = '';
  if (running) h += `<div class="ev-prog"><div class="ev-bar"><i style="width:${st.total ? Math.round(st.done / st.total * 100) : 0}%"></i></div><span>Searching question ${Math.min(st.done + 1, st.total)} of ${st.total}</span></div>`;
  if (st.state === 'failed' || st.state === 'stopped') h += `<div class="r-error ev-err">${icon('alert')}<span>${st.state === 'stopped' ? 'Stopped before the end.' : esc(st.error)}</span></div>`;
  h += EV.result ? evalResultHtml(EV.result) : running ? '' : evalIntro();
  $('#ev-body').innerHTML = h;
}
const evPct = v => Math.round(v * 100) + '%';
const evMs = v => v >= 1000 ? (v / 1000).toFixed(1) + ' s' : (v < 10 ? v.toFixed(1) : Math.round(v)) + ' ms';
function evalResultHtml(r) {
  const s = r.setup, c = r.counts;
  const ws = s.with_summary || 0, vs = s.vectors_with_summary || 0;
  const sums = !s.summaries ? 'summaries off' : !ws ? 'no summaries in the index yet'
    : `summaries with ${ws === s.chunks ? 'every passage' : `${ws.toLocaleString()} of ${s.chunks.toLocaleString()} passages`}${s.embedder ? ` (${vs === ws ? 'all their vectors made with them' : `${vs.toLocaleString()} of their vectors made with them${s.renewing ? `, ${s.renewing.toLocaleString()} being made` : ''}`})` : ''}`;
  const descs = !s.contexts ? (s.described ? `${s.described.toLocaleString()} passages with their own description (descriptions off: indexed again without them)` : '')
    : !s.described ? 'passage descriptions on, none in the index yet'
    : `${s.described === s.chunks ? 'every passage' : `${s.described.toLocaleString()} of ${s.chunks.toLocaleString()} passages`} with their own description`;
  const setup = [s.embedder ? `embedder ${s.embedder}` : 'no embedder', s.reranker ? `reranker ${s.reranker}` : 'no reranker',
    s.score_floor ? `depth rule: floor ${s.score_floor}, gap ${s.score_gap}` : '', `chunker v${s.chunker_version} (${s.chunk_tokens} tokens)`,
    `passages up to ${s.budget.toLocaleString()} tokens`, `${plural(s.sources, 'source')}, ${s.chunks.toLocaleString()} passages`, sums, descs,
    s.plan_model ? `follow-ups rewritten by ${s.plan_model}` : ''].filter(Boolean).join(' · ');
  const counts = [`${plural(c.answerable, 'question')} with an answer`, c.unanswerable ? `${c.unanswerable} without` : '', c.invalid ? `${c.invalid} skipped` : ''].filter(Boolean).join(', ');
  const rows = r.stages.map(st => {
    const ran = st.ran > 0, cell = v => ran ? evPct(v) : '–';
    return `<tr${ran ? '' : ' class="gone"'}><td><b>${esc(st.label)}</b>${st.note ? `<div class="hint">${esc(st.note)}</div>` : ''}${st.depth ? `<div class="hint">${esc(evDepthText(st.depth))}</div>` : ''}</td>${r.k.map((k, i) => `<td class="num">${cell(st.hit[i])}</td>`).join('')}
      ${r.k.map((k, i) => `<td class="num ev-src">${cell((st.source_hit || [])[i] || 0)}</td>`).join('')}<td class="num">${cell(st.recall[st.recall.length - 1])}</td><td class="num">${ran ? st.mrr.toFixed(2) : '–'}</td><td class="num">${ran ? evPct(st.final_recall) : '–'}</td><td class="num">${ran ? evMs(st.total_ms.median) : '–'}</td></tr>`;
  }).join('');
  const kmax = r.k[r.k.length - 1];
  const table = `<div class="tbl-scroll ev-tbl"><table class="dtable"><thead><tr><th>Search</th>${r.k.map(k => `<th class="num" title="Questions with an expected passage among the first ${k}">Hit@${k}</th>`).join('')}
    ${r.k.map(k => `<th class="num ev-src" title="Questions with any passage of an expected source among the first ${k}, wherever its quote is">Source@${k}</th>`).join('')}
    <th class="num" title="Expected passages among the first ${kmax}">Recall@${kmax}</th><th class="num" title="Mean reciprocal rank of the first expected passage">MRR</th>
    <th class="num" title="Expected passages in what the model would get: the best ones widened with their neighbours, within the budget">In passages</th><th class="num" title="Median time of one search">Time</th></tr></thead><tbody>${rows}</tbody></table></div>`;
  const ran = st => r.stages.find(x => x.key === st && x.ran > 0);
  const last = ['rerank', 'hybrid', 'vector', 'keyword'].find(ran) || 'keyword';
  /* A follow-up's passages are what its query plan found, as in a chat. */
  const lastOf = q => 'plan' in (q.final || {}) ? 'plan' : last;
  const missed = r.questions.filter(q => q.answerable && !q.error && (Object.entries(q.ranks || {}).some(([k, v]) => !k.endsWith('_nosum') && k !== 'followup' && (!v || v > kmax)) || (q.final || {})[lastOf(q)] < 1));
  /* What the query plan wrote is model output. */
  const planLine = p => !p ? '' : `<div class="ev-meta">Query plan: ${p.error ? `failed (${esc(p.error)}), so the question was searched as written` : p.none ? 'no search needed' : `searched for ${p.queries.map(x => `“${esc(x)}”`).join(', ')}`} · ${evMs(p.ms)}</div>`;
  const keptChip = q => { const k = ['rerank_chat', 'rerank'].find(x => x in (q.kept || {})); if (!k) return '';
    const weak = (q.weak || []).includes(k);
    return `<span class="ev-rank${weak ? ' miss' : ''}" title="${weak ? 'No candidate scored over the reranker\'s floor: the closest three were kept as weak matches' : `Hits the depth rule kept, of up to ${r.setup.best}`}">${weak ? 'No close match' : 'Kept'} <b>${q.kept[k]}</b></span>`; };
  const qline = q => `<div class="ev-q"><div class="ev-qt"><span class="n">${q.n}</span><span>${esc(q.question)}</span>${q.after ? `<span class="ev-after">after ${plural(q.after, 'turn')}</span>` : ''}</div>
    ${q.expect.length ? `<div class="ev-meta">Expected: ${q.expect.map(e => `${esc(e.source)}${e.quote ? ` “${esc(cutText(e.quote, 80))}”` : ''}`).join('; ')}</div>` : ''}
    ${q.error ? `<div class="ev-meta ev-bad">${esc(q.error)}</div>` : `<div class="ev-ranks">${Object.keys(EV_STAGE).filter(k => k in (q.ranks || {})).map(k => { const v = q.ranks[k];
      return `<span class="ev-rank${!v || v > kmax ? ' miss' : ''}" title="${v ? `rank ${v} among the candidates` : 'not among the candidates'}">${EV_STAGE[k]} <b>${v || '–'}</b></span>`; }).join('')}
      ${lastOf(q) in (q.final || {}) ? `<span class="ev-rank${q.final[lastOf(q)] < 1 ? ' miss' : ''}" title="Share of the expected passages in what the model would get">In passages <b>${evPct(q.final[lastOf(q)])}</b></span>` : ''}
      ${keptChip(q)}
      ${q.chat_reranked != null ? `<span class="ev-rank" title="Candidates a chat's reranker read within its time limit (0: none, the fused order stood)">A chat reranked <b>${q.chat_reranked}</b></span>` : ''}</div>
      ${planLine(q.plan)}
      ${(q.top || []).length ? `<div class="ev-meta">Found first: ${q.top.map(t => `${esc(t.source)}${t.section ? ' › ' + esc(t.section) : ''}${t.page ? `, p. ${t.page}` : ''}${t.expected ? ' (expected)' : ''}`).join('; ')}</div>` : ''}
      ${(q.skipped || []).length ? `<div class="ev-meta">${esc(q.skipped.join('; '))}</div>` : ''}`}</div>`;
  const bad = r.questions.filter(q => q.error);
  let h = `<div class="ev-setup"><div>${esc(setup)}</div><div>${esc(counts)}; took ${evMs(r.took_ms)}${r.name ? ` · ${esc(r.name)}` : ''}</div>${(r.notes || []).map(n => `<div class="ev-note">${esc(n)}</div>`).join('')}</div>${table}`;
  h += `<h3 class="ev-h">${missed.length ? `Misses (${missed.length})` : 'No misses'}</h3>${missed.length ? `<p class="hint">Questions whose expected passage wasn't among the first ${kmax} of a search, or didn't reach the passages the model gets. The number is its rank among the 100 candidates; – is not found.</p>${missed.map(qline).join('')}`
    : `<p class="hint">Every expected passage was among the first ${kmax} of every search and in the passages the model gets.</p>`}`;
  const good = r.questions.filter(q => !q.error);
  if (good.length > missed.length) h += `<details class="disclose ev-all"><summary>Every question (${good.length})${icon('chev')}</summary><div class="ev-fmt-body">${good.map(qline).join('')}</div></details>`;
  if (bad.length) h += `<h3 class="ev-h">Skipped (${bad.length})</h3>${bad.map(qline).join('')}`;
  h += evalScoresHtml(r.scores, r.setup);
  return h;
}
const cutText = (s, n) => s.length > n ? s.slice(0, n - 1) + '…' : s;
function evalScoresHtml(sc, s) {
  if (!sc || (!sc.vector && !sc.rerank)) return '';
  const f3 = v => v.toFixed(3);
  const dist = (label, d) => `<tr><td>${label}</td><td class="num">${d.n}</td>${d.n ? ['min', 'p25', 'median', 'p75', 'max'].map(k => `<td class="num">${f3(d[k])}</td>`).join('') : '<td class="num" colspan="5">–</td>'}</tr>`;
  const set = (title, x) => !x ? '' : `<h4>${title}</h4><div class="tbl-scroll"><table class="dtable"><thead><tr><th></th><th class="num">n</th><th class="num">Min</th><th class="num">25%</th><th class="num">Median</th><th class="num">75%</th><th class="num">Max</th></tr></thead><tbody>
      ${dist('Expected passages', x.expected)}${dist('Other passages', x.other)}${dist('Best expected, per question', x.best_expected)}${dist('Best other, per question', x.best_other)}${dist('Best, questions without an answer', x.no_answer_top)}</tbody></table></div>
    ${x.floors.length ? `<div class="tbl-scroll"><table class="dtable"><thead><tr><th class="num">Floor</th><th class="num" title="Expected candidates at or above the floor">Keeps expected</th><th class="num" title="Questions with an answer whose best expected candidate is at or above the floor">Still answered</th><th class="num" title="Other candidates below the floor">Drops others</th><th class="num" title="Questions without an answer left with no candidate">Empties no-answer</th></tr></thead><tbody>
      ${x.floors.map(f => `<tr><td class="num">${f3(f.at)}</td><td class="num">${evPct(f.keeps_expected)}</td><td class="num">${evPct(f.keeps_answerable)}</td><td class="num">${evPct(f.drops_other)}</td><td class="num">${evPct(f.silences_no_answer)}</td></tr>`).join('')}</tbody></table></div>` : ''}`;
  const rule = s && s.score_floor ? `After reranking, the list is cut where the scores drop by ${s.score_gap} or more past the third passage, and where they fall under the floor, ${s.score_floor}; when even the best is under it, a chat is told no passage is a close match (and gets the closest three as weak matches). The rows' notes say what that did. `
    : 'Meaning search has no floor. ';
  return `<details class="disclose ev-scores"><summary>Scores, for checking the floor${icon('chev')}</summary><div class="ev-fmt-body">
    <p class="hint">${esc(rule)}These are the scores of the candidates that were expected and of the others, and of the best candidate of the questions the sources don't answer: a floor that keeps the expected ones and drops the others is what the reranker's preset should use.</p>
    ${set('Meaning search (cosine)', sc.vector)}${set('Reranker', sc.rerank)}</div></details>`;
}
$('#ev-file').addEventListener('change', async e => {
  const f = e.target.files[0]; e.target.value = ''; if (!f) return;
  EV.body = null; $('#ev-run').disabled = true;
  try {
    const v = JSON.parse(await f.text()), qs = Array.isArray(v) ? v : v && v.questions;
    if (!Array.isArray(qs) || !qs.length) throw new Error('it has no "questions" list');
    EV.body = v; $('#ev-picked').textContent = `${f.name}: ${plural(qs.length, 'question')}`; $('#ev-run').disabled = !$('#ev-stop').hidden;
  } catch (er) { $('#ev-picked').textContent = `${f.name} can't be used: ${er.message}`; }
});
$('#ev-run').addEventListener('click', async () => {
  if (!EV.body || !EV.pid) return;
  $('#ev-run').disabled = true;
  try { renderEval(await api(`/api/projects/${EV.pid}/eval`, { method: 'POST', body: EV.body })); EV.poll = setTimeout(loadEval, 500); }
  catch (er) { $('#ev-run').disabled = false; toastErr("Couldn't start the eval", er); }
});
$('#ev-stop').addEventListener('click', async () => { try { await api(`/api/projects/${EV.pid}/eval`, { method: 'DELETE' }); } catch (_) {} loadEval(); });
$('#ev-dl').addEventListener('click', () => {
  if (!EV.result) return;
  const a = document.createElement('a'), day = new Date(EV.result.started).toISOString().slice(0, 10);
  a.href = URL.createObjectURL(new Blob([JSON.stringify(EV.result, null, 2)], { type: 'application/json' }));
  a.download = `search-eval-${(EV.name || 'project').replace(/[^\w.-]+/g, '-').slice(0, 40)}-${day}.json`;
  document.body.appendChild(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(a.href), 1000);
});

/* ===== accounts: signing in, the account menu, Settings > Users ===== */
function showAuth(down) {
  READY = false; $('.app').hidden = true; $('#auth').hidden = false;
  $('#auth-host').textContent = location.hostname;
  $('#auth-form').classList.toggle('down', !!down);
  if (down) { $('#auth-err span').textContent = down; $('#auth-err').hidden = false; return; }
  setTimeout(() => $('#auth-name').focus(), 30);
}
$('#auth-form').addEventListener('submit', async e => {
  e.preventDefault();
  const btn = $('#auth-go'); btn.disabled = true; $('#auth-err').hidden = true;
  try { await api('/api/auth/login', { method: 'POST', body: { name: $('#auth-name').value, password: $('#auth-pw').value } }); location.reload(); }
  catch (er) { $('#auth-err span').textContent = er.message; $('#auth-err').hidden = false; $('#auth-pw').select(); btn.disabled = false; }
});
/* First start: until the admin account exists, the server answers nothing
   else, so the page only asks for it. Making it signs this browser in. */
function showSetup() {
  READY = false; $('.app').hidden = true; $('#auth').hidden = false;
  $('#auth-form').hidden = true; $('#setup-form').hidden = false;
  setTimeout(() => $('#setup-name').focus(), 30);
}
$('#setup-form').addEventListener('submit', async e => {
  e.preventDefault();
  const err = m => { $('#setup-err span').textContent = m; $('#setup-err').hidden = false; };
  const name = $('#setup-name').value.trim(), pw = $('#setup-pw').value;
  $('#setup-err').hidden = true;
  if (!name) return err('Choose a name to sign in with.');
  if ([...pw].length < 8) return err('The password needs at least 8 characters.');
  if (pw !== $('#setup-again').value) return err("The two passwords don't match.");
  const btn = $('#setup-go'); btn.disabled = true;
  try { await api('/api/users', { method: 'POST', body: { name, password: pw, role: 'admin' } }); location.reload(); }
  catch (er) { err(er.message); btn.disabled = false; }
});
function applyRole() {
  document.body.classList.toggle('role-user', !admin());
  const b = $('#acct-btn'); b.hidden = !ME.accounts;
  if (ME.user && ME.accounts) { b.title = `Signed in as ${ME.user.name}`; b.setAttribute('aria-label', `Account: ${ME.user.name}`); }
  const l = $('#p-gen-link'); if (l && !admin()) l.replaceWith(document.createTextNode('general chat settings an admin sets'));
}
async function signOut() { try { await api('/api/auth/logout', { method: 'POST' }); } catch (_) {} location.reload(); }
$('#acct-btn').addEventListener('click', e => openMenu(e.currentTarget, [`${ME.user.name} · ${ME.user.role === 'admin' ? 'admin' : 'user'}`, ['key', 'Change password', () => openPw()], null, ['logout', 'Sign out', signOut]]));

let pwFor = null; // whose password the drawer sets: null for your own
function openPw(u) {
  pwFor = u || null;
  $('#pw-title').textContent = u ? `New password for ${u.name}` : 'Change your password';
  $('#pw-sub').textContent = u ? `${u.name} is signed out everywhere and signs in with the new one.` : 'You stay signed in here and are signed out on your other devices.';
  $('#pw-cur-f').hidden = !!u; $('#pw-user').value = u ? u.name : ME.user.name;
  ['#pw-cur', '#pw-new', '#pw-again'].forEach(sel => $(sel).value = '');
  $('#pw-err').hidden = true; $('#pw-save').textContent = u ? 'Set password' : 'Change password';
  openDrawer('#pw-drawer'); setTimeout(() => $(u ? '#pw-new' : '#pw-cur').focus(), 80);
}
$('#pw-form').addEventListener('submit', async e => {
  e.preventDefault();
  const err = m => { $('#pw-err span').textContent = m; $('#pw-err').hidden = false; }, pw = $('#pw-new').value;
  if ([...pw].length < 8) return err('The new password needs at least 8 characters.');
  if (pw !== $('#pw-again').value) return err("The two new passwords don't match.");
  const btn = $('#pw-save'); btn.disabled = true;
  const who = pwFor;
  try {
    // Someone else's password needs the admin's own again, asked in its own drawer.
    if (who) await withPassword(admin_password => api(`/api/users/${who.id}`, { method: 'PATCH', body: admin_password ? { password: pw, admin_password } : { password: pw } }));
    else await api('/api/auth/password', { method: 'POST', body: { current: $('#pw-cur').value, password: pw } });
    closeDrawer(); toast(who ? `New password set for ${who.name}. Tell them, they're signed out.` : 'Password changed');
  } catch (er) { if ($('#pw-drawer').classList.contains('open')) err(er.message); else toastErr(`The password for ${who ? who.name : 'you'} wasn't set`, er); } finally { btn.disabled = false; }
});

let usersList = [];
const agoText = t => { const r = relTime(t); return /^\d+[mhd]$/.test(r) ? r + ' ago' : 'on ' + r; };
const ROLES_HINT = 'Admins can do everything. Users only chat, with the models that are running: they can\'t start, stop or change anything. With accounts, everyone sees only their own chats.';
async function loadUsers() {
  if (!admin()) return;
  try { usersList = await api('/api/users') || []; } catch (e) { $('#users-info').innerHTML = `<div class="doc-state down">${icon('alert', 'i')}<div><b>Accounts are unavailable</b><span>${esc(e.message)}</span></div></div>`; return; }
  renderUsers();
}
/* pageAddresses: where another device at home opens AI Hub, best first: the
   address this browser uses when it isn't localhost (proven to work), the
   home-network IP, then the machine's .local name. */
function pageAddresses() {
  const st = S.status || {}, port = st.port || location.port || 80, out = [];
  const add = h => { const u = `http://${h}${port == 80 ? '' : ':' + port}/`; if (!out.includes(u)) out.push(u); };
  const here = location.hostname;
  if (!['localhost', '127.0.0.1', '::1', '[::1]'].includes(here)) add(here);
  for (const a of st.addresses || []) if (a.kind === 'lan') add(a.ip);
  if (st.name) add(/\./.test(st.name) ? st.name.toLowerCase() : st.name.toLowerCase() + '.local');
  return out;
}
/* inviteHtml: the address to give the family, with a QR code for phones. */
function inviteHtml(who = 'you add for them below') {
  const urls = pageAddresses();
  if (!urls.length) return '';
  const main = urls[0], alt = urls.slice(1, 3);
  return `<div class="invite">
      <img class="invite-qr" src="/api/qr?text=${encodeURIComponent(main)}" alt="QR code that opens ${esc(main)}" width="136" height="136">
      <div class="invite-text">
        <b>Invite your family</b>
        <span class="hint">On their phone or computer, on the same Wi-Fi, they scan the code with the camera or open the address, then sign in with the name and password ${esc(who)}. On a phone, Add to Home Screen makes it an app.</span>
        <div class="invite-url"><span class="mono">${esc(main)}</span><button class="btn btn-sm" type="button" data-copyinvite="${esc(main)}">${icon('copy')}Copy</button></div>
        ${alt.length ? `<span class="hint">Also works: ${alt.map(u => `<span class="mono">${esc(u)}</span>`).join(', ')}</span>` : ''}
      </div>
    </div>`;
}
document.addEventListener('click', e => { const b = e.target.closest('[data-copyinvite]'); if (b) copy(b.dataset.copyinvite, 'Address copied'); });
function renderUsers() {
  const box = $('#users-info');
  const me = ME.user.id;
  box.innerHTML = inviteHtml() + `<div class="users">${usersList.map(u => `<div class="user-row" data-uid="${esc(u.id)}">
      <span class="user-av">${icon(u.role === 'admin' ? 'lock' : 'user')}</span>
      <div class="user-who"><b>${esc(u.name)}${u.id === me ? '<span class="you">You</span>' : ''}</b><span class="hint">${u.last_login ? 'Signed in ' + esc(agoText(u.last_login)) : 'Never signed in'} · ${plural(u.chats || 0, 'chat')}</span></div>
      <select class="select user-role" aria-label="Role of ${esc(u.name)}"${u.id === me ? ' disabled title="Another admin can change your role"' : ''}><option value="admin"${u.role === 'admin' ? ' selected' : ''}>Admin</option><option value="user"${u.role === 'user' ? ' selected' : ''}>User</option></select>
      <button class="icon-btn" type="button" data-upw aria-label="${u.id === me ? 'Change your password' : 'Set a new password for ' + esc(u.name)}" title="${u.id === me ? 'Change your password' : 'Set a new password'}">${icon('key')}</button>
      <button class="icon-btn" type="button" data-udel aria-label="Remove ${esc(u.name)}" title="${u.id === me ? 'Another admin can remove you' : 'Remove'}"${u.id === me ? ' disabled' : ''}>${icon('trash')}</button>
    </div>`).join('')}</div>
    <form class="user-add" id="user-add" autocomplete="off">
      <input class="input" id="ua-name" placeholder="Name" aria-label="New account's name" autocapitalize="none" spellcheck="false" autocomplete="off">
      <input class="input mono" id="ua-pw" placeholder="Password, 8+ characters" aria-label="New account's password" spellcheck="false" autocomplete="off">
      <select class="select" id="ua-role" aria-label="New account's role"><option value="user">User</option><option value="admin">Admin</option></select>
      <button class="btn" type="submit">${icon('plus')}Add</button>
    </form>
    <div class="hint">${ROLES_HINT} Give each person their own account; a new password signs that person out everywhere.</div>`;
}
const userIn = el => usersList.find(u => u.id === (el.closest('[data-uid]') || {}).dataset?.uid);
$('#users-info').addEventListener('submit', async e => {
  e.preventDefault();
  const f = e.target, btn = f.querySelector('button[type=submit]');
  if (f.id === 'user-add') {
    const name = $('#ua-name').value.trim(), pw = $('#ua-pw').value;
    if (!name || !pw) return toast('Enter a name and a password', true);
    btn.disabled = true;
    const role = $('#ua-role').value;
    try { await withPassword(admin_password => api('/api/users', { method: 'POST', body: { name, password: pw, role, ...(admin_password && { admin_password }) } })); toast(`${name} added. Give them the name and password.`); await loadUsers(); }
    catch (er) { toastErr("The account wasn't added", er); btn.disabled = false; }
  }
});
$('#users-info').addEventListener('change', async e => {
  const sel = e.target.closest('.user-role'); if (!sel) return;
  const u = userIn(sel); if (!u) return;
  const role = sel.value;
  try { await withPassword(admin_password => api(`/api/users/${u.id}`, { method: 'PATCH', body: { role, ...(admin_password && { admin_password }) } })); toast(`${u.name} is now ${role === 'admin' ? 'an admin' : 'a user'}`); }
  catch (er) { toastErr("The role wasn't changed", er); }
  loadUsers();
});
$('#users-info').addEventListener('click', e => {
  const u = userIn(e.target); if (!u) return;
  if (e.target.closest('[data-upw]')) openPw(u.id === ME.user.id ? null : u);
  if (e.target.closest('[data-udel]')) confirmDlg(`Remove ${u.name}?`, `${u.name} is signed out, and their ${plural(u.chats || 0, 'chat')} ${u.chats === 1 ? 'is' : 'are'} deleted from this server.`, 'Remove').then(async ok => {
    if (!ok) return;
    try { await withPassword(admin_password => api(`/api/users/${u.id}`, admin_password ? { method: 'DELETE', body: { admin_password } } : { method: 'DELETE' })); toast(`${u.name} removed`); } catch (er) { toastErr(`${u.name} wasn't removed`, er); }
    loadUsers();
  });
});

/* ===== MCP servers (Settings) ===== */
const MCP_STATE = { ready: ['Ready', 'st-running'], starting: ['Starting', 'st-starting'], stopped: ['Not started', 'st-stopped'], error: ['Error', 'st-crashed'], needs_auth: ['Needs a token', 'st-unhealthy'], missing_env: ['Missing env', 'st-unhealthy'] };
const MCP_APPROVE = { ask: 'asks before each call', auto: 'runs tools without asking', readonly: 'runs read-only tools without asking' };
let mcpList = null, mcpSig = '', mcpBusy = false;
const mcpOpen = new Set();
async function loadMCP() {
  if (!admin() || mcpBusy) return; mcpBusy = true;
  try { const d = await api('/api/mcp'); mcpList = (d && d.servers) || []; }
  catch (e) { mcpList = null; mcpSig = ''; $('#mcp-info').innerHTML = `<div class="doc-state down">${icon('alert', 'i')}<div><b>MCP servers are unavailable</b><span>${esc(e.message)}</span></div></div>`; return; }
  finally { mcpBusy = false; }
  renderMCP();
}
function mcpTool(t, pin) {
  const a = t.annotations || {}, chips = [];
  if (pin && pin.state === 'changed') chips.push('<span class="chip warn">changed: held back</span>');
  else if (pin && pin.state === 'new') chips.push('<span class="chip accent">new</span>');
  if (a.readOnlyHint) chips.push('<span class="chip accent">read-only</span>');
  else if (a.destructiveHint === true) chips.push('<span class="chip">destructive</span>');
  if (a.openWorldHint) chips.push('<span class="chip">open world</span>');
  return `<div class="mcp-tool"><div class="mcp-tool-h"><span class="mono" title="${esc(t.name)} on the server">${esc(t.model_name)}</span>${chips.join('')}</div>${t.description ? `<div class="hint" title="${esc(t.description)}">${esc(t.description)}</div>` : ''}</div>`;
}
function mcpRow(s) {
  const [label, cls] = MCP_STATE[s.state] || [s.state, 'st-stopped'];
  const who = [s.server_name ? esc(s.server_name + (s.server_version ? ' ' + s.server_version : '')) : '', s.version ? `MCP ${esc(s.version)}${s.era ? ', ' + esc(s.era) : ''}` : '',
    esc(MCP_APPROVE[s.approve] || s.approve), s.users ? 'users may use it' : 'admins only', `${s.timeout_sec < 120 ? s.timeout_sec + ' s' : Math.round(s.timeout_sec / 60) + ' min'} per call`, s.preload ? 'starts with AI Hub' : ''].filter(Boolean).join(' · ');
  const extra = [s.allow && s.allow.length ? `only ${s.allow.map(esc).join(', ')}` : '', s.env && s.env.length ? `env ${s.env.map(esc).join(', ')}` : '', s.headers && s.headers.length ? `headers ${s.headers.map(esc).join(', ')}` : '', s.cwd ? `in ${esc(s.cwd)}` : ''].filter(Boolean).join(' · ');
  const open = k => mcpOpen.has(s.id + k) ? ' open' : '';
  const nt = s.tools.length, dropped = s.dropped || [], log = s.log || [], pins = s.pins || [];
  const pinOf = n => pins.find(p => p.tool === n), changed = pins.filter(p => p.state === 'changed');
  const calls = s.calls || s.denied ? `<div class="hint">From chats since AI Hub started: ${plural(s.calls, 'call')}${s.call_errors ? `, ${s.call_errors} failed` : ''}${s.denied ? `, ${s.denied} denied` : ''}${s.calls ? `, ${fmtMs(s.avg_ms)} on average` : ''}</div>` : '';
  const held = changed.map(p => `<div class="mcp-pin"><div class="mcp-pin-h">${icon('lock')}<span><b class="mono">${esc(p.tool)}</b> changed its definition ${esc(/\d[mhd]$/.test(relTime(p.changed_at)) ? relTime(p.changed_at) + ' ago' : 'on ' + relTime(p.changed_at))}. Models don't get it, and earlier approvals of it don't count, until you accept the change.</span></div>
      <details class="disclose" data-k="${esc(s.id)}:p:${esc(p.tool)}"${open(':p:' + p.tool)}><summary>What changed${icon('chev')}</summary><div class="disclose-body">${defDiff(p.old, p.new)}</div></details>
      <div><button class="btn btn-sm btn-primary" type="button" data-mcpaccept="${esc(s.id)}" data-tool="${esc(p.tool)}" data-hash="${esc(p.hash)}">${icon('check')}Accept the change</button></div></div>`).join('');
  const tools = nt || dropped.length || s.tools_error
    ? `<details class="disclose" data-k="${esc(s.id)}:t"${open(':t')}><summary>Tools<span class="hint">${nt}${dropped.length ? `, ${dropped.length} left out` : ''}${changed.length ? `, ${changed.length} held back` : ''}</span>${icon('chev')}</summary><div class="disclose-body"><div class="mcp-tools">${s.tools.map(t => mcpTool(t, pinOf(t.name))).join('')}</div>${dropped.map(d => `<div class="hint mcp-dropped">Left out: ${esc(d)}</div>`).join('')}${s.tools_error ? `<div class="mcp-err">${esc(s.tools_error)}</div>` : ''}</div></details>`
    : s.state === 'ready' ? '<div class="hint">Listing its tools…</div>' : '';
  const logBox = log.length ? `<details class="disclose" data-k="${esc(s.id)}:l"${open(':l')}><summary>Log<span class="hint">${plural(log.length, 'line')}</span>${icon('chev')}</summary><div class="disclose-body"><pre class="mcp-log">${esc(log.join('\n'))}</pre></div></details>` : '';
  return `<div class="mcp-srv" data-mcp="${esc(s.id)}">
    <div class="mcp-head"><b>${esc(s.id)}</b><span class="chip">${s.transport === 'http' ? 'HTTP' : 'stdio'}</span><span class="pill ${cls}"><span class="dot"></span>${esc(label)}</span><span class="grow"></span><button class="btn btn-sm" type="button" data-mcprestart="${esc(s.id)}">${icon(s.state === 'stopped' ? 'play' : 'restart')}${s.state === 'stopped' ? 'Start' : 'Restart'}</button></div>
    <div class="mcp-where">${esc(s.transport === 'http' ? s.url : s.command)}</div>
    <div class="hint">${who}${extra ? `<br>${extra}` : ''}</div>
    ${s.error ? `<div class="mcp-err${s.state === 'needs_auth' || s.state === 'missing_env' ? ' warn' : ''}">${esc(s.error)}</div>` : ''}${calls}${held}${tools}${logBox}</div>`;
}
/* defDiff shows what changed in a tool's definition: the description, then the rest as pretty JSON, line by line. */
function defDiff(o, n) {
  o = o || {}; n = n || {};
  const rest = d => JSON.stringify({ name: d.name, inputSchema: d.inputSchema, outputSchema: d.outputSchema, annotations: d.annotations }, null, 2);
  let h = '';
  if ((o.description || '') !== (n.description || '')) h += `<div class="tool-k">Description</div>${lineDiff(String(o.description || ''), String(n.description || ''))}`;
  if (rest(o) !== rest(n)) h += `<div class="tool-k">Schema and hints</div>${lineDiff(rest(o), rest(n))}`;
  return h || '<div class="hint">Nothing visible changed (only the formatting the server sent).</div>';
}
function lineDiff(a, b) {
  const A = a.split('\n'), B = b.split('\n'), m = A.length, n = B.length, out = [];
  if (m * n > 200000) { A.forEach(l => out.push(['d', l])); B.forEach(l => out.push(['a', l])); }
  else {
    const L = Array.from({ length: m + 1 }, () => new Uint32Array(n + 1));
    for (let i = m - 1; i >= 0; i--) for (let j = n - 1; j >= 0; j--) L[i][j] = A[i] === B[j] ? L[i + 1][j + 1] + 1 : Math.max(L[i + 1][j], L[i][j + 1]);
    let i = 0, j = 0;
    while (i < m && j < n) { if (A[i] === B[j]) { out.push(['c', A[i]]); i++; j++; } else if (L[i + 1][j] >= L[i][j + 1]) out.push(['d', A[i++]]); else out.push(['a', B[j++]]); }
    while (i < m) out.push(['d', A[i++]]); while (j < n) out.push(['a', B[j++]]);
  }
  return `<pre class="diff-pre">${out.map(([k, l]) => `<span class="d${k}"><i aria-hidden="true">${k === 'a' ? '+' : k === 'd' ? '−' : ' '}</i>${k === 'a' ? '<span class="sr-only">added: </span>' : k === 'd' ? '<span class="sr-only">removed: </span>' : ''}${esc(l)}</span>`).join('')}</pre>`;
}
function renderMCP() {
  const box = $('#mcp-info'); if (!mcpList) return;
  const sig = JSON.stringify(mcpList); if (sig === mcpSig && box.innerHTML) return; mcpSig = sig;
  if (!mcpList.length) {
    box.innerHTML = `<div class="doc-state off">${icon('layers', 'i')}<div><b>No MCP servers</b><span>MCP servers give models tools: files, GitHub, databases, other services.</span></div></div>`
      + `<div class="hint">Add them above. A server is a program AI Hub runs (its full path; for npx or uvx, the path <span class="mono">which npx</span> prints) or a Streamable HTTP address. Secrets go in <span class="mono">\${NAME}</span>, with NAME set in System, Secrets (Advanced). The README has the details and the security notes.</div>`;
    return;
  }
  box.innerHTML = `<div class="mcp-list">${mcpList.map(mcpRow).join('')}</div><div class="hint">Tools marked read-only or destructive say so themselves; the server's word isn't checked. Programs get only PATH, HOME and the env set for them. Chats pick servers and tools in the composer's Tools menu; each call asks first unless the server's approve says otherwise. A tool whose definition changes is held back until you accept the change here.</div>`;
  $$('#mcp-info details[open] .mcp-log').forEach(p => { p.scrollTop = p.scrollHeight; });
}
$('#mcp-info').addEventListener('toggle', e => {
  const k = e.target.dataset && e.target.dataset.k; if (!k) return;
  if (e.target.open) mcpOpen.add(k); else mcpOpen.delete(k);
  const log = e.target.open && $('.mcp-log', e.target); if (log) log.scrollTop = log.scrollHeight;
}, true);
$('#mcp-info').addEventListener('click', async e => {
  const a = e.target.closest('[data-mcpaccept]');
  if (a) {
    a.disabled = true;
    try { await api(`/api/mcp/${encodeURIComponent(a.dataset.mcpaccept)}/tools/${encodeURIComponent(a.dataset.tool)}/accept`, { method: 'POST', body: { hash: a.dataset.hash } }); toast(`${a.dataset.tool}: the new definition is accepted`); }
    catch (er) { toastErr("The change wasn't accepted", er); }
    mcpSig = ''; setTimeout(loadMCP, 200); return;
  }
  const b = e.target.closest('[data-mcprestart]'); if (!b) return;
  b.disabled = true;
  try { await api(`/api/mcp/${encodeURIComponent(b.dataset.mcprestart)}/restart`, { method: 'POST' }); toast(`${b.dataset.mcprestart}: ${b.textContent.trim() === 'Start' ? 'starting' : 'restarting'}`); }
  catch (er) { toastErr("The server wasn't restarted", er); }
  setTimeout(loadMCP, 400);
});
setInterval(() => { if (READY && S.page === 'config' && admin() && !document.hidden) loadMCP(); }, 3000);

/* ===== Settings sections: add-ons, web tools, network, MCP servers and the
   system, which used to be set only in config.yaml. Each card saves its
   section whole (PUT /api/config/sections/NAME); a change that makes AI Hub
   run another program or lets more of the network in asks for the admin's
   password again (428). They apply after a restart, which the bar at the top
   offers. ===== */
let SECT = null; // GET /api/config/sections: sections, secrets, programs, presets, restart_needed, can_restart
const deepCopy = v => JSON.parse(JSON.stringify(v == null ? {} : v));
const getPath = (o, k) => k.split('.').reduce((a, p) => (a == null ? undefined : a[p]), o);
function setPath(o, k, v) {
  const ps = k.split('.'); let a = o;
  for (const p of ps.slice(0, -1)) { if (a[p] == null || typeof a[p] !== 'object') a[p] = {}; a = a[p]; }
  a[ps[ps.length - 1]] = v;
}
const gpuChoices = () => (S.gpus && S.gpus.length ? S.gpus.map(g => g.index) : [0]);
const hintHtml = h => (h ? `<span class="hint">${h}</span>` : '');
let fieldSeq = 0;

/* fieldHtml draws one field of a card; readCard reads them all back by data-k. */
function fieldHtml(f, v) {
  const id = 'sf-' + (++fieldSeq), val = getPath(v, f.k), mono = f.mono ? ' mono' : '';
  const label = `<label for="${id}">${f.label}</label>`;
  switch (f.t) {
    case 'switch':
      return `<div class="sw-row"><label class="switch"><input type="checkbox" id="${id}" data-k="${f.k}" data-t="switch"${(f.def != null && val == null ? f.def : val) ? ' checked' : ''}><span></span></label><label class="sw-text" for="${id}"><b>${f.label}</b>${hintHtml(f.hint)}</label></div>`;
    case 'num':
      return `<div class="field">${label}<input class="input num" id="${id}" data-k="${f.k}" data-t="num"${f.nullable ? ' data-null="1"' : ''} inputmode="numeric" value="${val == null || (val === 0 && f.zeroBlank) ? '' : esc(String(val))}" placeholder="${esc(f.ph || '')}">${hintHtml(f.hint)}</div>`;
    case 'dec':
      return `<div class="field">${label}<input class="input num" id="${id}" data-k="${f.k}" data-t="dec" inputmode="decimal" value="${!val ? '' : esc(String(val))}" placeholder="${esc(f.ph || 'default')}">${hintHtml(f.hint)}</div>`;
    case 'size':
      return `<div class="field">${label}<input class="input mono" id="${id}" data-k="${f.k}" data-t="size" value="${!val || val === '0' ? '' : esc(String(val))}" placeholder="${esc(f.ph || 'default')}" spellcheck="false">${hintHtml(f.hint)}</div>`;
    case 'select': {
      const opts = typeof f.opts === 'function' ? f.opts(v) : f.opts, cur = val == null ? '' : String(val);
      const known = opts.some(([o]) => String(o) === cur);
      return `<div class="field">${label}<select class="select${mono}" id="${id}" data-k="${f.k}" data-t="${f.num ? 'selnum' : 'select'}">${opts.map(([o, l]) => `<option value="${esc(String(o))}"${String(o) === cur ? ' selected' : ''}>${esc(l)}</option>`).join('')}${known ? '' : `<option value="${esc(cur)}" selected>${esc(cur)}</option>`}</select>${hintHtml(f.hint)}</div>`;
    }
    case 'tri': {
      const cur = val == null ? '' : String(!!val);
      return `<div class="field">${label}<select class="select" id="${id}" data-k="${f.k}" data-t="tri">${[['', f.dflt || 'Default'], ['true', f.yes || 'Yes'], ['false', f.no || 'No']].map(([o, l]) => `<option value="${o}"${o === cur ? ' selected' : ''}>${esc(l)}</option>`).join('')}</select>${hintHtml(f.hint)}</div>`;
    }
    case 'gpus': {
      const cur = Array.isArray(val) ? val : [];
      return `<div class="field"><span class="label">${f.label}</span><div class="chk-row" data-k="${f.k}" data-t="gpus" role="group" aria-label="${esc(f.label)}">${gpuChoices().map(i => `<label><input type="checkbox" value="${i}"${cur.includes(i) ? ' checked' : ''}>GPU ${i}</label>`).join('')}</div>${hintHtml(f.hint)}</div>`;
    }
    case 'multi': {
      const cur = Array.isArray(val) && val.length ? val : (f.all || []);
      return `<div class="field"><span class="label">${f.label}</span><div class="chk-row" data-k="${f.k}" data-t="multi" role="group" aria-label="${esc(f.label)}">${f.opts.map(([o, l]) => `<label><input type="checkbox" value="${esc(o)}"${cur.includes(o) ? ' checked' : ''}>${esc(l)}</label>`).join('')}</div>${hintHtml(f.hint)}</div>`;
    }
    case 'list':
      return `<div class="field">${label}<textarea class="textarea mono" id="${id}" data-k="${f.k}" data-t="list" rows="${f.rows || 2}" spellcheck="false" placeholder="${esc(f.ph || '')}">${esc((val || []).join('\n'))}</textarea>${hintHtml(f.hint)}</div>`;
    case 'kv':
      return `<div class="field">${label}<textarea class="textarea mono" id="${id}" data-k="${f.k}" data-t="kv" rows="2" spellcheck="false" placeholder="${esc(f.ph || 'NAME=value')}">${esc(Object.entries(val || {}).map(([a, b]) => `${a}=${b}`).join('\n'))}</textarea>${hintHtml(f.hint)}</div>`;
    case 'dur':
      return `<div class="field">${label}<input class="input mono" id="${id}" data-k="${f.k}" data-t="dur" value="${val && val !== '0s' ? esc(val) : ''}" placeholder="${esc(f.ph || 'default')}" spellcheck="false">${hintHtml(f.hint)}</div>`;
    case 'path': {
      const found = SECT.programs ? SECT.programs[f.prog] : '';
      const note = found ? `Found on this machine: <span class="mono">${esc(found)}</span>${found !== val ? ` <button class="btn btn-sm btn-ghost" type="button" data-usefound="${esc(found)}">Use it</button>` : ''}` : `<span>${esc(f.prog)} isn't in the usual places on this machine.</span>`;
      return `<div class="field">${label}<input class="input mono" id="${id}" data-k="${f.k}" data-t="text" value="${esc(val || '')}" placeholder="${esc(f.ph || '')}" spellcheck="false" autocomplete="off"><div class="found">${note}</div>${hintHtml(f.hint)}</div>`;
    }
    default:
      return `<div class="field">${label}<input class="input${mono}" id="${id}" data-k="${f.k}" data-t="text" value="${esc(val == null ? '' : String(val))}" placeholder="${esc(f.ph || '')}" spellcheck="false" autocomplete="off">${hintHtml(f.hint)}</div>`;
  }
}
function readCard(card, v) {
  for (const el of card.querySelectorAll('[data-k]')) {
    const k = el.dataset.k, t = el.dataset.t, name = (card.querySelector(`label[for="${el.id}"]`) || {}).textContent || k;
    let x;
    if (t === 'switch') x = el.checked;
    else if (t === 'num') {
      const s = el.value.trim(); x = s === '' ? (el.dataset.null ? null : 0) : Number(s);
      if (s !== '' && !Number.isInteger(x)) throw new Error(`${name} must be a whole number, or empty`);
    } else if (t === 'dec') {
      const s = el.value.trim(); x = s === '' ? 0 : Number(s);
      if (s !== '' && !Number.isFinite(x)) throw new Error(`${name} must be a number, or empty`);
    } else if (t === 'size') x = el.value.trim() || '0';
    else if (t === 'selnum') x = el.value === '' ? null : Number(el.value);
    else if (t === 'tri') x = el.value === '' ? null : el.value === 'true';
    else if (t === 'gpus') x = [...el.querySelectorAll('input:checked')].map(i => +i.value);
    else if (t === 'multi') x = [...el.querySelectorAll('input:checked')].map(i => i.value);
    else if (t === 'list') x = el.value.split('\n').map(s => s.trim()).filter(Boolean);
    else if (t === 'kv') {
      x = {};
      for (const line of el.value.split('\n')) {
        const s = line.trim(); if (!s) continue;
        const i = s.indexOf('='); if (i < 1) throw new Error(`${name}: write one NAME=value per line`);
        x[s.slice(0, i).trim()] = s.slice(i + 1).trim();
      }
    } else if (t === 'dur') x = el.value.trim() || '0s';
    else if (t === 'presets' || t === 'mcp') continue; // read by their own code
    else x = el.value.trim();
    setPath(v, k, x);
  }
  return v;
}

/* presetsHtml: the built-in image or voice models as a list to tick, each on
   a GPU; models the file lists that aren't built in are kept as they are. */
function presetsHtml(kind, v) {
  const ps = (SECT.presets || {})[kind] || [], list = v.models || [], gids = gpuChoices();
  const rows = ps.map(p => {
    const cur = list.find(m => m.model === p.name), g = cur && cur.gpu_ids && cur.gpu_ids.length ? cur.gpu_ids[0] : gids[0];
    return `<div class="preset-row" data-preset="${esc(p.name)}"><label><input type="checkbox"${cur || v.model === p.name ? ' checked' : ''}><span><b>${esc(p.label)}</b> <small class="mono">${esc(p.name)}</small></span></label>${gids.length > 1 ? `<select class="select" aria-label="GPU for ${esc(p.label)}">${gids.map(i => `<option value="${i}"${i === g ? ' selected' : ''}>GPU ${i}</option>`).join('')}</select>` : ''}</div>`;
  }).join('');
  const other = list.filter(m => !ps.some(p => p.name === m.model));
  return `<div class="field"><span class="label">Models</span><div class="preset-list" data-k="models" data-t="presets" data-kind="${kind}">${rows}</div>${other.length ? `<span class="hint">Also set in the config file, kept as they are: ${other.map(m => `<span class="mono">${esc(m.name || m.model)}</span>`).join(', ')}</span>` : ''}<span class="hint">Each model downloads its files the first time and runs on the GPU picked here.</span></div>`;
}
function readPresets(card, v) {
  const box = card.querySelector('[data-t="presets"]'); if (!box) return v;
  const ps = (SECT.presets || {})[box.dataset.kind] || [], old = v.models || [], gids = gpuChoices();
  const chosen = [];
  for (const row of box.querySelectorAll('.preset-row')) {
    if (!row.querySelector('input').checked) continue;
    const name = row.dataset.preset, sel = row.querySelector('select');
    const m = deepCopy(old.find(x => x.model === name) || { model: name });
    m.gpu_ids = [sel ? +sel.value : (m.gpu_ids && m.gpu_ids.length ? m.gpu_ids[0] : gids[0])];
    chosen.push(m);
  }
  v.models = [...chosen, ...old.filter(m => !ps.some(p => p.name === m.model))];
  if (v.model && ps.some(p => p.name === v.model)) { delete v.model; delete v.gpu_ids; delete v.port; } // the single-model form, now in the list
  return v;
}

/* MCP servers: one block per server; programs and web addresses. */
function mcpServers(v) { return { ...((v && v.mcpServers) || {}), ...((v && v.servers) || {}) }; }
function mcpEdRow(id, s) {
  const kind = s.url ? 'http' : 'stdio', o = (val, cur) => (String(val) === String(cur) ? ' selected' : '');
  return `<div class="mcp-ed" data-kind="${kind}" data-orig="${esc(id)}">
    <div class="grid-2 stack-sm">
      <div class="field"><label>Name</label><input class="input mono" data-m="id" value="${esc(id)}" placeholder="files" spellcheck="false" autocomplete="off"></div>
      <div class="field"><label>It is</label><select class="select" data-m="kind"><option value="stdio"${o('stdio', kind)}>A program on this machine</option><option value="http"${o('http', kind)}>A web address (HTTP)</option></select></div>
    </div>
    <div class="field mcp-stdio"><label>Program</label><input class="input mono" data-m="command" value="${esc(s.command || '')}" placeholder="/usr/local/bin/mcp-server, or what which npx prints" spellcheck="false" autocomplete="off"></div>
    <div class="field mcp-stdio"><label>Arguments, one per line</label><textarea class="textarea mono" data-m="args" rows="2" spellcheck="false">${esc((s.args || []).join('\n'))}</textarea></div>
    <div class="field mcp-stdio"><label>Environment, NAME=value per line</label><textarea class="textarea mono" data-m="env" rows="2" spellcheck="false">${esc(Object.entries(s.env || {}).map(([a, b]) => `${a}=${b}`).join('\n'))}</textarea><span class="hint">Write \${NAME} for a secret kept in System, Secrets.</span></div>
    <div class="field mcp-http"><label>Address</label><input class="input mono" data-m="url" value="${esc(s.url || '')}" placeholder="https://example.com/mcp" spellcheck="false" autocomplete="off"></div>
    <div class="field mcp-http"><label>Headers, Name=value per line</label><textarea class="textarea mono" data-m="headers" rows="2" spellcheck="false">${esc(Object.entries(s.headers || {}).map(([a, b]) => `${a}=${b}`).join('\n'))}</textarea><span class="hint">For example Authorization=Bearer \${GITHUB_TOKEN}, with the token in System, Secrets.</span></div>
    <div class="grid-3 stack-sm">
      <div class="field"><label>Tool calls</label><select class="select" data-m="approve"><option value="ask"${o('ask', s.approve || 'ask')}>Ask each time</option><option value="readonly"${o('readonly', s.approve)}>Read-only ones run, others ask</option><option value="auto"${o('auto', s.approve)}>Run without asking</option></select></div>
      <div class="field"><label>Who may use it</label><select class="select" data-m="users"><option value=""${o('', s.users ? '1' : '')}>Admins</option><option value="1"${o('1', s.users ? '1' : '')}>Everyone</option></select></div>
      <div class="field"><label>Starts</label><select class="select" data-m="preload"><option value=""${o('', s.preload ? '1' : '')}>On first use</option><option value="1"${o('1', s.preload ? '1' : '')}>With AI Hub</option></select></div>
    </div>
    <button class="btn btn-sm btn-ghost" type="button" data-mcp-del>${icon('trash')}Remove this server</button>
  </div>`;
}
function readMCP(card, v) {
  const all = mcpServers(v), out = {};
  const kv = (txt, what) => { const o = {}; for (const line of txt.split('\n')) { const s = line.trim(); if (!s) continue; const i = s.indexOf('='); if (i < 1) throw new Error(`${what}: write one Name=value per line`); o[s.slice(0, i).trim()] = s.slice(i + 1).trim(); } return o; };
  for (const row of card.querySelectorAll('.mcp-ed')) {
    const q = m => row.querySelector(`[data-m="${m}"]`).value.trim(), id = q('id');
    if (!id) throw new Error('Give every MCP server a name');
    if (out[id]) throw new Error(`Two MCP servers are called ${id}`);
    const s = deepCopy(all[row.dataset.orig] || {}), kind = q('kind');
    if ((s.url ? 'http' : 'stdio') !== kind) delete s.type;
    if (kind === 'http') {
      s.url = q('url'); s.headers = kv(row.querySelector('[data-m="headers"]').value, `${id} headers`);
      delete s.command; delete s.args; delete s.env; delete s.cwd;
      if (!s.url) throw new Error(`${id}: give its address`);
    } else {
      s.command = q('command'); s.args = row.querySelector('[data-m="args"]').value.split('\n').map(x => x.trim()).filter(Boolean);
      s.env = kv(row.querySelector('[data-m="env"]').value, `${id} environment`);
      delete s.url; delete s.headers;
      if (!s.command) throw new Error(`${id}: give the program to run`);
    }
    s.approve = q('approve'); s.users = q('users') === '1'; s.preload = q('preload') === '1';
    out[id] = s;
  }
  return { servers: out };
}

/* Secrets: names only; the values never come back from the server. */
function secretsHtml() {
  const names = SECT.secrets || [];
  return `<div class="secret-list">${names.map(n => `<div class="secret-row"><span class="mono">${esc(n)}</span><span class="hint">set</span><button class="btn btn-sm btn-ghost" type="button" data-secret-del="${esc(n)}">${icon('trash')}Remove</button></div>`).join('')}</div>
    <div class="secret-add"><input class="input mono" data-secret-name placeholder="NAME, e.g. GITHUB_TOKEN" spellcheck="false" autocomplete="off" aria-label="Secret name"><input class="input mono" data-secret-value type="password" placeholder="Value" autocomplete="new-password" aria-label="Secret value"><button class="btn" type="button" data-secret-add>${icon('key')}Save secret</button></div>
    <span class="hint">MCP servers use them as \${NAME} in their settings; SEARXNG_SECRET is SearXNG's, made by Start with Docker. They are kept in secrets.json next to config.yaml, only for AI Hub's user, and never shown again or exported.</span>`;
}

const presetOpts = kind => ((SECT.presets || {})[kind] || []).map(p => [p.name, p.label === p.name ? p.name : `${p.label} (${p.name})`]);
/* CARDS: every card, where it goes and what it edits. on is the key of the
   card's switch; it saves at once when flipped. */
const CARDS = [
  { id: 'docs', box: 'ed-addons', sec: 'docs', on: 'enabled', title: 'Documents (Docs projects)', desc: 'Projects of documents to chat with: answers quote the passage they come from.',
    fields: [
      { k: 'embedder', t: 'select', label: 'Search by meaning with', opts: () => [['', 'Keywords only (no model)'], ...presetOpts('docs_embed')], hint: 'A small model that finds passages by what they mean, not only by their words.' },
      { k: 'reranker', t: 'select', label: 'Order results with', opts: () => [['', 'No reranker'], ...presetOpts('docs_rerank')] },
      { k: 'gpu', t: 'select', num: true, label: 'GPU for these models', opts: () => [['', 'The first one'], ...gpuChoices().map(i => [i, `GPU ${i}`])] },
      { k: 'users', t: 'tri', label: 'Family members may use Docs', dflt: 'Yes (default)', yes: 'Yes', no: 'No, admins only' },
      { k: 'max_project_mb', t: 'num', label: 'Largest project (MB)', zeroBlank: true, ph: 'default' },
      { k: 'max_user_mb', t: 'num', label: 'Space per person (MB)', zeroBlank: true, ph: 'no limit' },
    ] },
  { id: 'tika', box: 'ed-addons', sec: 'tika', on: 'enabled', title: 'Apache Tika', desc: 'Reads old Word and PowerPoint files, email, EPUB, archives and scans for every model.',
    custom: () => serviceHtml('tika'),
    fields: [{ k: 'url', t: 'text', label: 'Tika address', mono: true, ph: 'http://127.0.0.1:9998', hint: 'Tika is a separate server; start it with Docker below, or give the address of your own.' }, { k: 'timeout', t: 'dur', label: 'Longest wait for one document' }] },
  { id: 'image_recognition', box: 'ed-addons', sec: 'image_recognition', on: 'enabled', title: 'Image reader', desc: 'Describes attached pictures for models that can\'t see, so every model can talk about them.',
    fields: [{ k: 'model', t: 'select', label: 'Model', opts: () => [['', 'Default (Qwen3.5-4B)'], ...presetOpts('image_reader')] }, { k: 'gpu_ids', t: 'gpus', label: 'GPU', hint: 'About 4.5 GB of VRAM for the default model.' }] },
  { id: 'prompt_enhancer', box: 'ed-addons', sec: 'prompt_enhancer', on: 'enabled', title: 'Prompt enhancer', desc: 'An Enhance button that turns a few words into a detailed picture description.',
    fields: [{ k: 'model', t: 'text', label: 'Model', mono: true, ph: 'the image reader\'s (no extra VRAM)', hint: 'Leave empty to use the image reader\'s model; then the image reader must be on too.' }, { k: 'gpu_ids', t: 'gpus', label: 'GPU (only with a model of its own)' }] },
  { id: 'image_generation', box: 'ed-addons', sec: 'image_generation', on: 'enabled', title: 'Image generation', desc: 'Picking an image model in the chat turns each message into a picture.',
    fields: [{ k: 'server_bin', t: 'path', prog: 'sd-server', label: 'stable-diffusion.cpp server (sd-server)', ph: '/opt/stable-diffusion.cpp/build/bin/sd-server', hint: 'Build <a href="https://github.com/leejet/stable-diffusion.cpp" target="_blank" rel="noopener">stable-diffusion.cpp</a> for your GPUs first.' },
      { k: 'load', t: 'select', label: 'Load', opts: [['', 'Always on'], ['on_demand', 'When a picture is asked for']] }, { k: 'lora_dir', t: 'text', mono: true, label: 'Your own LoRAs folder (optional)', ph: '/srv/loras' }],
    custom: v => presetsHtml('image_generation', v) },
  { id: 'text_to_speech', box: 'ed-addons', sec: 'text_to_speech', on: 'enabled', title: 'Read aloud', desc: 'A play button under each reply reads it aloud.',
    fields: [{ k: 'server_bin', t: 'path', prog: 'audiocpp_server', label: 'audio.cpp server (only for ming3-tts)', ph: '/opt/audio.cpp/build/linux-hip-release/bin/audiocpp_server', hint: 'lfm3-audio and qwen3-tts run in llama-server and need nothing else.' }],
    custom: v => presetsHtml('text_to_speech', v) },
  { id: 'web_search', box: 'ed-web', sec: 'web_tools', on: 'search.enabled', title: 'Web search', desc: 'The chat\'s Web switch: the model searches the web through SearXNG while it answers, and cites the pages.',
    fields: [{ k: 'search.url', t: 'text', mono: true, label: 'SearXNG address', ph: 'http://127.0.0.1:8888', hint: 'SearXNG is a search server that runs on this machine; start it with Docker below. Or give the address of your own (its settings.yml must allow the json format).' },
      { k: 'search.safe_search', t: 'select', label: 'Safe search', opts: [['', 'Moderate (default)'], ['off', 'Off'], ['moderate', 'Moderate'], ['strict', 'Strict']] },
      { k: 'search.users', t: 'tri', label: 'Family members may use it', dflt: 'Yes (default)', yes: 'Yes', no: 'No, admins only' }],
    custom: () => serviceHtml('searxng') },
  { id: 'web_fetch', box: 'ed-web', sec: 'web_tools', on: 'fetch.enabled', title: 'Read pages', desc: 'Lets the model open a web page someone gives it, or one it found.',
    fields: [{ k: 'fetch.approve', t: 'select', label: 'Before a page is opened', opts: [['', 'Open it (default)'], ['auto', 'Open it'], ['ask', 'Ask first']] }, { k: 'fetch.users', t: 'tri', label: 'Family members may use it', dflt: 'Yes (default)', yes: 'Yes', no: 'No, admins only' },
      { k: 'fetch.allow_hosts', t: 'list', label: 'Private addresses it may open (one per line)', ph: 'wiki.lan\n192.168.1.20', hint: 'Normally only the public web. Changing this asks for your password.' }] },
  { id: 'crawl_browser', box: 'ed-web', sec: 'crawler', on: 'browser.enabled', title: 'Browser for pages that need one', desc: 'Reads pages that show nothing without JavaScript, or stop plain readers, in a headless Chrome on this machine. Off by default; turning it on asks for your password.',
    custom: () => crawlStatusHtml(),
    fields: [{ k: 'browser.mode', t: 'select', label: 'Use the browser', opts: [['', 'Only when a page needs it (default)'], ['auto', 'Only when a page needs it'], ['always', 'For every page']] },
      { k: 'browser.chrome_path', t: 'path', prog: 'chrome', label: 'Chrome or Chromium', ph: 'found by itself', hint: 'Install Google Chrome (or Chromium) on this machine. Changing this asks for your password.' },
      { k: 'browser.pool_size', t: 'num', label: 'Browsers at once', zeroBlank: true, ph: '1', hint: 'Each takes a few hundred MB of memory while it runs.' },
      { k: 'browser.idle_stop', t: 'dur', label: 'Stop it after this long unused', ph: '5m' },
      { k: 'browser.timeout', t: 'dur', label: 'Longest wait for one page', ph: '30s' },
      { k: 'browser.regular_browser', t: 'switch', adv: true, label: 'Look like a regular browser', hint: 'Off, the browser says it is an automated Chrome, which many sites block. On, it hides that and poses as an ordinary PC: some sites\' terms forbid it. Asks for your password.' },
      { k: 'browser.google_referer', t: 'switch', adv: true, label: 'Say pages were opened from Google', hint: 'Part of looking like a regular visitor. Asks for your password.' },
      { k: 'browser.soft_retry', t: 'switch', adv: true, label: 'Try a blocked page once more, as a new visitor' },
      { k: 'browser.user_agent', t: 'text', adv: true, mono: true, label: 'User-Agent', ph: 'the browser\'s own', hint: 'Replaces what the browser says it is. Asks for your password.' },
      { k: 'browser.chrome_version', t: 'text', adv: true, mono: true, label: 'Chrome version to claim', ph: '147.0.0.0', hint: 'Only for the regular-browser profiles, until the real version is known.' },
      { k: 'browser.text_mode', t: 'switch', adv: true, label: 'Don\'t load pictures, fonts and media', hint: 'Faster, but some pages lay out differently.' },
      { k: 'browser.scroll', t: 'tri', adv: true, label: 'Scroll pages to load more', dflt: 'Yes (default)', yes: 'Yes', no: 'No' },
      { k: 'browser.scroll_budget', t: 'dur', adv: true, label: 'Longest scroll', ph: '2s' },
      { k: 'browser.stable_wait_max', t: 'dur', adv: true, label: 'Longest wait for a page to settle', ph: '4s' },
      { k: 'browser.remove_overlays', t: 'tri', adv: true, label: 'Remove cookie banners and pop-ups', dflt: 'Yes (default)', yes: 'Yes', no: 'No', hint: 'Removes them without clicking, so nothing is accepted on your behalf.' },
      { k: 'browser.block_trackers', t: 'tri', adv: true, label: 'Don\'t load ads and trackers', dflt: 'Yes (default)', yes: 'Yes', no: 'No' },
      { k: 'browser.hide_canvas', t: 'switch', adv: true, label: 'Add noise to canvas images', hint: 'Sites use canvas drawings to recognise a browser.' },
      { k: 'browser.max_html_bytes', t: 'size', adv: true, label: 'Largest page HTML', ph: '5MB' },
      { k: 'browser.ignore_tls_errors', t: 'switch', adv: true, label: 'Open pages whose certificate doesn\'t check out', hint: 'Such a page may not be the site it claims to be. Asks for your password.' },
      { k: 'browser.no_sandbox', t: 'switch', adv: true, label: 'Run Chrome without its sandbox', hint: 'Only where Chrome can\'t start its sandbox (some containers). Asks for your password.' }] },
  { id: 'crawl_sites', box: 'ed-web', sec: 'crawler', on: 'sites.enabled', title: 'Answers from site APIs', desc: 'Scholarly articles (DOI links, ScienceDirect, ResearchGate) from Crossref, OpenAlex and Semantic Scholar, and Stack Exchange questions from its API: sites that block readers. Off by default; asks for your password.',
    fields: [{ k: 'sites.youtube', t: 'switch', label: 'YouTube videos: title, description and transcript', hint: 'Uses YouTube\'s own player API, which isn\'t official and changes now and then; a failure reads the page instead. Asks for your password.' },
      { k: 'sites.contact_email', t: 'text', label: 'Contact email for Crossref and OpenAlex (optional)', ph: 'you@example.com', hint: 'With one they answer faster. Optional keys go in Secrets: OPENALEX_KEY, SEMANTIC_SCHOLAR_KEY, STACKEXCHANGE_KEY.' }] },
  { id: 'crawl_api', box: 'ed-web', sec: 'crawler', on: 'api.enabled', title: 'Crawl API for apps', desc: 'An API at /v1/crawl/ that reads pages for apps (scrape, screenshot, sessions, health), for apps with an API key. Needs the browser. Off by default; asks for your password.',
    fields: [{ k: 'api.allow_js', t: 'switch', label: 'Let apps run their own JavaScript in pages', hint: 'Asks for your password.' },
      { k: 'api.sessions', t: 'switch', label: 'Let apps keep a page open between calls', hint: 'Each open page holds a browser. Asks for your password.' },
      { k: 'api.max_sessions', t: 'num', label: 'Open pages at most', zeroBlank: true, ph: 'browsers less one' },
      { k: 'api.default_timeout', t: 'dur', label: 'Timeout when a request gives none', ph: '30s' },
      { k: 'api.max_timeout', t: 'dur', label: 'Longest timeout a request may ask for', ph: '120s' }] },
  { id: 'crawl_net', box: 'ed-web', sec: 'crawler', title: 'Crawler network', desc: 'How page reading and the browser go out to the web.',
    fields: [{ k: 'host_rps', t: 'dec', label: 'Requests a second to one site', ph: '1' },
      { k: 'host_burst', t: 'num', label: 'Requests at once after a pause', zeroBlank: true, ph: '1' },
      { k: 'host_inflight', t: 'num', label: 'Requests open to one site', zeroBlank: true, ph: '2' },
      { k: 'cache_ttl', t: 'dur', label: 'Keep a read page for', ph: '30m' },
      { k: 'url_rewrites', t: 'tri', adv: true, label: 'Read Reddit threads from Reddit\'s JSON', dflt: 'Yes (default)', yes: 'Yes', no: 'No' },
      { k: 'max_extract_bytes', t: 'size', adv: true, label: 'Largest page the reader works through', ph: '2MB' },
      { k: 'max_content_bytes', t: 'size', adv: true, label: 'Most text kept of one page', ph: '2MB' },
      { k: 'dns_over_https', t: 'switch', adv: true, label: 'Look names up with DNS over HTTPS (Cloudflare)', hint: 'Asks for your password.' },
      { k: 'proxy_url', t: 'text', adv: true, mono: true, label: 'Send the browser and site APIs through a proxy', ph: 'http://proxy.lan:3128', hint: 'AI Hub still checks every address first. Asks for your password.' }] },
  { id: 'network', box: 'ed-net', sec: 'network', title: 'Where AI Hub answers', desc: 'Its port, and the names and web pages allowed to reach it.',
    fields: [{ k: 'manager_port', t: 'num', label: 'Port', hint: 'After the restart, open AI Hub on the new port; this page moves there by itself.' },
      { k: 'allowed_hosts', t: 'list', label: 'More names for this machine (one per line)', ph: 'ai.home.lan', hint: 'Its IP addresses, localhost and its own name always work. Changing this asks for your password.' },
      { k: 'cors_origins', t: 'list', label: 'Web pages allowed to call /v1 (one per line)', ph: 'http://app.lan:3000', hint: 'Apps that aren\'t web pages don\'t need this. Changing it asks for your password.' }] },
  { id: 'public_api', box: 'ed-net', sec: 'public_api', on: 'tailscale_funnel', title: 'Open the API to the internet', desc: 'Tailscale Funnel gives /v1, and only /v1, an https address anyone with a key can use.',
    fields: [{ k: 'tailscale_bin', t: 'path', prog: 'tailscale', label: 'Tailscale', ph: 'tailscale' }, { k: 'max_concurrent', t: 'num', label: 'Requests from the internet at once', zeroBlank: true, ph: 'default' }, { k: 'https_port', t: 'num', label: 'HTTPS port', zeroBlank: true, ph: '443' }] },
  { id: 'mcp', box: 'ed-mcp', sec: 'mcp', title: 'Servers', desc: 'Programs and services whose tools the chat can use. Adding or changing one asks for your password.',
    custom: v => `<div class="mcp-eds" data-k="servers" data-t="mcp">${Object.entries(mcpServers(v)).map(([id, s]) => mcpEdRow(id, s)).join('')}</div><button class="btn btn-sm" type="button" data-mcp-add>${icon('plus')}Add a server</button>` },
  { id: 'programs', box: 'ed-system', sec: 'programs', title: 'Programs', desc: 'llama.cpp\'s server, which runs every model. Changing it asks for your password.',
    fields: [{ k: 'server_bin', t: 'path', prog: 'llama-server', label: 'llama-server' }, { k: 'model_dirs', t: 'list', label: 'More folders with model files (one per line)', ph: '/srv/models' }] },
  { id: 'cloud', box: 'ed-system', sec: 'cloud', on: 'enabled', onDefault: true, title: 'Tokenetic AI Cloud', desc: 'The cloud button and cloud models in the chat. The key is set in the cloud button\'s panel.',
    fields: [{ k: 'base_url', t: 'text', mono: true, label: 'Address', ph: 'https://api.tokenetic.ai/v1 (default)', hint: 'Only for a different OpenAI-compatible service. Changing it asks for your password.' }, { k: 'max_concurrent', t: 'num', label: 'Cloud requests at once', zeroBlank: true, ph: 'default' }] },
  { id: 'secrets', box: 'ed-system', title: 'Secrets', desc: 'Keys and tokens for MCP servers and web search.', custom: () => secretsHtml(), noSave: true },
  { id: 'health', box: 'ed-system', sec: 'health', title: 'Health checks', desc: 'When a model that stops answering counts as unhealthy.',
    fields: [{ k: 'health_check_timeout', t: 'dur', label: 'Longest wait for one check' }, { k: 'unhealthy_after', t: 'num', label: 'Failed checks in a row', zeroBlank: true, ph: 'default' }] },
];
const cardDef = id => CARDS.find(c => c.id === id);

/* The crawler's browser (GET /api/webtools' crawler): found or not, running. */
let CRAWLST = null;
function crawlStatusHtml() {
  const st = CRAWLST;
  if (!st) return '<div class="hint" data-crawlst>Checking the browser…</div>';
  const parts = [];
  if (st.browser) parts.push(st.running ? `${st.running} running` : 'not running now (starts when a page needs it)');
  if (st.chrome) parts.push(`<span class="mono">${esc(st.chrome)}</span>${st.version ? ' ' + esc(st.version) : ''}`);
  const err = st.last_error ? `<div class="crawl-err">${esc(st.last_error)}</div>` : '';
  const found = (SECT && SECT.programs && SECT.programs.chrome) || st.chrome;
  const dl = !found ? `<div class="crawl-dl"><button class="btn btn-sm" type="button" data-chrome-dl>${icon('download')}Download Chrome for Testing</button><span class="hint">No Chrome on this machine. This fetches Google's official build for automated browsing (about 100 MB) and uses it; it asks for your password.</span></div>`
    : st.downloaded ? `<div class="crawl-dl"><button class="btn btn-sm" type="button" data-chrome-dl>${icon('download')}Update Chrome for Testing</button><span class="hint">A downloaded Chrome doesn't update by itself: fetch the current one now and then for its security fixes.</span></div>` : '';
  return `<div class="hint" data-crawlst>${st.browser ? 'Browser: ' + parts.join(' · ') : 'The browser is off. After turning it on, restart AI Hub.'}${err}</div>${dl}`;
}
async function loadCrawlStatus() {
  if (!admin()) return;
  try { CRAWLST = (await api('/api/webtools')).crawler || {}; } catch (_) { return; }
  const el = $('[data-crawlst]'); if (el) el.outerHTML = crawlStatusHtml();
}

/* Services in Docker (GET /api/services): Apache Tika and SearXNG, started
   and stopped from their cards. A start downloads the image the first time,
   so it runs in the background and the page follows it. */
let SVCS = null, svcTimer = null, svcBusy = new Set();
function serviceHtml(name) {
  const v = SVCS && SVCS.services && SVCS.services[name];
  if (!v) return `<div class="svc" data-svc="${name}"><span class="hint">Checking Docker…</span></div>`;
  const job = v.job, running = job && job.running;
  let state, btn = '';
  if (!SVCS.docker) state = `Docker isn't installed. <a href="https://docs.docker.com/get-started/get-docker/" target="_blank" rel="noopener">Get Docker</a>, or run ${esc(v.label)} yourself and set its address above.`;
  else if (running) state = `${esc(job.step)}…`;
  else if (SVCS.docker_error) state = esc(SVCS.docker_error);
  else if (v.state === 'running') { state = `Running at <span class="mono">${esc(v.url)}</span>.`; btn = `<button class="btn btn-sm" type="button" data-svc-act="stop">${icon('stop')}Stop</button>`; }
  else { state = v.state === 'missing' ? `Downloads ${esc(v.label)} and runs it on this machine.` : `Stopped.`; btn = `<button class="btn btn-sm btn-primary" type="button" data-svc-act="start">${icon('power')}Start with Docker</button>`; }
  const done = job && !running && job.done ? (job.error ? `<div class="r-error" style="margin:0">${icon('alert', 'i i-sm')}<span>${esc(job.error)}</span></div>`
    : job.action === 'start' ? `<span class="hint ok">${esc(job.step)}</span>` : '') : '';
  return `<div class="svc" data-svc="${name}"><div class="svc-row">${icon('server', 'i')}<div class="svc-text"><b>Run it with Docker</b><span>${state}</span></div>${btn}</div>${done}${running && job.output ? `<pre class="svc-log">${esc(job.output)}</pre>` : ''}</div>`;
}
function renderServices() { for (const el of $$('.svc[data-svc]')) el.outerHTML = serviceHtml(el.dataset.svc); }
async function loadServices() {
  if (!admin()) return;
  clearTimeout(svcTimer);
  try { SVCS = await api('/api/services'); } catch (_) { return; }
  renderServices();
  const busy = new Set(Object.entries(SVCS.services || {}).filter(([, v]) => v.job && v.job.running).map(([k]) => k));
  const finished = [...svcBusy].filter(k => !busy.has(k));
  svcBusy = busy;
  if (busy.size) svcTimer = setTimeout(loadServices, 2000);
  if (finished.length) { await loadSections(); refresh(); } // a start turned its feature on
}

function cardHtml(c) {
  const v = c.sec ? SECT.sections[c.sec] || {} : {}, raw = c.on ? getPath(v, c.on) : true, en = c.on ? (raw == null ? !!c.onDefault : !!raw) : true;
  return `<div class="addon${c.on ? (en ? ' on' : '') : ' plain'}" data-card="${c.id}">
    <div class="addon-head">${c.on ? `<label class="switch"><input type="checkbox" data-switch${en ? ' checked' : ''} aria-label="${esc(c.title)}"><span></span></label>` : ''}<div class="addon-title"><b>${c.title}</b><span>${c.desc}</span></div></div>
    <div class="addon-body">${(c.fields || []).map(f => f.adv ? `<div class="adv">${fieldHtml(f, v)}</div>` : fieldHtml(f, v)).join('')}${c.custom ? c.custom(v) : ''}${c.noSave ? '' : `<div class="addon-foot"><button class="btn btn-primary btn-sm" type="button" data-save>${icon('check')}Save</button><span class="note" data-note></span></div>`}</div>
  </div>`;
}
function renderSectionEditors() {
  if (!SECT || !admin()) return;
  const boxes = {};
  for (const c of CARDS) (boxes[c.box] = boxes[c.box] || []).push(cardHtml(c));
  for (const [box, html] of Object.entries(boxes)) { const el = $('#' + box); if (el) el.innerHTML = html.join(''); }
  renderRestartBar();
}
function rerenderCard(id) { const el = $(`[data-card="${id}"]`), c = cardDef(id); if (el && c) el.outerHTML = cardHtml(c); }
async function loadSections() {
  if (!admin()) return;
  try { SECT = await api('/api/config/sections'); } catch (_) { return; }
  renderSectionEditors();
  if (!SVCS) loadServices();
}

/* askPassword asks for the admin's password again; null when they don't. */
var pwAsk = null; // var: closeDrawer, defined earlier, clears it
function askPassword(reason) {
  return new Promise(res => {
    if (pwAsk) pwAsk(null);
    pwAsk = res;
    $('#cpw-reason').textContent = reason.replace(/^Confirm with your password: /, '');
    $('#cpw-input').value = ''; $('#cpw-user').value = (ME.user && ME.user.name) || '';
    openDrawer('#cpw-drawer');
  });
}
$('#cpw-form').addEventListener('submit', e => {
  e.preventDefault();
  const r = pwAsk, pw = $('#cpw-input').value; pwAsk = null; closeDrawer(); if (r) r(pw || null);
});
/* withPassword sends a change; when AI Hub answers 428 it asks for the
   admin's password and sends it again with it. */
async function withPassword(send) {
  try { return await send(); } catch (e) {
    if (e.status !== 428) throw e;
    const pw = await askPassword(e.message);
    if (!pw) throw new Error('Not saved: this change needs your password.');
    return await send(pw);
  }
}
function putSection(sec, value) {
  return withPassword(password => api(`/api/config/sections/${sec}`, { method: 'PUT', body: password ? { value, password } : { value } }));
}
async function saveCard(card, { onOnly } = {}) {
  const c = cardDef(card.dataset.card), note = card.querySelector('[data-note]'), btn = card.querySelector('[data-save]');
  const say = (txt, cls) => { if (note) { note.textContent = txt; note.className = 'note' + (cls ? ' ' + cls : ''); } else if (cls === 'bad') toast(txt, true); };
  let v;
  try {
    v = deepCopy(SECT.sections[c.sec]);
    if (c.on) setPath(v, c.on, card.querySelector('[data-switch]').checked);
    if (!onOnly) {
      readCard(card, v);
      if (c.id === 'image_generation' || c.id === 'text_to_speech') readPresets(card, v);
      if (c.id === 'mcp') v = readMCP(card, v);
    }
  } catch (e) { say(e.message, 'bad'); return false; }
  if (btn) btn.disabled = true; say('Saving…');
  try {
    const r = await putSection(c.sec, v);
    SECT.sections[c.sec] = v; if (r && r.restart_needed != null) SECT.restart_needed = r.restart_needed;
    try { SECT = await api('/api/config/sections'); } catch (_) {}
    for (const other of CARDS) if (other.sec === c.sec) rerenderCard(other.id);
    const fresh = $(`[data-card="${c.id}"] [data-note]`); if (fresh) { fresh.textContent = 'Saved. Restart AI Hub to apply it.'; fresh.className = 'note ok'; }
    renderRestartBar();
    return true;
  } catch (e) { say(e.message, 'bad'); return false; } finally { if (btn) btn.disabled = false; }
}
$('#set-form').addEventListener('click', async e => {
  const card = e.target.closest('[data-card]'); if (!card) return;
  const use = e.target.closest('[data-usefound]');
  if (use) { const inp = use.closest('.field').querySelector('input'); inp.value = use.dataset.usefound; inp.dispatchEvent(new Event('input', { bubbles: true })); use.remove(); return; }
  if (e.target.closest('[data-save]')) return saveCard(card);
  const dl = e.target.closest('[data-chrome-dl]');
  if (dl) {
    dl.disabled = true; dl.textContent = 'Downloading…';
    try {
      const d = await withPassword(password => api('/api/crawler/chrome', { method: 'POST', body: password ? { password } : {} }));
      toast(`Chrome ${d.version} downloaded. Restart AI Hub to use it.`);
      await loadSections(); refresh(); loadCrawlStatus();
    } catch (er) { toastErr("Chrome wasn't downloaded", er); dl.disabled = false; dl.textContent = 'Try the download again'; }
    return;
  }
  if (e.target.closest('[data-mcp-add]')) { card.querySelector('.mcp-eds').insertAdjacentHTML('beforeend', mcpEdRow('', {})); const ins = card.querySelectorAll('.mcp-ed [data-m="id"]'); ins[ins.length - 1].focus(); return; }
  const del = e.target.closest('[data-mcp-del]'); if (del) { del.closest('.mcp-ed').remove(); return; }
  const sa = e.target.closest('[data-svc-act]');
  if (sa) {
    const name = sa.closest('[data-svc]').dataset.svc; sa.disabled = true;
    try { await api(`/api/services/${name}/${sa.dataset.svcAct}`, { method: 'POST' }); } catch (er) { toastErr("Docker didn't start it", er); }
    svcBusy.add(name); loadServices();
    return;
  }
  const sd = e.target.closest('[data-secret-del]');
  if (sd) {
    try { const r = await api('/api/config/secrets', { method: 'PUT', body: { name: sd.dataset.secretDel, value: '' } }); SECT.secrets = r.secrets; SECT.restart_needed = r.restart_needed; rerenderCard('secrets'); rerenderCard('web_search'); renderRestartBar(); }
    catch (er) { toastErr("The secret wasn't removed", er); }
    return;
  }
  if (e.target.closest('[data-secret-add]')) {
    const n = card.querySelector('[data-secret-name]').value.trim(), val = card.querySelector('[data-secret-value]').value;
    if (!n || !val) return toast('Enter a name and a value', true);
    try { const r = await api('/api/config/secrets', { method: 'PUT', body: { name: n, value: val } }); SECT.secrets = r.secrets; SECT.restart_needed = r.restart_needed; rerenderCard('secrets'); rerenderCard('web_search'); renderRestartBar(); toast(`${n} saved`); }
    catch (er) { toastErr("The secret wasn't saved", er); }
  }
});
$('#set-form').addEventListener('change', async e => {
  const card = e.target.closest('[data-card]'); if (!card) return;
  const sw = e.target.closest('[data-switch]');
  if (sw) {
    // A card's switch saves at once. Turned on, it opens the card; if it can't
    // be saved yet (an address or a program is missing), it stays open with
    // the reason, to fill in and Save.
    card.classList.toggle('on', sw.checked);
    const ok = await saveCard(card, { onOnly: true });
    if (!ok && !sw.checked) { sw.checked = true; card.classList.add('on'); }
    if (!ok && sw.checked) { const n = card.querySelector('[data-note]'); if (n) n.textContent += '. Fill it in above and press Save.'; const f = card.querySelector('.addon-body input:not([type=checkbox]), .addon-body select'); if (f) f.focus(); }
    return;
  }
  const kind = e.target.closest('[data-m="kind"]'); if (kind) kind.closest('.mcp-ed').dataset.kind = kind.value;
});

/* The restart bar, and restarting: AI Hub stops the models and starts again;
   the page waits for the new one (another boot id), on a new port if the
   network section moved it. */
/* Settings, About: which build this is (from the admin's status). */
function renderAbout() {
  const b = S.status && S.status.build, el = $('#about-build'); if (!el) return;
  if (!b) { el.textContent = ''; return; }
  const ver = b.version && b.version !== 'dev' ? `Version ${b.version}` : 'Development build';
  const commit = b.revision ? `${b.revision.slice(0, 7)}${b.modified ? ' with local changes' : ''}${b.time ? `, ${new Date(b.time).toLocaleDateString([], { day: 'numeric', month: 'long', year: 'numeric' })}` : ''}` : '';
  el.textContent = [ver, commit, b.go].filter(Boolean).join(' · ');
}
/* A new version is out: a bar for admins (red for a security fix), hidden
   per version with Hide; and About's switch, which applies at once. */
function renderUpdate() {
  const u = admin() && S.status && S.status.update, bar = $('#update-bar'); if (!bar) return;
  const n = u && u.on && u.newer, hidden = n && pref('aihub-update-hidden') === n.latest;
  bar.hidden = !n || hidden;
  if (n && !hidden) {
    bar.classList.toggle('security', !!n.security);
    const cur = S.status.build && S.status.build.version;
    $('#update-bar-text').innerHTML = n.security
      ? `<b>AI Hub ${esc(n.latest)} fixes a security problem.</b> Please update soon${cur ? ` (this is ${esc(cur)})` : ''}.`
      : `<b>AI Hub ${esc(n.latest)} is out.</b>${cur ? ` This is ${esc(cur)}.` : ''} To update, run the installer again.`;
    const a = $('#update-notes'); a.hidden = !n.url; if (n.url) a.href = n.url;
  }
  const sw = $('#update-check'), hint = $('#update-check-hint'); if (!sw || !u) return;
  if (document.activeElement !== sw) sw.checked = !!u.on;
  sw.disabled = !u.release;
  hint.textContent = !u.release ? "This is a development build, so there's no version to compare."
    : !u.on ? 'Off: AI Hub never asks GitHub.'
    : u.error ? `Couldn't reach GitHub last time (${u.error}). It tries again tomorrow.`
    : u.checked && !u.checked.startsWith('0001') ? `Checked ${new Date(u.checked).toLocaleString([], { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })}${n ? `: ${n.latest} is out` : ': this is the newest version'}.`
    : 'Once a day, AI Hub asks GitHub for its newest version. Only the version number is sent.';
}
$('#update-hide').addEventListener('click', () => {
  const n = S.status && S.status.update && S.status.update.newer; if (n) pref('aihub-update-hidden', n.latest);
  $('#update-bar').hidden = true;
});
$('#update-check').addEventListener('change', async e => {
  const on = e.target.checked;
  try {
    await api('/api/settings', { method: 'PUT', body: { updates: { check: on } } });
    if (S.status && S.status.update) S.status.update.on = on;
    toast(on ? 'AI Hub will tell you when a new version is out' : 'AI Hub no longer asks GitHub for new versions');
  } catch (err) { e.target.checked = !on; toastErr("The setting wasn't saved", err); }
  renderUpdate();
});
/* Settings → Backup: download one now (asks for the password; the server
   gives a one-time link the browser downloads, so a big file never sits in
   the page), back up into the folder now, and the nightly backup. */
let BK = null;
const fmtWhen = t => new Date(t).toLocaleString([], { day: 'numeric', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit' });
async function loadBackup() {
  if (!admin()) return;
  try { BK = await api('/api/backup'); } catch (_) { return; }
  const s = BK.settings || {};
  if (document.activeElement !== $('#backup-on')) $('#backup-on').checked = !!s.enabled;
  $('#backup-dir').placeholder = BK.default_dir;
  if (!$('#backup-dir').matches(':focus')) $('#backup-dir').value = s.dir || '';
  if (!$('#backup-time').matches(':focus')) $('#backup-time').value = BK.time;
  if (!$('#backup-keep').matches(':focus')) $('#backup-keep').value = BK.keep;
  $('#backup-docs').checked = BK.docs_index;
  const l = BK.last, note = $('#backup-note');
  note.className = 'hint' + (l && l.error ? ' bad' : '');
  note.textContent = BK.running ? 'Backing up…' : l ? (l.error ? `The last backup failed (${fmtWhen(l.at)}): ${l.error}` : `Last backup ${fmtWhen(l.at)}: ${l.file} (${fmtBytes(l.size)})`) : '';
  $('#backup-on-hint').textContent = s.enabled ? `Every day at ${BK.time} into ${BK.dir}, keeping the newest ${BK.keep}.` : 'Into a folder on this machine, keeping the newest ones.';
  $('#backup-list').innerHTML = (BK.files || []).slice(0, 10).map(f => `<div class="row"><span class="mono">${esc(f.name)}</span><span>${esc(fmtBytes(f.size))}</span></div>`).join('');
  const r = BK.restore || {}, q = x => `"${String(x).replace(/(["\\$`])/g, '\\$1')}"`;
  const cmd = `ai-hub -config ${q(r.config)}${r.chat_db_flag ? ` -chat-db ${q(r.chat_db)}` : ''}`;
  $('#backup-restore').innerHTML = `<ol>
    <li>Stop AI Hub (Linux: <code>sudo systemctl stop ai-hub</code>).</li>
    <li>Check the file, which changes nothing: <code>${esc(cmd)} -restore-check FILE</code></li>
    <li>Restore it: <code>${esc(cmd)} -restore FILE</code>. On Linux run both as the service's user: <code>sudo -u ai-hub …</code>. The files that were there are kept, renamed <code>…before-restore-…</code>.</li>
    <li>Start AI Hub again, sign in, and check Settings → System (the programs) and the Models page: models download again.</li></ol>`;
}
function backupSettings() {
  const keep = parseInt($('#backup-keep').value, 10);
  return { enabled: $('#backup-on').checked, dir: $('#backup-dir').value.trim(), time: $('#backup-time').value || '', keep: Number.isFinite(keep) ? keep : 0, docs_index: $('#backup-docs').checked };
}
async function saveBackup() {
  const b = backupSettings();
  try {
    await withPassword(password => api('/api/settings', { method: 'PUT', body: password ? { backup: b, password } : { backup: b } }));
    toast(b.enabled ? `Backing up every night at ${b.time || '03:00'}` : 'Backup settings saved');
  } catch (e) { toastErr("The backup settings weren't saved", e); }
  loadBackup();
}
$('#backup-save').addEventListener('click', saveBackup);
$('#backup-on').addEventListener('change', saveBackup);
$('#backup-download').addEventListener('click', async () => {
  try {
    const r = await withPassword(password => api('/api/backup', { method: 'POST', body: password ? { password } : {} }));
    location.href = r.url;
    toast('The backup is being downloaded. It can take a while for many documents.');
  } catch (e) { toastErr("The backup didn't start", e); }
});
$('#backup-now').addEventListener('click', async () => {
  const b = $('#backup-now'); b.disabled = true; $('#backup-note').className = 'hint'; $('#backup-note').textContent = 'Backing up…';
  try { const r = await api('/api/backup/now', { method: 'POST' }); toast(`Backup saved: ${r.file}`); } catch (e) { toastErr("The backup wasn't made", e); }
  finally { b.disabled = false; loadBackup(); }
});
function renderRestartBar() {
  const need = admin() && ((SECT && SECT.restart_needed) || (S.status && S.status.restart_needed));
  $('#restart-bar').hidden = !need;
  const can = !SECT || SECT.can_restart !== false;
  $('#restart-btn').hidden = !can;
  $('#restart-bar-text').textContent = can ? 'Some changes apply after AI Hub restarts. Chats in progress stop.' : 'Restart AI Hub on the server to apply them.';
}
async function restartHub() {
  const net = SECT && SECT.sections && SECT.sections.network, port = String((net && net.manager_port) || (S.status && S.status.port) || location.port || 80);
  const here = location.port || (location.protocol === 'https:' ? '443' : '80'), moved = port !== here;
  try { await api('/api/restart', { method: 'POST' }); } catch (e) { return toastErr("AI Hub didn't restart", e); }
  $('#restarting').hidden = false;
  const old = ME.boot, target = moved ? `${location.protocol}//${location.hostname}:${port}` : location.origin, t0 = Date.now();
  while (Date.now() - t0 < 300000) {
    await sleep(1500);
    try {
      if (moved) { await fetch(`${target}/health`, { mode: 'no-cors', cache: 'no-store' }); location.href = `${target}/${location.hash}`; return; }
      const me = await fetch('/api/auth/me', { cache: 'no-store' }).then(r => r.json());
      if (me.boot && me.boot !== old) { location.reload(); return; }
    } catch (_) { /* still restarting */ }
  }
  $('#restarting-msg').textContent = "AI Hub hasn't come back after 5 minutes. Look at its log on the server.";
}
$('#restart-btn').addEventListener('click', async () => { if (await confirmDlg('Restart AI Hub?', 'Models stop and start again, and replies being written stop. It takes from a few seconds to a minute.', 'Restart')) restartHub(); });

/* Settings has Basic and Advanced: the technical sections show with the switch. */
function setAdvanced(on) { document.body.classList.toggle('show-adv', on); $('#adv-toggle').checked = on; pref('aihub-adv', on ? '1' : null); }
$('#adv-toggle').addEventListener('change', e => setAdvanced(e.target.checked));
setAdvanced(pref('aihub-adv') === '1');

/* ===== start ===== */
(async function init() {
  setTheme(document.documentElement.getAttribute('data-theme') || 'dark');
  setSidebar($('.app').classList.contains('sb-collapsed'), false);
  $('#kbd-b').textContent = MOD + 'B'; $('#kbd-new').textContent = isMac ? '⌘⇧O' : 'Ctrl+Shift+O'; $('#kbd-k').textContent = MOD + 'K';
  try { ME = await api('/api/auth/me'); } catch (e) { return showAuth(e.message); }
  if (ME.setup) return showSetup();
  if (ME.accounts && !ME.user) return showAuth();
  READY = true; applyRole();
  newDraft();
  await refresh();
  if (admin()) { loadConfigs(); pollDownload(); loadSettings(true); loadSections(); }
  go(location.hash.slice(1) || pref('aihub-page') || 'dashboard', false);
  if (ME.wizard) showWizard();
})();

/* ===== the setup steps after the first account (the wizard) =====
   A few phone-friendly steps: a model for this machine, accounts for the
   family, extras, and the address to give them. Every step can be skipped;
   closing the page brings them back until they're finished or skipped. */
const WIZ = { step: 0, cat: null, svc: null, bk: null, people: [], timer: 0 };
const WIZ_STEPS = 4;
function showWizard() {
  WIZ.step = 0; $('#wizard').hidden = false; document.body.classList.add('wizard-open');
  wizRender(); wizPoll();
}
async function wizEnd() {
  clearTimeout(WIZ.timer);
  try { await api('/api/setup/wizard', { method: 'POST', body: { done: true } }); } catch (_) {}
  ME.wizard = false; $('#wizard').hidden = true; document.body.classList.remove('wizard-open');
  // Extras turned on here apply after a restart: do it now.
  try { const st = await api('/api/config/sections'); SECT = st; if (st.restart_needed && st.can_restart !== false) return restartHub(); } catch (_) {}
  go('chat');
}
/* wizPoll follows a model's download and setup while the steps are open. */
async function wizPoll() {
  clearTimeout(WIZ.timer);
  if ($('#wizard').hidden) return;
  try { S.dl = await api('/api/models/download/status'); } catch (_) {}
  if (WIZ.step === 0) wizRender();
  if (S.dl && S.dl.active) WIZ.timer = setTimeout(wizPoll, 2000);
  else if (WIZ.wasActive) { WIZ.wasActive = false; WIZ.cat = null; loadConfigs(); if (WIZ.step === 0) wizLoad(); }
  if (S.dl && S.dl.active) WIZ.wasActive = true;
}
async function wizLoad() {
  try { WIZ.cat = await api('/api/catalog'); } catch (_) { WIZ.cat = { picks: [], models: [] }; }
  wizRender();
}
function wizJob() {
  const d = S.dl; if (!d || !d.status) return '';
  const logs = d.logs || [], last = logs[logs.length - 1] || '';
  let pct = '';
  for (let i = logs.length - 1; i >= 0; i--) { const m = logs[i].match(/(\d+)\/(\d+) MB \((\d+)%\)/); if (m) { pct = `${m[3]}% of ${fmtSize(+m[2])}`; break; } }
  if (d.active) return `<p class="hint">${esc(pct ? 'Downloading: ' + pct : last)}. You can go on with the next steps meanwhile.</p>`;
  if (d.status === 'done') return `<p class="hint">${esc(/ready/.test(last) ? 'Your model is ready.' : 'Downloaded.')}</p>`;
  if (d.status === 'failed') return `<p class="hint" style="color:var(--danger)">${esc(last)}</p>`;
  return '';
}
function wizModel() {
  const have = (S.configs || []).filter(c => !c.role);
  if (have.length) return `<p>You already have ${have.length === 1 ? 'a model' : 'models'}: ${have.map(c => `<b>${esc(c.label || c.name)}</b>`).join(', ')}.</p>${wizJob()}`;
  if (!WIZ.cat) { wizLoad(); return '<p class="hint">Looking at this machine…</p>'; }
  // The top three, best first: the admin picks one (or none).
  const picks = (WIZ.cat.picks || []).slice(0, 3);
  if (!picks.length) return '<p>No model in the list fits this machine. You can add one later on the Models page.</p>';
  const busy = S.dl && S.dl.active;
  const cards = picks.map((e, i) => { const h = recCard(e, i === 0); return busy ? h.replace('data-install=', 'disabled data-install=') : h; }).join('');
  return `<p>These models fit this machine, best first. Pick one: it downloads once, then everyone chats with it. The Models page lists more.</p>
    <div class="rec-list">${cards}</div>${wizJob()}`;
}
function wizFamily() {
  return `<p>Add an account for each person: they sign in with a name and password and only chat.</p>
    <form class="wiz-add" id="wiz-add">
      <div class="field"><label for="wiz-uname">Name</label><input class="input" id="wiz-uname" autocomplete="off" autocapitalize="none" spellcheck="false"></div>
      <div class="field"><label for="wiz-upw">Password</label><input class="input" id="wiz-upw" type="text" autocomplete="off" placeholder="At least 8 characters"></div>
      <button class="btn" type="submit">${icon('plus', 'i i-sm')}Add</button>
    </form>
    ${WIZ.people.length ? `<div class="wiz-people">${WIZ.people.map(p => `<div>${icon('user', 'i i-sm')} <b>${esc(p)}</b> added</div>`).join('')}</div>` : ''}
    ${inviteHtml('you add for them above')}`;
}
function wizExtras() {
  const sec = (SECT && SECT.sections) || {}, tts = sec.text_to_speech || {}, docs = sec.docs || {};
  const svc = WIZ.svc, sx = svc && svc.services && svc.services.searxng, upd = S.status && S.status.update, bk = WIZ.bk;
  const sw = (id, on, label, hint, dis) => `<div class="wiz-extra"><div><div class="label" id="${id}-l">${label}</div><div class="hint">${hint}</div></div><label class="switch"><input type="checkbox" id="${id}" aria-labelledby="${id}-l"${on ? ' checked' : ''}${dis ? ' disabled' : ''}><span></span></label></div>`;
  const web = !svc ? '<span class="hint">Checking for Docker…</span>'
    : sx && sx.state === 'running' ? '<span class="hint">On</span>'
    : svc.docker ? `<button class="btn btn-sm" type="button" id="wiz-web">${sx && sx.job ? 'Starting…' : 'Start web search'}</button>`
    : '<span class="hint">Needs Docker: see Settings → Web tools later</span>';
  return `<p>Turn on what your family will use. Each can be changed later in Settings.</p><div>
    <div class="wiz-extra"><div><div class="label">Web search</div><div class="hint">The AI looks things up on the web and says where it found them (SearXNG, in Docker).</div></div>${web}</div>
    ${sw('wiz-tts', tts.enabled, 'Read replies aloud', 'A voice model (LFM 3 Audio) reads replies aloud. Downloads about 2 GB and uses about 3 GB of graphics memory.')}
    ${sw('wiz-docs', docs.enabled, 'Documents', 'Projects of documents to ask about, with answers that point to the passage.')}
    ${sw('wiz-bk', bk && bk.settings && bk.settings.enabled, 'Back up every night', 'Accounts, chats, settings and documents, into a folder next to the settings, keeping the newest 7.')}
    ${upd && upd.release ? sw('wiz-upd', upd.on, 'Tell me when a new version is out', 'Once a day AI Hub asks GitHub; only the version number is sent.') : ''}
  </div>`;
}
function wizDone() {
  return `<p>That's it. Give your family the address, or let them scan the code.</p>${inviteHtml('you gave them')}
    <p class="hint">Settings has everything else; Settings → About can run these steps again.</p>`;
}
function wizRender() {
  const s = WIZ.step, titles = ['Welcome to AI Hub', 'Your family', 'Extras', 'Ready'];
  const body = [wizModel, wizFamily, wizExtras, wizDone][s]();
  const welcome = s === 0 ? '<span class="brand-mark"><svg><use href="#i-hub"/></svg></span>' : '';
  const lead = s === 0 ? '<p class="wiz-lead">A few steps get it ready for your family. First, a model for this machine.</p>' : '';
  $('#wiz-card').innerHTML = `<div class="wiz-steps" aria-hidden="true">${[0, 1, 2, 3].map(i => `<span class="${i <= s ? 'on' : ''}"></span>`).join('')}</div>
    <span class="wiz-count">Step ${s + 1} of ${WIZ_STEPS}</span>
    ${welcome}<h1 id="wiz-title">${titles[s]}</h1>${lead}${body}
    <div class="wiz-nav">${s ? '<button class="btn btn-ghost" type="button" data-wiz="back">Back</button>' : ''}<span class="grow"></span>
      ${s < WIZ_STEPS - 1 ? '<button class="btn btn-ghost" type="button" data-wiz="skip">Skip setup</button><button class="btn btn-primary" type="button" data-wiz="next">Next</button>' : '<button class="btn btn-primary" type="button" data-wiz="end">Open the chat</button>'}</div>
    <div class="wiz-foot">AI Hub by <a href="https://tokenetic.ai/" target="_blank" rel="noopener">Tokenetic AI · tokenetic.ai</a></div>`;
  if (s === 2 && !WIZ.svc) {
    Promise.all([api('/api/services').catch(() => ({ docker: false })), api('/api/backup').catch(() => null), SECT ? null : loadSections()])
      .then(([svc, bk]) => { WIZ.svc = svc; WIZ.bk = bk; if (WIZ.step === 2) wizRender(); });
  }
}
$('#wizard').addEventListener('click', async e => {
  const nav = e.target.closest('[data-wiz]');
  if (nav) {
    const a = nav.dataset.wiz;
    if (a === 'next') { WIZ.step++; WIZ.svc = null; wizRender(); }
    else if (a === 'back') { WIZ.step--; wizRender(); }
    else wizEnd();
    $('#wizard').scrollTop = 0;
    return;
  }
  const inst = e.target.closest('[data-install]');
  if (inst) {
    inst.disabled = true;
    try { const r = await api('/api/catalog/install', { method: 'POST', body: { id: inst.dataset.install, quant: inst.dataset.quant } }); toast(`Downloading ${r.model}`); WIZ.wasActive = true; wizPoll(); }
    catch (er) { inst.disabled = false; toastErr("Couldn't set it up", er); }
    return;
  }
  if (e.target.closest('#wiz-web')) {
    e.target.closest('#wiz-web').disabled = true;
    try { await api('/api/services/searxng/start', { method: 'POST' }); toast('Starting web search in Docker; it can take a minute'); } catch (er) { toastErr("Web search didn't start", er); }
    setTimeout(() => { WIZ.svc = null; if (WIZ.step === 2) wizRender(); }, 3000);
  }
});
$('#wizard').addEventListener('change', async e => {
  const t = e.target, on = t.checked, sec = (SECT && SECT.sections) || {};
  try {
    if (t.id === 'wiz-tts') {
      const v = { ...(sec.text_to_speech || {}), enabled: on };
      if (on && !(v.models && v.models.length) && !v.model) v.models = [{ model: 'lfm3-audio', gpu_ids: [0] }];
      await putSection('text_to_speech', v);
    } else if (t.id === 'wiz-docs') await putSection('docs', { ...(sec.docs || {}), enabled: on });
    else if (t.id === 'wiz-bk') await api('/api/settings', { method: 'PUT', body: { backup: { ...((WIZ.bk && WIZ.bk.settings) || {}), enabled: on } } });
    else if (t.id === 'wiz-upd') await api('/api/settings', { method: 'PUT', body: { updates: { check: on } } });
    else return;
    if (t.id === 'wiz-tts' || t.id === 'wiz-docs') SECT = await api('/api/config/sections');
    if (t.id === 'wiz-bk') WIZ.bk = await api('/api/backup');
  } catch (er) { t.checked = !on; toastErr("That wasn't changed", er); }
});
$('#wizard').addEventListener('submit', async e => {
  if (e.target.id !== 'wiz-add') return;
  e.preventDefault();
  const name = $('#wiz-uname').value.trim(), password = $('#wiz-upw').value;
  if (!name || !password) return;
  try {
    await api('/api/users', { method: 'POST', body: { name, password, role: 'user' } });
    WIZ.people.push(name); toast(`${name} added. Give them the name and password.`); wizRender(); $('#wiz-uname').focus();
  } catch (er) { toastErr(`${name} wasn't added`, er); }
});
$('#wizard-again').addEventListener('click', async () => {
  try { await api('/api/setup/wizard', { method: 'POST', body: { done: false } }); ME.wizard = true; WIZ.cat = null; showWizard(); } catch (e) { toastErr("The setup steps didn't open", e); }
});

/* ===== cloud: the header button and its drawer ===== */
const fmtTok = n => Math.round(+n || 0).toLocaleString();
const PERIOD_NOW = { day: 'today', week: 'this week', month: 'this month' };
const resetText = b => b.period === 'day' ? 'tomorrow' : b.period === 'week' ? 'on Monday' : 'on ' + new Date(b.resets * 1000).toLocaleDateString([], { day: 'numeric', month: 'long' });
let cloudAt = 0, cloudSig = '', cloudUsers = [];
/* syncCloud keeps S.cloud (what this account may see of the cloud) current:
   read again when the status line changes, and once a minute for the use. */
async function syncCloud(st, force) {
  const cs = st && st.cloud;
  if (!cs) { S.cloud = null; paintCloudBtn(); return; }
  const sig = `${cs.connected}|${cs.mine}`;
  if (force || !S.cloud || sig !== cloudSig || Date.now() - cloudAt > 60000) {
    try { S.cloud = await api('/api/cloud'); cloudAt = Date.now(); cloudSig = sig; } catch (_) {}
  }
  paintCloudBtn();
}
function paintCloudBtn() {
  const btn = $('#cloud-btn'), c = S.cloud;
  btn.hidden = !c || !(admin() || c.available);
  btn.classList.toggle('on', !!(c && c.connected));
  btn.querySelector('.cloud-dot').hidden = !(c && c.connected && ((c.admin && (c.state === 'refused' || c.state === 'unreachable')) || c.left === 0));
  btn.title = c && c.connected ? 'Tokenetic AI Cloud: connected' : 'Tokenetic AI Cloud';
}
const perSel = (attr, v, label) => `<select class="select" ${attr} aria-label="${esc(label)}">${['day', 'week', 'month'].map(p => `<option value="${p}"${p === v ? ' selected' : ''}>per ${p}</option>`).join('')}</select>`;
const useBar = b => { if (!b || !b.tokens) return ''; const pc = Math.min(100, b.used / b.tokens * 100); return `<div class="cloud-use${pc >= 100 ? ' full' : pc >= 90 ? ' hot' : ''}"><i style="width:${pc.toFixed(1)}%"></i></div>`; };
const useText = b => b.tokens ? `${fmtTok(b.used)} of ${fmtTok(b.tokens)} tokens used ${PERIOD_NOW[b.period]}. Starts again ${resetText(b)}.` : `${fmtTok(b.used)} tokens used ${PERIOD_NOW[b.period]}. No limit.`;
/* Where an admin signs up for the Tokenetic AI Cloud and makes the API key;
   shown only while the cloud is Tokenetic's (cloud.base_url can point elsewhere). */
const TOKENETIC_APP = 'https://app.tokenetic.ai/';
const isTokenetic = h => !h || /(^|\.)tokenetic\.ai(:\d+)?$/i.test(h);
const tokeneticLink = text => `<a href="${TOKENETIC_APP}" target="_blank" rel="noopener">${text}</a>`;
const cloudCaps = m => [`${kctx(m.context)} context`, m.vision ? 'reads images' : '', m.reasoning ? 'thinks' : '', m.tools ? 'tools' : ''].filter(Boolean).join(', ');
function renderCloud() {
  const c = S.cloud || { models: [] }, box = $('#cloud-body'), host = esc(c.host || 'the cloud');
  $('#cloud-sub').textContent = c.connected ? `Connected to ${c.host || 'the cloud'}` : 'Not connected';
  if (!c.admin) {
    box.innerHTML = c.available && c.connected ? `<p>An admin turned the cloud on for your account. Pick a cloud model in the chat's model list; it is marked with a cloud. A chat on a cloud model is sent to ${host}: its messages, the text of attached files and tool results.</p>
      ${c.mine ? `<div class="cloud-sec"><h3>Your limit</h3>${useBar(c.mine)}<div class="hint">${esc(useText(c.mine))}</div></div>` : ''}
      <div class="cloud-sec"><h3>Your cloud models</h3>${c.models.length ? `<div class="cloud-list">${c.models.map(m => `<div class="cloud-row">${icon('cloud', 'i cloud-ic')}<div class="nm"><b>${esc(m.name)}</b><small>${esc(cloudCaps(m))}</small></div></div>`).join('')}</div>` : '<div class="hint">No cloud model is turned on for users yet. Ask an admin.</div>'}</div>`
      : '<p>The cloud isn\'t turned on for your account. Ask an admin.</p>';
    return;
  }
  if (!c.connected) {
    const form = `<form id="cloud-connect" class="cloud-key-form" autocomplete="off">
        <div class="cloud-key"><input class="input mono" id="cloud-key" type="password" autocomplete="off" spellcheck="false" placeholder="Paste your API key" aria-label="API key"><button class="btn btn-primary" type="submit" id="cloud-go">Connect</button></div>
        <div class="r-error" id="cloud-err" style="margin:0" hidden>${icon('alert', 'i i-sm')}<span></span></div>
      </form>`;
    const sent = `<p>A chat on a cloud model is sent to ${host}: its messages, the text of attached files, tool results and, in a Docs project, the sources it uses. Chats on local models never leave this server.</p>`;
    box.innerHTML = isTokenetic(c.host) ? `<div class="cloud-hero">${icon('cloud', 'i')}<div><b>Add cloud models</b><span>Chat with large models from the Tokenetic AI Cloud next to the ones on this server, with one key for everyone here.</span></div></div>
      <ol class="cloud-steps">
        <li><span class="step-n">1</span><div class="step"><b>Sign up at Tokenetic</b><span>Create your account at app.tokenetic.ai.</span><a class="btn btn-sm" href="${TOKENETIC_APP}" target="_blank" rel="noopener">${icon('link', 'i i-sm')}Open app.tokenetic.ai</a></div></li>
        <li><span class="step-n">2</span><div class="step"><b>Create an API key</b><span>In your Tokenetic account, make a key and copy it. You can give the key its own spending limit there.</span></div></li>
        <li><span class="step-n">3</span><div class="step"><b>Paste it here</b>${form}<span>AI Hub checks the key with the cloud first, keeps it on this server and never shows it again.</span></div></li>
        <li><span class="step-n">4</span><div class="step"><b>Chat with cloud models</b><span>They show up in the chat's model list, marked with a cloud. Only admins use them at first; you choose who else may, which models, and how many tokens.</span></div></li>
      </ol>${sent}`
      : `<p>Chat with models from ${host}, next to the ones on this server. Paste an API key for it; its models then show up in the chat's model list, marked with a cloud.</p>${sent}
      <div class="cloud-sec"><b>API key</b>${form}</div>
      <div class="hint">After connecting, only admins can use the cloud. You then choose which accounts and which models, and how many tokens each may use. The key is kept on this server and never shown again.</div>`;
    return;
  }
  const bad = c.state === 'refused' ? 'The cloud no longer accepts this key. Disconnect and connect with a valid one.' : c.state === 'unreachable' ? 'The cloud didn\'t answer the last check. The list below may be old.' : '';
  const onN = c.models.filter(m => m.users).length;
  const users = cloudUsers.filter(u => u.role !== 'admin');
  const access = users.length ? `<div class="cloud-list">${users.map(u => { const a = (c.access || {})[u.id] || { enabled: false, limit_tokens: c.user_tokens, limit_period: c.user_period, used: 0 };
        return `<div class="cloud-row" data-cu="${esc(u.id)}"><label class="switch"><input type="checkbox" data-cu-on aria-label="Cloud for ${esc(u.name)}"${a.enabled ? ' checked' : ''}><span></span></label>
          <div class="nm"><b>${esc(u.name)}</b><small>${a.enabled ? `${fmtTok(a.used)} used ${PERIOD_NOW[a.limit_period]}` : 'No cloud access'}</small></div>
          <input class="input" type="number" min="0" step="1000" data-cu-lim value="${a.limit_tokens}" aria-label="Token limit for ${esc(u.name)}"${a.enabled ? '' : ' disabled'}>${perSel('data-cu-per' + (a.enabled ? '' : ' disabled'), a.limit_period, 'Period for ' + u.name)}</div>`; }).join('')}</div>
        <div class="hint">A limit counts the tokens sent and received, in every cloud model together. 0 means no limit of their own. Admins have none; the server's budget covers everyone.</div>`
    : '<div class="hint">There are no accounts with the user role. Admins can always use the cloud.</div>';
  box.innerHTML = `<div class="cloud-conn">${icon('cloud', 'i cloud-ic')}<div class="nm"><b class="mono">${esc(c.key || '')}</b><small>${c.added_by ? 'Added by ' + esc(c.added_by) + ' · ' : ''}${host}</small></div>
      <button class="btn btn-sm" type="button" data-cloud="refresh">${icon('restart')}Refresh</button><button class="btn btn-sm" type="button" data-cloud="disconnect">Disconnect</button></div>
    ${bad ? `<div class="doc-state down">${icon('alert', 'i')}<div><b>Check the key</b><span>${esc(bad)}${c.state === 'refused' && isTokenetic(c.host) ? ` ${tokeneticLink('Make a new key at app.tokenetic.ai')}.` : ''}</span></div></div>` : ''}
    <div class="cloud-sec"><h3>Models for users<span class="gap"></span><button class="btn btn-sm btn-ghost" type="button" data-cloud="all">All</button><button class="btn btn-sm btn-ghost" type="button" data-cloud="none">None</button></h3>
      ${c.models.length ? `<div class="cloud-list">${c.models.map(m => `<div class="cloud-row"><label class="switch"><input type="checkbox" data-cm="${esc(m.id)}" aria-label="${esc(m.name)} for users"${m.users ? ' checked' : ''}><span></span></label><div class="nm"><b>${esc(m.name)}</b><small>${esc(cloudCaps(m))}</small></div></div>`).join('')}</div>` : '<div class="hint">This key has no chat models.</div>'}
      <div class="hint">Admins can use every model of the key. Accounts with access can use the ${onN ? onN + ' switched on' : 'ones you switch on'}; a model new in the cloud starts off.</div></div>
    <div class="cloud-sec"><h3>Accounts</h3>${access}</div>
    <form class="cloud-sec" id="cloud-budget"><h3>Budget</h3>
      <div class="cloud-lim"><span class="lbl">The whole server may use</span><input class="input" type="number" min="0" step="1000" id="cb-lim" value="${c.server.tokens}" aria-label="Server budget in tokens">${perSel('id="cb-per"', c.server.period, 'Server budget period')}</div>
      ${useBar(c.server)}<div class="hint">${esc(useText(c.server))}</div>
      <div class="cloud-lim"><span class="lbl">An account you turn on starts with</span><input class="input" type="number" min="0" step="1000" id="cb-ulim" value="${c.user_tokens}" aria-label="Default limit in tokens">${perSel('id="cb-uper"', c.user_period, 'Default limit period')}</div>
      <div><button class="btn" type="submit">Save budget</button></div>
      <div class="hint">Tokens, 0 for no limit. Periods are calendar ones in the server's time. Also set limits on the key itself in ${isTokenetic(c.host) ? tokeneticLink('your Tokenetic account') : 'your cloud account'}: this budget is the second line, not the only one.</div>
    </form>`;
}
async function cloudCall(path, method, body) {
  S.cloud = await api('/api/cloud' + path, { method, body }); cloudAt = Date.now();
  renderCloud(); paintCloudBtn(); fixDraftInstance(); if (C.inited) { renderHead(); if (!curMsgs().length) renderThread(true); }
}
$('#cloud-btn').addEventListener('click', async () => {
  renderCloud(); openDrawer('#cloud-drawer');
  try {
    if (admin() && ME.accounts) cloudUsers = await api('/api/users') || [];
    await syncCloud(S.status, true); renderCloud();
  } catch (_) {}
});
$('#cloud-body').addEventListener('submit', async e => {
  e.preventDefault();
  if (e.target.id === 'cloud-connect') {
    const err = m => { $('#cloud-err span').textContent = m; $('#cloud-err').hidden = false; }, key = $('#cloud-key').value.trim();
    if (!key) return err('Paste the API key first.');
    const btn = $('#cloud-go'); btn.disabled = true; btn.textContent = 'Checking…';
    try { await cloudCall('/key', 'PUT', { key }); toast('Connected to Tokenetic AI Cloud'); refresh(); }
    catch (er) { btn.disabled = false; btn.textContent = 'Connect'; err(er.message); }
  } else if (e.target.id === 'cloud-budget') {
    try { await cloudCall('/budget', 'PUT', { limit_tokens: +$('#cb-lim').value || 0, limit_period: $('#cb-per').value, user_tokens: +$('#cb-ulim').value || 0, user_period: $('#cb-uper').value }); toast('Budget saved'); }
    catch (er) { toastErr("Couldn't save the budget", er); }
  }
});
$('#cloud-body').addEventListener('click', async e => {
  const b = e.target.closest('[data-cloud]'); if (!b) return;
  const a = b.dataset.cloud;
  try {
    if (a === 'refresh') { await cloudCall('/refresh', 'POST'); toast('Model list updated'); }
    else if (a === 'disconnect') { if (await confirmDlg('Disconnect the cloud?', 'The key is removed from this server. Chats keep their cloud replies; budgets and the accounts\' access are kept for the next key.', 'Disconnect')) { await cloudCall('/key', 'DELETE'); refresh(); } }
    else if (a === 'all' || a === 'none') await cloudCall('/models', 'PUT', Object.fromEntries((S.cloud.models || []).map(m => [m.id, a === 'all'])));
  } catch (er) { toastErr("That didn't work", er); }
});
$('#cloud-body').addEventListener('change', async e => {
  const t = e.target;
  try {
    if (t.dataset.cm) await cloudCall('/models', 'PUT', { [t.dataset.cm]: t.checked });
    const row = t.closest('[data-cu]');
    if (row) await cloudCall('/access/' + row.dataset.cu, 'PUT', { enabled: row.querySelector('[data-cu-on]').checked, limit_tokens: Math.max(0, +row.querySelector('[data-cu-lim]').value || 0), limit_period: row.querySelector('[data-cu-per]').value });
  } catch (er) { toastErr("That didn't work", er); renderCloud(); }
});
