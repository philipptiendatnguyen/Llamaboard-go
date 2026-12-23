// The chats: which one is open, and the list with search, projects, folders, tags, archive, import and export.
import { $, el, state, sid, api, raw, toast, guard, modal, sure, on, tell, download, pickFile, later } from './core.js';
import { icon } from './icons.js';
import { rank } from './stats.js';
import { openPop, menuItem, choice } from './picker.js';

// ---- the open chat ----

let reading = null; // a chat that is being read, with the events that come in meanwhile
export const hold = ev => reading?.id === ev.s && reading.events.push(ev) > 0;

async function read(id) {
  const mine = reading = { id, events: [] };
  let sess;
  try {
    sess = await api('/api/sessions/' + id);
  } finally {
    if (reading === mine) reading = null; else sess = null; // another one was asked for in the meantime
  }
  if (!sess) return;
  [state.sess, state.running] = [sess, sess.running];
  localStorage.setItem('session', id);
  tell('session');
  for (const ev of mine.events) tell('event', ev);
}

// Back and forward go through the chats in the order they were opened.
const past = [], ahead = [];
function leave() {
  if (sid()) past.push(sid());
  ahead.length = 0;
}
async function step(from, to) {
  while (from.length) {
    const id = from.pop();
    if (id === sid() || !state.sessions.some(s => s.id === id)) continue; // archived in the meantime
    if (sid()) to.push(sid());
    return read(id);
  }
  showSteps();
}
export const goBack = guard(() => step(past, ahead));
export const goForward = guard(() => step(ahead, past));
const showSteps = () => { $('back').disabled = !past.length; $('forward').disabled = !ahead.length; };

export async function openSession(id, msg) {
  if (id !== sid()) leave();
  if (id !== sid() || !state.running) await read(id);
  $('layout').classList.remove('show-left');
  if (msg) tell('jump', msg);
}

export async function reloadSession() { if (sid()) await read(sid()); }

// newSession only clears the page. The chat is created with its first message, so no empty ones pile up.
export function newSession() {
  leave();
  [reading, state.sess, state.running] = [null, null, false];
  localStorage.removeItem('session');
  $('layout').classList.remove('show-left');
  tell('session');
  $('input').focus();
}

export async function ensureSession() {
  if (!sid()) {
    const mode = $('mode').value;
    await read((await api('/api/sessions', { ...choice(), mode: mode === 'chat' ? '' : mode })).id);
    refreshSessions();
  }
  return sid();
}

// ---- the list ----

const LIMIT = 300; // rows drawn at once; typing narrows the rest
let hits = [], hitsFor = '';

export const refreshSessions = guard(async () => {
  state.sessions = await api('/api/sessions');
  if (sid()) state.sess.title = state.sessions.find(s => s.id === sid())?.title || state.sess.title;
  renderSessions();
});

const press = (run, props) => ({ tabIndex: 0, onclick: guard(run), onkeydown: e => { if (e.key === 'Enter' && e.target === e.currentTarget) guard(run)(); }, ...props });

function row(s) {
  const more = el('button', { type: 'button', title: 'More', 'aria-label': 'More for ' + s.title, 'aria-haspopup': 'menu', onclick: e => { e.stopPropagation(); openPop(more, 'Chat', menu(s), 220); } }, icon('more'));
  const run = state.busy.get(s.id), own = s.root && s.root !== state.info.project;
  return el('li', press(() => openSession(s.id), { class: s.id === sid() ? 'on' : '', 'aria-current': String(s.id === sid()), title: s.title, 'data-id': s.id, oncontextmenu: e => { e.preventDefault(); more.click(); } }),
    icon(s.pinned ? 'pin' : own ? 'fork' : 'chat'), el('span', { class: 'name' }, s.title),
    run && el('i', { class: run.pending ? 'dot busy' : 'pulse amber', role: 'img', 'aria-label': run.pending ? 'Waits for your answer' : 'Working', title: run.pending ? 'Waits for your answer' : 'Working' }), (s.tags || []).slice(0, 2).map(t => el('span', { class: 'tag' }, t)), more);
}

const menu = s => [menuItem('Rename, tag or move…', () => editSession(s)),
  menuItem(s.pinned ? 'Unpin' : 'Pin to the top', () => change(s, { pinned: !s.pinned })),
  menuItem('Copy as a new chat', () => forkSession(s.id)), menuItem('Export…', () => exportDialog(s.id)), el('hr'), menuItem('Archive', () => archive(s))];

