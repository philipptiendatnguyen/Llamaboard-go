// File tree, hunk review, terminal, todos, context budget.
import { $, el, state, api, toast, guard, modal, showTab } from './app.js';

const sid = () => state.sess?.id || '';
const q = extra => new URLSearchParams({ s: sid(), ...extra });

const open = new Set(['.']);
async function level(path, depth) {
  const entries = await api('/api/tree?' + q({ path }));
  entries.sort((a, b) => b.dir - a.dir || a.name.localeCompare(b.name));
  const out = [];
  for (const e of entries) {
    const li = el('li', { tabIndex: 0, onclick: guard(() => e.dir ? toggle(e.path) : view(e.path)), onkeydown: k => { if (k.key === 'Enter') li.click(); } },
      el('span', {}, (e.dir ? (open.has(e.path) ? '− ' : '+ ') : '  ') + e.name));
    li.style.paddingLeft = 8 + depth * 12 + 'px';
    out.push(li);
    if (e.dir && open.has(e.path)) out.push(...await level(e.path, depth + 1));
  }
  return out;
}

function toggle(path) {
  open.has(path) ? open.delete(path) : open.add(path);
  return loadTree();
}

export const loadTree = guard(async () => { $('tree').replaceChildren(...await level('.', 0)); });

async function view(path) {
  const f = await api('/api/file?' + q({ path }));
  modal(el('h3', {}, f.path), el('pre', {}, f.text.length > 200000 ? f.text.slice(0, 200000) + '\n… truncated' : f.text));
}

let side = false;
let diffs = [];
let cur = 0;
let loading = 0;

export const loadDiff = guard(async () => {
  if (!sid()) { diffs = []; return renderDiff(); }
  const n = ++loading;
  const d = await api('/api/diff?' + q());
  if (n !== loading) return; // a newer refresh is on its way
  diffs = d;
  renderDiff();
});

const resolve = (path, hash, action) => guard(async () => {
  await api('/api/diff/hunk', { s: sid(), path, hash, action });
  await loadDiff();
});

const buttons = (path, hash) => [el('button', { 'data-act': 'accept', onclick: resolve(path, hash, 'accept') }, 'Accept'),
  el('button', { 'data-act': 'reject', onclick: resolve(path, hash, 'reject') }, 'Reject')];

function rows(h) {
  let a = h.old_start + 1, b = h.new_start + 1;
  const list = h.lines.map(l => ({ k: l[0], t: l.slice(1).replace(/\n$/, '') }));
  const num = n => el('i', {}, n ?? '');
  const txt = (t, c) => el('span', { class: c }, t);
  if (!side) {
    return list.map(r => el('div', { class: 'dl' + (r.k === '+' ? ' add' : r.k === '-' ? ' del' : '') },
      num(r.k === '+' ? null : a++), num(r.k === '-' ? null : b++), txt(r.t)));
  }
  const out = [];
  for (let i = 0; i < list.length;) {
    if (list[i].k === ' ') { out.push(el('div', { class: 'dl' }, num(a++), txt(list[i].t), num(b++), txt(list[i].t))); i++; continue; }
    const dels = [], adds = [];
    while (list[i]?.k === '-') dels.push(list[i++].t);
    while (list[i]?.k === '+') adds.push(list[i++].t);
    for (let j = 0; j < Math.max(dels.length, adds.length); j++) {
      const l = dels[j], r = adds[j];
      out.push(el('div', { class: 'dl' }, num(l === undefined ? null : a++), txt(l ?? '', l === undefined ? '' : 'del'), num(r === undefined ? null : b++), txt(r ?? '', r === undefined ? '' : 'add')));
    }
  }
  return out;
}

