// The project: its files, the changes of this chat hunk by hunk, the terminal, and the folder and branch below the message box.
import { $, el, text, state, sid, api, toast, guard, modal, on, tell, later } from './core.js';
import { shown, openRight } from './layout.js';
import { worktrees } from './commands.js';

const q = extra => new URLSearchParams({ s: sid(), ...extra });

// ---- files ----

const open = new Set();
let asked = 0;

function row(e, depth) {
  const li = el('li', { tabIndex: 0, title: e.path, 'data-path': e.path, 'aria-expanded': e.dir ? String(open.has(e.path)) : undefined,
    onclick: guard(() => e.dir ? toggle(e.path) : view(e.path)), onkeydown: k => { if (k.key === 'Enter') li.click(); } },
  el('span', {}, (e.dir ? (open.has(e.path) ? '− ' : '+ ') : '   ') + e.name));
  li.style.paddingLeft = 8 + depth * 12 + 'px';
  return li;
}

async function level(path, depth) {
  const entries = await api('/api/tree?' + q({ path }));
  entries.sort((a, b) => b.dir - a.dir || a.name.localeCompare(b.name));
  const below = await Promise.all(entries.map(e => e.dir && open.has(e.path)
    ? level(e.path, depth + 1).catch(err => { open.delete(e.path); toast(err); return []; }) : [])); // a folder nobody may read must not block the others
  return entries.flatMap((e, i) => [row(e, depth), ...below[i]]);
}

function toggle(path) {
  if (!open.delete(path)) open.add(path);
  return loadTree();
}

const loadTree = guard(async () => {
  if (!shown('tree')) return;
  const mine = ++asked, rows = await level('.', 0);
  if (mine !== asked) return; // a newer one is on its way
  const here = document.activeElement?.closest?.('#tree li')?.dataset.path;
  $('tree').replaceChildren(...rows.length ? rows : [el('li', { class: 'muted' }, 'This folder is empty')]);
  if (here) rows.find(n => n.dataset.path === here)?.focus();
});

async function view(path) {
  const f = await api('/api/file?' + q({ path }));
  modal(el('h3', {}, f.path), el('pre', {}, f.text.length > 200000 ? f.text.slice(0, 200000) + '\n[The rest is not shown.]' : f.text));
}

// ---- changes ----

let side = false, diffs = [], cur = -1, loading = 0;

const loadDiff = guard(async () => {
  if (!shown('diff')) return;
  const mine = ++loading, found = sid() ? await api('/api/diff?' + q()) : [];
  if (mine !== loading) return;
  diffs = found;
  renderDiff();
});

const settle = (path, hash, action) => guard(async e => {
  const part = e.currentTarget.closest(hash ? '.hunk' : '.file'); // git takes a moment
  part.classList.add('busy');
  try {
    await api('/api/diff/hunk', { s: sid(), path, hash, action });
    await loadDiff();
  } finally { part.classList.remove('busy'); }
});

const buttons = (path, hash) => [el('button', { 'data-act': 'accept', onclick: settle(path, hash, 'accept') }, 'Accept'),
  el('button', { 'data-act': 'reject', onclick: settle(path, hash, 'reject') }, 'Reject')];

function lines(h) {
  let a = h.old_start + 1, b = h.new_start + 1;
  const list = h.lines.map(l => ({ k: l[0], t: l.slice(1).replace(/\n$/, '') }));
  const num = n => el('i', {}, n ?? ''), txt = (t, c) => el('span', { class: c }, t);
  if (!side) return list.map(r => el('div', { class: 'dl' + (r.k === '+' ? ' add' : r.k === '-' ? ' del' : '') }, num(r.k === '+' ? null : a++), num(r.k === '-' ? null : b++), txt(r.t)));
  const out = [];
  for (let i = 0; i < list.length;) {
    if (list[i].k === ' ') { out.push(el('div', { class: 'dl' }, num(a++), txt(list[i].t), num(b++), txt(list[i].t))); i++; continue; }
    const dels = [], adds = [];
    while (list[i]?.k === '-') dels.push(list[i++].t);
    while (list[i]?.k === '+') adds.push(list[i++].t);
    if (!dels.length && !adds.length) { i++; continue; } // "\ No newline at end of file"
    for (let j = 0; j < Math.max(dels.length, adds.length); j++) {
      const l = dels[j], r = adds[j];
      out.push(el('div', { class: 'dl' }, num(l === undefined ? null : a++), txt(l ?? '', l === undefined ? '' : 'del'), num(r === undefined ? null : b++), txt(r ?? '', r === undefined ? '' : 'add')));
    }
  }
  return out;
}

