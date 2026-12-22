// The chats: which one is open, and the list with search, folders, tags, archive, import and export.
import { $, el, state, sid, api, raw, toast, guard, modal, sure, on, tell, download, pickFile, later } from './core.js';
import { icon } from './icons.js';
import { rank } from './stats.js';
import { choice, openPop, menuItem } from './picker.js';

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

export async function openSession(id, msg) {
  if (id !== sid() || !state.running) await read(id);
  $('layout').classList.remove('show-left');
  if (msg) tell('jump', msg);
}

export async function reloadSession() { if (sid()) await read(sid()); }

// newSession only clears the page. The chat is created with its first message, so no empty ones pile up.
export function newSession() {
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
  return el('li', press(() => openSession(s.id), { class: s.id === sid() ? 'on' : '', title: s.title, 'data-id': s.id }), el('span', {}, s.title),
    state.busy.has(s.id) && el('i', { class: 'pulse', title: 'A reply is being written' }), (s.tags || []).slice(0, 2).map(t => el('span', { class: 'tag' }, t)), more);
}

const menu = s => [menuItem('Rename, tag or move…', () => editSession(s)),
  menuItem(s.pinned ? 'Unpin' : 'Pin to the top', () => change(s, { pinned: !s.pinned })),
  menuItem('Export…', () => exportDialog(s.id)), el('hr'), menuItem('Archive', () => archive(s))];

export function renderSessions() {
  const q = $('filter').value.trim(), here = document.activeElement?.closest?.('#sessions li')?.dataset.id;
  const found = q ? rank(q, state.sessions, s => [s.title, s.folder, ...(s.tags || [])].filter(Boolean).join(' ')) : state.sessions;
  const list = found.slice(0, LIMIT), out = [], label = name => out.push(el('li', { class: 'folder' }, name));
  if (q) out.push(...list.map(row));
  else {
    const pinned = list.filter(s => s.pinned), rest = list.filter(s => !s.pinned);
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
  if (!out.length) out.push(el('li', { class: 'folder' }, q ? 'Nothing found' : 'No chats yet'));
  $('sessions').replaceChildren(...out);
  if (here) [...$('sessions').children].find(n => n.dataset.id === here)?.focus();
  $('title').textContent = state.sess?.title || 'New chat';
  $('title').disabled = !state.sess;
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
  $('btn-archive').onclick = archived;
  $('import').onclick = importFile;
  $('filter').oninput = () => { renderSessions(); search(); };
  on('session', renderSessions);
}
