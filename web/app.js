// Shared state, API access, event stream, layout and keyboard handling.
import { initChat, renderChat, onDelta, onMsg, onStatus, addPrompt, resolvePrompt, onAgent, send, stopRun, loadInput } from './chat.js';
import { initIDE, loadDiff, loadTree, renderTodos, onTerm, loadContext, diffStep, onTool } from './ide.js';
import { inWindow, bridge, onLaunch, initDesktop } from './desktop.js';
import { initPanels, onTelemetry, runSlash, openPalette, renderServer } from './panels.js';

export const $ = id => document.getElementById(id);
export const state = { info: {}, sessions: [], sess: null, running: false };

export function el(tag, props = {}, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else if (k === 'class') n.className = v;
    else if (k in n) n[k] = v;
    else n.setAttribute(k, v);
  }
  n.append(...kids.filter(k => k !== null && k !== undefined && k !== false));
  return n;
}

// The token arrives in the URL fragment, which never reaches a server or its logs.
const fromHash = new URLSearchParams(location.hash.slice(1)).get('token');
if (fromHash) {
  localStorage.setItem('token', fromHash);
  history.replaceState(null, '', location.pathname);
}
const token = () => localStorage.getItem('token') || '';

export async function raw(path, opts = {}) {
  const res = await fetch(path, { ...opts, headers: { Authorization: 'Bearer ' + token(), ...(opts.headers || {}) } });
  if (res.status === 401) askToken();
  if (!res.ok) {
    let msg = res.status + ' ' + res.statusText;
    try { const j = await res.json(); msg = j.error?.message || j.error || msg; } catch { /* not JSON */ }
    throw new Error(msg);
  }
  return res;
}

export async function api(path, body, method) {
  const opts = { method: method || (body === undefined ? 'GET' : 'POST') };
  if (body !== undefined) {
    opts.body = JSON.stringify(body);
    opts.headers = { 'Content-Type': 'application/json' };
  }
  return (await raw(path, opts)).json();
}

let toastTimer;
export function toast(msg, bad = msg instanceof Error) {
  $('toast').className = bad ? 'err' : '';
  $('toast').textContent = String(msg?.message || msg);
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { $('toast').textContent = ''; }, 6000);
}
// A declaration, not a const: modules in the import cycle call it while loading.
export function guard(fn) {
  return async (...a) => { try { return await fn(...a); } catch (e) { toast(e); } };
}

export function modal(...nodes) {
  $('modal-body').replaceChildren(...nodes);
  if (!$('modal').open) $('modal').showModal();
}

let asking = false;
function askToken() {
  if (asking) return;
  asking = true;
  const input = el('input', { class: 'grow mono', type: 'password', placeholder: 'token' });
  modal(el('h3', {}, 'Access token'), el('p', {}, 'Open the URL printed at startup, or paste the token.'),
    el('div', { class: 'row' }, input, el('button', { onclick: () => { localStorage.setItem('token', input.value.trim()); location.reload(); } }, 'Save')));
}

export async function refreshSessions() {
  state.sessions = await api('/api/sessions');
  renderSessions();
}

function renderSessions() {
  const q = $('filter').value.toLowerCase();
  const list = state.sessions.filter(s => !q || (s.title + ' ' + (s.folder || '')).toLowerCase().includes(q));
  const folders = [...new Set(list.map(s => s.folder || ''))].sort();
  const items = [];
  for (const f of folders) {
    if (f) items.push(el('li', { class: 'folder' }, f));
    for (const s of list.filter(x => (x.folder || '') === f)) {
      items.push(el('li', { class: s.id === state.sess?.id ? 'on' : '', tabIndex: 0, onclick: guard(() => openSession(s.id)), onkeydown: e => { if (e.key === 'Enter') openSession(s.id); } },
        el('span', {}, s.title),
        el('button', { title: 'Rename or move to folder', onclick: e => { e.stopPropagation(); editSession(s); } }, '…'),
        el('button', { title: 'Archive', onclick: guard(async e => {
          e.stopPropagation();
          await api('/api/sessions/' + s.id, undefined, 'DELETE');
          if (state.sess?.id === s.id) { state.sess = null; renderChat(); }
          await refreshSessions();
        }) }, '×')));
    }
  }
  $('sessions').replaceChildren(...items);
}

