// State and helpers every module uses. It imports nothing, so no import cycle runs through it.
export const $ = id => document.getElementById(id);
export const state = { info: {}, sessions: [], sess: null, running: false, busy: new Map(), tele: {}, asleep: false, budget: null };
export const sid = () => state.sess?.id || '';
export const inWindow = location.protocol === 'wails:' || location.hostname === 'wails.localhost';

// Modules announce what changed, the others listen: session, mode, status, stream, telemetry, choice, prefs, server, budget, tab, wake.
const watchers = {};
export const on = (name, fn) => { (watchers[name] ||= []).push(fn); };
export const tell = (name, data) => { for (const fn of watchers[name] || []) fn(data); };

export function el(tag, props = {}, ...kids) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (v === undefined) continue;
    if (k.startsWith('on')) n.addEventListener(k.slice(2), v);
    else if (k === 'class') n.className = v;
    else if (k in n) n[k] = v;
    else n.setAttribute(k, v);
  }
  n.append(...kids.flat().filter(k => k !== null && k !== undefined && k !== false && k !== ''));
  return n;
}

// text changes a node only when it has to, so numbers that stand still cost nothing.
export const text = (node, value) => { if (node.textContent !== value) node.textContent = value; };

export const later = (fn, ms) => {
  let timer = 0;
  return (...a) => { clearTimeout(timer); timer = setTimeout(() => fn(...a), ms); };
};

// ---- server ----

// The token arrives in the URL fragment, which never reaches a server or its logs.
const fromHash = new URLSearchParams(location.hash.slice(1)).get('token');
if (fromHash) {
  localStorage.setItem('token', fromHash);
  history.replaceState(null, '', location.pathname);
}

export async function raw(path, opts = {}) {
  const res = await fetch(path, { ...opts, headers: { Authorization: 'Bearer ' + (localStorage.getItem('token') || ''), ...(opts.headers || {}) } });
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

// ---- messages and dialogs ----

let toastTimer;
export function toast(msg, bad = msg instanceof Error) {
  const t = $('toast');
  t.className = bad ? 'bad' : '';
  t.textContent = String(msg?.message || msg);
  if (t.showPopover) { t.hidePopover(); t.showPopover(); } // the newest popover lies above an open dialog
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { t.textContent = ''; }, bad ? 9000 : 4000);
}

on('toast', toast);

export const guard = fn => async (...a) => { try { return await fn(...a); } catch (e) { toast(e); } };

export function modal(...nodes) {
  $('modal').className = '';
  $('modal-body').replaceChildren(...nodes.filter(Boolean));
  const row = $('modal-body').querySelector(':scope>div.row.end:last-child,:scope>form>div.row.end:last-child'), main = row?.querySelector('.primary');
  if (row) (main || row.firstChild).before(el('button', { type: 'button', onclick: () => $('modal').close() }, main ? 'Cancel' : 'Close'));
  $('modal-close').parentElement.hidden = !!row; // one row of buttons is enough
  if (!$('modal').open) $('modal').showModal();
}

export function wideModal(node) {
  modal(node);
  $('modal').className = 'wide';
}

// sure asks before something that is hard to undo.
export const sure = (title, note, label) => new Promise(done => {
  let ok = false;
  const go = el('button', { class: 'primary', type: 'button', onclick: () => { ok = true; $('ask').close(); } }, label);
  $('ask-body').replaceChildren(el('h3', {}, title), el('p', {}, note),
    el('div', { class: 'row end' }, el('button', { type: 'button', onclick: () => $('ask').close() }, 'Cancel'), go));
  $('ask').onclose = () => done(ok);
  $('ask').showModal();
});

let asking = false;
function askToken() {
  if (asking) return;
  asking = true;
  const input = el('input', { class: 'grow mono', type: 'password', placeholder: 'token', 'aria-label': 'Access token' });
  modal(el('h3', {}, 'Access token'), el('p', {}, 'Open the address printed at startup, or paste the token.'),
    el('form', { class: 'row', onsubmit: e => { e.preventDefault(); localStorage.setItem('token', input.value.trim()); location.reload(); } }, input, el('button', {}, 'Save')));
}

export async function copy(value) {
  try {
    await navigator.clipboard.writeText(value);
  } catch { // only secure pages have a clipboard; the old way still works on the others
    const box = el('textarea', { value });
    (document.querySelector('dialog[open]') || document.body).append(box);
    box.select();
    const ok = document.execCommand('copy');
    box.remove();
    if (!ok) throw new Error('The clipboard is not available here');
  }
  toast('Copied');
}

export async function download(name, content) {
  if (inWindow) return api('/api/save', { name, content }); // a webview has no downloads folder
  const a = el('a', { href: URL.createObjectURL(new Blob([content])), download: name });
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

// pickFile opens the system's file dialog and hands over the text.
export function pickFile(accept, use) {
  const input = el('input', { type: 'file', accept, onchange: guard(async () => use(await input.files[0].text())) });
  input.click();
}

const calm = matchMedia('(prefers-reduced-motion: reduce)');
export function animate(node, frames, ms = 160) {
  if (!calm.matches && !state.asleep) node.animate(frames, { duration: ms, easing: 'cubic-bezier(.32,.72,0,1)' });
}

// seg builds a row of choices with a thumb that glides to the chosen one.
export function seg(box, options, value, pick) {
  const index = Math.max(0, options.findIndex(o => o[0] === value));
  if (box.children.length !== options.length + 1) {
    box.style.setProperty('--n', options.length);
    box.replaceChildren(el('span', { class: 'thumb' }), ...options.map(([id, label, title], i) => el('button', { type: 'button', role: 'radio', title: title || '', onclick: () => box.pick(id),
      onkeydown: e => {
        const step = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key];
        if (!step) return;
        e.preventDefault();
        const next = (i + step + options.length) % options.length;
        box.children[next + 1].focus();
        box.pick(options[next][0]);
      } }, label)));
  }
  box.pick = pick;
  box.firstChild.style.transform = `translateX(${100 * index}%)`;
  options.forEach((o, i) => { const b = box.children[i + 1]; b.ariaChecked = String(i === index); b.tabIndex = i === index ? 0 : -1; });
  return box;
}
export const segBox = label => el('div', { class: 'seg', role: 'radiogroup', 'aria-label': label });

export const toggle = (label, value, change) => {
  const b = el('button', { type: 'button', class: 'switch', role: 'switch', 'aria-label': label, 'aria-checked': String(!!value) });
  b.onclick = () => { const next = b.ariaChecked !== 'true'; b.ariaChecked = String(next); change(next); };
  return b;
};

export const table = (heads, rows) => el('table', { class: 'data' }, el('tr', {}, heads.map(h => el('th', {}, h))),
  rows.map(r => el('tr', { class: r.on ? 'on' : '' }, r.map(c => el('td', { title: typeof c === 'string' ? c : '' }, c)))));

export const pairs = rows => el('dl', { class: 'pairs' }, rows.filter(Boolean).flatMap(([k, v]) => [el('dt', {}, k), el('dd', {}, v)]));