export async function forkSession(id) {
  const s = await api(`/api/sessions/${id}/fork`, {});
  await refreshSessions();
  await openSession(s.id);
}

// ---- the other projects ----

let projects = [];
const unfolded = new Map(); // path of a project to its chats
const nameOf = path => path.split(/[\\/]/).filter(Boolean).pop() || path;

async function enter(path, id) {
  await api('/api/project', { name: path });
  if (id) localStorage.setItem('session', id); else localStorage.removeItem('session');
  location.reload();
}

const heading = (path, props, ...kids) => el('li', { class: 'folder project', title: path, ...props }, icon('folder'), el('span', { class: 'name' }, nameOf(path)), ...kids);

function group(path) {
  const chats = unfolded.get(path);
  const head = heading(path, press(async () => {
    if (!unfolded.delete(path)) unfolded.set(path, await api('/api/projects/chats?' + new URLSearchParams({ path })));
    renderSessions();
  }, { role: 'button', 'aria-expanded': String(!!chats) }), icon('next'));
  if (!chats) return [head];
  return [head, ...chats.map(s => el('li', press(() => enter(path, s.id), { title: s.title }), icon('chat'), el('span', { class: 'name' }, s.title))), el('li', press(() => enter(path)), el('span', { class: 'name muted' }, 'Open this project'))];
}

export function renderSessions() {
  const q = $('filter').value.trim(), here = document.activeElement?.closest?.('#sessions li')?.dataset.id;
  const found = q ? rank(q, state.sessions, s => [s.title, s.folder, ...(s.tags || [])].filter(Boolean).join(' ')) : state.sessions;
  const list = found.slice(0, LIMIT), out = [], label = name => out.push(el('li', { class: 'folder' }, name));
  if (q) out.push(...list.map(row));
  else {
    const pinned = list.filter(s => s.pinned), rest = list.filter(s => !s.pinned);
    if (projects.length) out.push(heading(state.info.project, { 'aria-current': 'true' }));
    if (pinned.length) { label('Pinned'); out.push(...pinned.map(row)); }
    for (const f of [...new Set(rest.map(s => s.folder || ''))].sort((a, b) => a.localeCompare(b))) {
      if (f || pinned.length) label(f || 'Chats');
      out.push(...rest.filter(s => (s.folder || '') === f).map(row));
    }
  }
  if (found.length > LIMIT) out.push(el('li', { class: 'folder' }, `${found.length - LIMIT} more. Search to find them.`));
  if (q && hitsFor === q && hits.length) {
    label('In messages');
    out.push(...hits.map(h => el('li', press(() => openSession(h.id, h.msg), { class: 'hit' }), el('span', {}, h.title), el('p', { class: 'ell', title: h.text }, h.text))));
  }
  if (!list.length && !(q && hits.length)) out.push(el('li', { class: 'folder' }, q ? 'Nothing found' : 'No chats yet'));
  if (!q) {
    out.push(...projects.flatMap(group));
    out.push(el('li', press(archived, { class: 'quiet' }), el('span', { class: 'name' }, 'Archived chats')), el('li', press(importFile, { class: 'quiet' }), el('span', { class: 'name' }, 'Import a chat')));
  }
  $('sessions').replaceChildren(...out);
  if (here) [...$('sessions').children].find(n => n.dataset.id === here)?.focus();
  $('title').textContent = state.sess?.title || 'New chat';
  $('title').disabled = $('chat-more').disabled = $('btn-export').disabled = !state.sess;
  showSteps();
}

const search = later(guard(async () => {
  const q = $('filter').value.trim();
  if (q.length < 2) return;
  const found = await api('/api/search?' + new URLSearchParams({ q }));
  if ($('filter').value.trim() !== q) return; // typed on meanwhile
  [hits, hitsFor] = [found, q];
  renderSessions();
}), 250);

// ---- what can be done with a chat ----

async function change(s, patch) {
  await api('/api/sessions/' + s.id, patch, 'PATCH');
  if (s.id === sid()) Object.assign(state.sess, patch);
  await refreshSessions();
}