function renderDiff() {
  let budget = 3000; // cap rendered lines; the rest stays one click away
  let add = 0, del = 0;
  const files = diffs.map(f => {
    const hs = f.hunks || [];
    for (const h of hs) for (const l of h.lines) { if (l[0] === '+') add++; else if (l[0] === '-') del++; }
    return el('div', { class: 'file' },
      el('header', {}, el('span', { class: 'grow ell mono', title: f.path }, f.path), f.note && el('span', { class: 'muted' }, f.note), ...(f.path === '…' ? [] : buttons(f.path, ''))),
      ...hs.map(h => {
        budget -= h.lines.length;
        const head = el('div', { class: 'row' }, el('span', { class: 'grow' }, `@@ -${h.old_start + 1},${h.old_lines} +${h.new_start + 1},${h.new_lines}`), ...buttons(f.path, h.hash));
        return el('div', { class: 'hunk' }, head, ...(budget < 0 ? [el('p', { class: 'muted pad-x' }, `${h.lines.length} lines hidden`)] : rows(h)));
      }));
  });
  $('diff').replaceChildren(...files);
  $('diff').classList.toggle('side', side);
  $('diffsum').textContent = diffs.length ? `${diffs.length} files  +${add} −${del}` : 'No changes';
  cur = Math.min(cur, Math.max(0, $('diff').querySelectorAll('.hunk').length - 1));
}

export function diffStep(d) {
  const hs = $('diff').querySelectorAll('.hunk');
  if (!hs.length) return;
  showPane();
  cur = (cur + d + hs.length) % hs.length;
  hs.forEach((h, i) => h.classList.toggle('cur', i === cur));
  hs[cur].scrollIntoView({ block: 'nearest' });
}

function showPane() {
  if (!$('diff').parentElement.hidden) return;
  showTab('right', 'diff');
}

export function renderTodos(todos) {
  $('todos').replaceChildren(...(todos.length ? todos.map(t => el('li', { class: t.status === 'completed' || t.status === 'done' ? 'done' : t.status },
    el('span', { class: 'box' }), el('span', {}, t.text))) : [el('li', { class: 'muted' }, 'No todos')]));
}

const TERM_MAX = 60000;
export function onTerm(text) {
  const t = $('term');
  const bottom = t.scrollHeight - t.scrollTop - t.clientHeight < 40;
  t.append(text.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, ''));
  while (t.textContent.length > TERM_MAX && t.childNodes.length > 1) t.firstChild.remove(); // ring buffer
  if (bottom) t.scrollTop = t.scrollHeight;
}

export function onTool({ name }) {
  if (name === 'shell') $('termwrap').hidden = false;
}

export const loadContext = guard(async () => {
  if (!sid()) return;
  const c = await api(`/api/sessions/${sid()}/context`);
  const used = c.parts.reduce((n, p) => n + p.tokens, 0);
  $('ctxbar').replaceChildren(...c.parts.map((p, i) => {
    const s = el('span', { class: 'p' + i, title: `${p.name}: ${p.tokens}` });
    s.style.width = Math.min(100, 100 * p.tokens / c.n_ctx) + '%';
    return s;
  }));
  const row = (cls, name, n) => el('li', {}, el('i', { class: cls }), el('span', {}, name), el('b', {}, n));
  $('ctxlist').replaceChildren(...c.parts.map((p, i) => row('p' + i, p.name, p.tokens)), row('', 'used', used), row('', 'free', Math.max(0, c.n_ctx - used)), row('', 'window', c.n_ctx));
});

export function initIDE() {
  let termProc = null;
  $('diffmode').onclick = () => { side = !side; $('diffmode').textContent = side ? 'Unified' : 'Side by side'; renderDiff(); };
  $('diffrefresh').onclick = () => loadDiff();
  $('compact').onclick = guard(async () => { if (sid()) await api(`/api/sessions/${sid()}/compact`, {}); });
  $('termform').onsubmit = guard(async e => {
    e.preventDefault();
    const cmd = $('termcmd').value.trim();
    if (!cmd) return;
    $('termcmd').value = '';
    onTerm(`$ ${cmd}\n`);
    termProc = (await api('/api/term', { s: sid(), cmd })).id;
    $('term-kill').hidden = false;
  });
  $('term-kill').onclick = guard(async () => { if (termProc) await api('/api/term/kill', { id: termProc }); $('term-kill').hidden = true; });
  $('term-clear').onclick = () => $('term').replaceChildren();
  addEventListener('keydown', e => {
    const hunk = $('diff').querySelector('.hunk.cur');
    const act = { a: 'accept', x: 'reject' }[e.key];
    if (hunk && act && !e.ctrlKey && !e.metaKey && !/^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName) && !document.querySelector('dialog[open]')) {
      hunk.querySelector(`[data-act="${act}"]`).click();
      toast(act === 'accept' ? 'Hunk accepted' : 'Hunk rejected');
    }
  });
}