function editSession(s) {
  const title = el('input', { class: 'grow', value: s.title });
  const folder = el('input', { class: 'grow', value: s.folder || '', placeholder: 'folder' });
  modal(el('h3', {}, 'Session'), el('label', {}, 'Title', title), el('label', {}, 'Folder', folder),
    el('div', { class: 'row end' }, el('button', { onclick: guard(async () => {
      await api('/api/sessions/' + s.id, { title: title.value, folder: folder.value.trim() }, 'PATCH');
      $('modal').close();
      await refreshSessions();
      if (state.sess?.id === s.id) await reloadSession();
    }) }, 'Save')));
}

export async function openSession(id) {
  state.sess = await api('/api/sessions/' + id);
  state.running = state.sess.running;
  localStorage.setItem('session', id);
  $('layout').classList.remove('show-left');
  $('prompts').replaceChildren();
  $('lanes').replaceChildren();
  applySession();
  for (const p of state.sess.pending || []) addPrompt(p);
  await Promise.all([loadDiff(), loadTree()]);
}

export async function reloadSession() {
  if (!state.sess) return;
  const id = state.sess.id;
  const s = await api('/api/sessions/' + id);
  if (state.sess?.id !== id) return;
  state.sess = s;
  state.running = s.running;
  applySession();
}

function applySession() {
  const s = state.sess;
  $('title').textContent = s ? s.title : 'No session';
  if (s) $('mode').value = s.mode || 'ask';
  renderTodos(s?.todos || []);
  renderChat();
  renderSessions();
}

export async function newSession() {
  const s = await api('/api/sessions', { mode: $('mode').value });
  await refreshSessions();
  await openSession(s.id);
  $('input').focus();
}

export async function ensureSession() {
  if (!state.sess) await newSession();
  return state.sess.id;
}

async function handle(ev) {
  const { s, type, data } = ev;
  if (type === 'telemetry') return onTelemetry(data);
  if (type === 'launch') return onLaunch(data);
  if (s !== (state.sess?.id || '')) { // '' = terminal output before a session exists
    if (type === 'status') refreshSessions();
    if (type === 'approval' || type === 'ask') toast('Another session is waiting for you: ' + (state.sessions.find(x => x.id === s)?.title || s));
    return;
  }
  switch (type) {
    case 'delta': return onDelta(data);
    case 'msg': return onMsg(data);
    case 'status':
      onStatus(data);
      if (!data.running) { await reloadSession(); await refreshSessions(); loadDiff(); }
      return;
    case 'approval': case 'ask': return addPrompt(data);
    case 'resolved': return resolvePrompt(data.id);
    case 'todo': state.sess.todos = data || []; return renderTodos(state.sess.todos);
    case 'tool': return onTool(data);
    case 'term': return onTerm(data.text);
    case 'diff': loadDiff(); return loadTree();
    case 'agent': return onAgent(data);
  }
}

// EventSource cannot send an Authorization header, so the stream is read with fetch.
async function events() {
  if (inWindow) return bridge(ev => handle(ev).catch(toast));
  for (let wait = 500; ; wait = Math.min(wait * 2, 10000)) {
    try {
      const reader = (await raw('/api/events')).body.pipeThrough(new TextDecoderStream()).getReader();
      wait = 500;
      reloadSession().catch(() => {});
      let buf = '';
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += value;
        let i;
        while ((i = buf.indexOf('\n\n')) >= 0) {
          const block = buf.slice(0, i);
          buf = buf.slice(i + 2);
          if (block.startsWith('data: ')) Promise.resolve(handle(JSON.parse(block.slice(6)))).catch(toast);
        }
      }
    } catch { /* reconnect below */ }
    onTelemetry({ online: false });
    await new Promise(r => setTimeout(r, wait));
  }
}

export function showTab(group, name) {
  const nav = document.querySelector(`.tabs[data-group="${group}"]`);
  for (const b of nav.children) b.classList.toggle('on', b.dataset.tab === name);
  for (const p of nav.parentElement.querySelectorAll('[data-pane]')) p.hidden = p.dataset.pane !== name;
  if (name === 'context') loadContext();
  if (name === 'diff') loadDiff();
}

const narrow = matchMedia('(max-width:800px)');
export function toggleRail(side, force) {
  const l = $('layout');
  if (narrow.matches) {
    const on = l.classList.toggle('show-' + side, force);
    if (on) l.classList.remove(side === 'left' ? 'show-right' : 'show-left');
  } else {
    l.classList.toggle('no-' + side, force === undefined ? undefined : !force);
  }
}