async function archive(s) {
  await api('/api/sessions/' + s.id, undefined, 'DELETE');
  if (s.id === sid()) newSession();
  await refreshSessions();
  toast('Moved to the archived chats');
}

export function editSession(s) {
  const title = el('input', { value: s.title }), folder = el('input', { value: s.folder || '', placeholder: 'None' });
  const tags = el('input', { value: (s.tags || []).join(', '), placeholder: 'Separate them with commas' });
  const pinned = el('input', { type: 'checkbox', checked: !!s.pinned });
  modal(el('h3', {}, 'Chat'), el('form', { onsubmit: guard(async e => {
    e.preventDefault();
    if (!title.value.trim()) return title.focus();
    await change(s, { title: title.value.trim(), folder: folder.value.trim(), pinned: pinned.checked, tags: [...new Set(tags.value.split(',').map(t => t.trim()).filter(Boolean))] });
    $('modal').close();
  }) }, el('label', {}, 'Title', title), el('label', {}, 'Folder', folder), el('label', {}, 'Tags', tags), el('label', { class: 'check' }, pinned, 'Pin to the top'),
    el('div', { class: 'row end' }, el('button', { class: 'primary' }, 'Save'))));
  title.select();
}

export function exportDialog(id) {
  if (!id) return toast('There is nothing to export yet');
  const title = state.sessions.find(s => s.id === id)?.title || state.sess?.title || '';
  const name = title.replace(/[^\p{L}\p{N}]+/gu, '-').replace(/^-|-$/g, '').slice(0, 60) || 'chat';
  const numbers = el('input', { type: 'checkbox', checked: true });
  const save = format => guard(async () => {
    const res = await raw(`/api/sessions/${id}/export?format=${format}&metrics=${numbers.checked ? 1 : 0}`);
    await download(`${name}.${format}`, await res.text());
  });
  modal(el('h3', {}, 'Export this chat'), el('p', {}, 'Markdown and text hold the version you see. JSON holds every version and can be imported again.'),
    el('label', { class: 'check' }, numbers, 'Include speed, tokens and times'),
    el('div', { class: 'row end' }, el('button', { onclick: save('md') }, 'Markdown'), el('button', { onclick: save('txt') }, 'Text'), el('button', { onclick: save('json') }, 'JSON')));
}

export async function importChat(chat) {
  const s = await api('/api/import', chat);
  await refreshSessions();
  await openSession(s.id);
}

const importFile = () => pickFile('.json', async content => {
  let chat;
  try { chat = JSON.parse(content); } catch { throw new Error('This file is not a chat that was exported as JSON'); }
  await importChat(chat);
});

const archived = guard(async () => {
  const list = await api('/api/archive');
  const back = s => guard(async () => { await api(`/api/archive/${s.id}/restore`, {}); await refreshSessions(); await archived(); });
  const gone = s => guard(async () => {
    if (!await sure('Delete this chat for good?', `“${s.title}” cannot be brought back.`, 'Delete')) return;
    await api('/api/archive/' + s.id, undefined, 'DELETE');
    await archived();
  });
  modal(el('h3', {}, 'Archived chats'), ...list.length ? list.map(s => el('div', { class: 'row' }, el('span', { class: 'grow ell', title: s.title }, s.title),
    el('span', { class: 'muted' }, new Date(s.updated * 1000).toLocaleDateString()), el('button', { onclick: back(s) }, 'Restore'), el('button', { onclick: gone(s) }, 'Delete')))
    : [el('p', { class: 'muted' }, 'Nothing is archived.')]);
});

export function initSessions() {
  $('new').onclick = newSession;
  $('title').onclick = () => editSession(state.sess);
  $('chat-more').onclick = () => openPop($('chat-more'), 'This chat', [...menu(state.sess), el('hr'), ...[['Go back to an earlier point', 'rewind'], ['What fills the context', 'context'], ['Worktrees', 'worktree']].map(([label, name]) => menuItem(label, () => tell('slash', name)))], 240);
  $('btn-export').onclick = () => exportDialog(sid());
  $('back').onclick = goBack;
  $('forward').onclick = goForward;
  let asked = false;
  on('server', () => {
    if (!state.info.desktop || asked) return;
    asked = true;
    api('/api/projects').then(list => { projects = list; renderSessions(); }, toast);
  });
  $('filter').oninput = () => { renderSessions(); search(); };
  on('session', renderSessions);
}