function renderDiff() {
  let budget = 3000, add = 0, del = 0; // lines drawn at once
  $('diff').replaceChildren(...diffs.map(f => {
    const hunks = f.hunks || [];
    for (const h of hunks) for (const l of h.lines) { if (l[0] === '+') add++; else if (l[0] === '-') del++; }
    return el('div', { class: 'file' },
      el('header', {}, el('span', { class: 'grow ell mono', title: f.path }, f.path), f.note && el('span', { class: 'muted' }, f.note), f.path === '…' ? '' : buttons(f.path, '')),
      hunks.map(h => {
        budget -= h.lines.length;
        const head = el('div', { class: 'row' }, el('span', { class: 'grow' }, `@@ -${h.old_start + 1},${h.old_lines} +${h.new_start + 1},${h.new_lines}`), buttons(f.path, h.hash));
        return el('div', { class: 'hunk' }, head, budget < 0 ? el('p', { class: 'muted pad-x' }, `${h.lines.length} lines are not shown`) : lines(h));
      }));
  }));
  $('diff').classList.toggle('side', side);
  $('diffsum').textContent = diffs.length ? `${diffs.length} file${diffs.length === 1 ? '' : 's'}, +${add} −${del}` : 'No changes in this chat';
  if (cur >= 0) mark(cur); // after "accept" the next one takes its place
}

function mark(at) {
  const all = $('diff').querySelectorAll('.hunk');
  cur = Math.min(at, all.length - 1);
  all.forEach((h, i) => h.classList.toggle('cur', i === cur));
  all[cur]?.scrollIntoView({ block: 'nearest' });
}

// hunkKey handles the review keys and tells whether it did.
export function hunkKey(key) {
  if (!shown('diff')) return false;
  const n = $('diff').querySelectorAll('.hunk').length, step = { j: 1, k: -1 }[key], act = { a: 'accept', x: 'reject' }[key];
  if (step && n) mark(cur < 0 ? (step > 0 ? 0 : n - 1) : (cur + step + n) % n);
  else if (act) $('diff').querySelector(`.hunk.cur [data-act=${act}]`)?.click();
  return !!step || !!act;
}

export const onDiff = later(() => { loadDiff(); loadTree(); loadBranch(); tell('diff'); }, 150); // a run can change many files in a row

// ---- terminal ----

const TERM_MAX = 60000;
let size = 0, proc = '', unseen = '';
const ended = new Set(); // a short command can end before its number is known here
const showKill = () => { $('term-kill').hidden = !proc || ended.has(proc); };

// A program can print thousands of lines in a moment. They are drawn once a frame, and not at all while nobody can see them.
function drawTerm() {
  const t = $('term'), low = t.scrollHeight - t.scrollTop - t.clientHeight < 40;
  t.append(unseen);
  size += unseen.length;
  unseen = '';
  while (size > TERM_MAX && t.childNodes.length > 1) { size -= t.firstChild.length; t.firstChild.remove(); }
  if (low) t.scrollTop = t.scrollHeight;
}

export function onTerm(said) {
  if (!unseen) requestAnimationFrame(drawTerm);
  unseen = (unseen + said).slice(-TERM_MAX);
  const last = said.match(/^\n\[(\S+) /);
  if (last) { ended.add(last[1]); showKill(); }
}

const run = guard(async e => {
  e.preventDefault();
  const cmd = $('termcmd').value.trim();
  if (!cmd) return;
  $('termcmd').value = '';
  onTerm(`$ ${cmd}\n`);
  proc = (await api('/api/term', { s: sid(), cmd })).id;
  showKill();
});

const kill = guard(async () => { if (proc) await api('/api/term/kill', { id: proc }); });

export function clearTerm() { $('term').replaceChildren(); size = 0; unseen = ''; }

// ---- folder and branch ----

const loadBranch = later(async () => {
  const id = sid(), chip = $('chip-branch');
  let g = {};
  try { g = await api('/api/git?' + q()); } catch { /* no git here, so there is no chip */ }
  if (id !== sid()) return;
  chip.hidden = !g.repo;
  text(chip.lastChild, g.branch || 'no branch');
  chip.title = `Branch ${g.branch || '(none)'}. Click for worktrees`;
}, 200);

function showProject() {
  const root = state.sess?.root || state.info.project || '';
  text($('chip-project').lastChild, root.split(/[\\/]/).filter(Boolean).pop() || root);
  $('chip-project').title = root + (state.info.desktop ? '\nClick to open another folder' : '');
}

export async function openProject() {
  if (!state.info.desktop) return openRight('files');
  if (!(await api('/api/pick', { kind: 'project' })).path) return; // the dialog was cancelled
  localStorage.removeItem('session');
  location.reload();
}

export function initIDE() {
  $('diffmode').onclick = () => { side = !side; $('diffmode').textContent = side ? 'Unified' : 'Side by side'; renderDiff(); };
  $('diffrefresh').onclick = loadDiff;
  $('termform').onsubmit = run;
  $('term-kill').onclick = kill;
  $('chip-project').onclick = guard(openProject);
  $('open-folder').onclick = guard(openProject);
  $('chip-branch').onclick = guard(worktrees);
  on('tab', name => { if (name === 'diff') loadDiff(); if (name === 'files') loadTree(); });
  on('session', () => { cur = -1; showProject(); onDiff(); });
  on('status', is => { if (!is) onDiff(); });
  on('wake', loadBranch);
  on('server', () => { showProject(); $('open-folder').hidden = !state.info.desktop; });
}