function initLayout() {
  $('tg-left').onclick = () => toggleRail('left');
  $('tg-right').onclick = () => toggleRail('right');
  for (const nav of document.querySelectorAll('.tabs')) {
    nav.onclick = e => { const t = e.target.dataset.tab; if (t) showTab(nav.dataset.group, t); };
  }
  const root = document.documentElement.style;
  const widths = JSON.parse(localStorage.getItem('widths') || '{}');
  for (const [k, v] of Object.entries(widths)) root.setProperty(k, v + 'px');
  for (const split of document.querySelectorAll('.split')) {
    const side = split.dataset.split;
    const prop = side === 'left' ? '--lw' : '--rw';
    const set = px => {
      widths[prop] = Math.max(160, Math.min(innerWidth * 0.6, px));
      root.setProperty(prop, widths[prop] + 'px');
      localStorage.setItem('widths', JSON.stringify(widths));
    };
    split.onpointerdown = e => {
      split.setPointerCapture(e.pointerId);
      split.onpointermove = m => set(side === 'left' ? m.clientX : innerWidth - m.clientX);
      split.onpointerup = () => { split.onpointermove = null; };
    };
    split.onkeydown = e => {
      const d = { ArrowLeft: -16, ArrowRight: 16 }[e.key];
      if (d) set($(side).offsetWidth + (side === 'left' ? d : -d));
    };
  }
  // swipe drawers on touch screens
  let x0 = null, y0 = 0;
  addEventListener('touchstart', e => { x0 = e.target.closest('pre,table,#tele,.tabs') ? null : e.touches[0].clientX; y0 = e.touches[0].clientY; }, { passive: true });
  addEventListener('touchend', e => {
    if (x0 === null || !narrow.matches) return;
    const dx = e.changedTouches[0].clientX - x0;
    if (Math.abs(dx) < 70 || Math.abs(e.changedTouches[0].clientY - y0) > Math.abs(dx) / 2) return;
    const l = $('layout').classList;
    if (dx > 0) l.contains('show-right') ? l.remove('show-right') : toggleRail('left', true);
    else l.contains('show-left') ? l.remove('show-left') : toggleRail('right', true);
  }, { passive: true });
}

function initKeys() {
  addEventListener('keydown', e => {
    const mod = e.ctrlKey || e.metaKey;
    const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName);
    if (mod && e.key.toLowerCase() === 'k') { e.preventDefault(); openPalette(); }
    else if (mod && e.key.toLowerCase() === 'b') { e.preventDefault(); toggleRail(e.shiftKey ? 'right' : 'left'); }
    else if (mod && e.key === '`') { e.preventDefault(); $('termwrap').hidden = !$('termwrap').hidden; if (!$('termwrap').hidden) $('termcmd').focus(); }
    else if (e.key === 'Escape' && !document.querySelector('dialog[open]') && $('menu').hidden) {
      if (state.running) stopRun();
      else $('layout').classList.remove('show-left', 'show-right');
    } else if (!typing && !mod && (e.key === 'j' || e.key === 'k')) { diffStep(e.key === 'j' ? 1 : -1); }
    else if (!typing && !mod && e.key === '/') { e.preventDefault(); loadInput('/'); }
  });
}

export async function refreshState() {
  state.info = await api('/api/state');
  renderServer(state.info);
  if (!state.info.online) toast('llama-server unreachable: ' + (state.info.error || state.info.upstream), true);
}

async function boot() {
  initLayout();
  initKeys();
  initChat();
  initIDE();
  initPanels();
  $('new').onclick = guard(newSession);
  $('filter').oninput = renderSessions;
  $('mode').onchange = guard(async () => {
    if (state.sess) { await api('/api/sessions/' + state.sess.id, { mode: $('mode').value }, 'PATCH'); state.sess.mode = $('mode').value; }
  });
  $('btn-engine').onclick = () => { toggleRail('right', true); showTab('right', 'engine'); refreshState(); };
  document.querySelector('[data-tab="engine"]').addEventListener('click', () => refreshState());
  $('modal-close').onclick = () => $('modal').close();
  await refreshState();
  await refreshSessions();
  const last = localStorage.getItem('session');
  if (state.sessions.some(s => s.id === last)) await openSession(last);
  else { await loadTree(); renderChat(); }
  if (inWindow) await events(); else events();
  initDesktop();
  if (!inWindow && 'serviceWorker' in navigator && isSecureContext) navigator.serviceWorker.register('sw.js').catch(() => {});
}

export { send, runSlash };
boot().catch(toast);
