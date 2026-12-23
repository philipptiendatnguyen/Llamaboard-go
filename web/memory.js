// The Memory panel: what the next model gets to see, what is pinned in this chat, and the notes of the project.
import { $, el, state, sid, api, toast, guard, modal, sure, on, later, tell } from './core.js';
import { icon } from './icons.js';
import { count, savedShare, rank } from './stats.js';
import { pref } from './prefs.js';
import { setChoice } from './picker.js';
import { shown } from './layout.js';
import { DEPTHS } from './card.js';

const KINDS = ['fact', 'constraint', 'decision'];
const kindSelect = value => el('select', { 'aria-label': 'Kind' }, KINDS.map(k => el('option', { value: k, selected: k === value }, k)));
const small = (name, label, run, pressed) => el('button', { type: 'button', class: 'ic', title: label, 'aria-label': label, 'aria-pressed': pressed === undefined ? undefined : String(pressed), onclick: guard(run) }, icon(name));
const empty = note => el('li', { class: 'muted' }, note);

// ---- facts pinned in the open chat ----

async function saveFacts(facts) {
  await api(`/api/sessions/${sid()}/facts`, facts, 'PUT');
  state.sess.facts = facts;
  load();
}

// pinDialog adds a fact, or changes one. It can go into the project notes instead, which every chat sees.
export function pinDialog(value = '', msg = '', fact = null) {
  const input = el('textarea', { rows: 4, maxLength: 1000, value: value.replace(/\s+/g, ' ').slice(0, 1000), 'aria-label': 'Text' }), kind = kindSelect(fact?.kind);
  const wide = el('input', { type: 'checkbox', disabled: !sid(), checked: !sid() });
  modal(el('h3', {}, fact ? 'Change what is pinned' : 'Pin to the memory'), el('p', { class: 'muted' }, 'Pinned text goes to every model that answers here, at every memory depth but off. It is never shortened.'),
    el('form', { onsubmit: guard(async e => {
      e.preventDefault();
      const words = input.value.trim();
      if (!words) return input.focus();
      if (wide.checked) await api('/api/notes', { op: 'add', text: words, pin: true });
      else {
        const facts = state.sess.facts || [], next = { id: fact?.id || Math.random().toString(36).slice(2, 10), kind: kind.value, text: words, msg: msg || undefined };
        await saveFacts(fact ? facts.map(f => f.id === fact.id ? { ...f, ...next } : f) : [...facts, next]);
      }
      $('modal').close();
      toast('Pinned');
      load();
    }) }, input, el('div', { class: 'row wrap' }, kind, !fact && el('label', { class: 'check' }, wide, 'For every chat in this project')), el('div', { class: 'row end' }, el('button', { class: 'primary' }, fact ? 'Save' : 'Pin'))));
  input.focus();
}

const factRow = f => el('li', {}, el('span', { class: 'tag' }, f.kind), el('span', {}, f.text),
  small('edit', 'Change', () => pinDialog(f.text, f.msg, f)), small('close', 'Remove', () => saveFacts(state.sess.facts.filter(x => x.id !== f.id))));

// ---- project notes ----

let notes = { notes: [], facts: [] };
const find = el('input', { type: 'search', placeholder: 'Search notes and pinned facts of all chats', 'aria-label': 'Search notes', oninput: () => drawNotes() });
const noteList = el('ul', { class: 'list facts' });
const adding = el('input', { class: 'grow', placeholder: 'A new note', maxLength: 2000, 'aria-label': 'A new note' });

const note = body => guard(async () => { await api('/api/notes', body); await loadNotes(); })();
async function loadNotes() { notes = await api('/api/notes'); drawNotes(); }

function noteRow(n) {
  const edit = () => {
    const input = el('textarea', { rows: 4, value: n.text, 'aria-label': 'Note' });
    modal(el('h3', {}, 'Change the note'), input, el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
      await api('/api/notes', { op: 'edit', id: n.id, text: input.value, pin: n.pin });
      $('modal').close();
      await loadNotes();
    }) }, 'Save')));
  };
  return el('li', {}, el('span', {}, n.text), small('pin', n.pin ? 'Sent with every chat. Click to unpin' : 'Send with every chat', () => note({ op: 'edit', id: n.id, text: n.text, pin: !n.pin }), n.pin),
    small('cont', 'Put into the message box', () => tell('input', $('input').value + n.text)), small('edit', 'Change', edit), small('close', 'Delete', () => note({ op: 'delete', id: n.id })));
}

function drawNotes() {
  const q = find.value, own = rank(q, notes.notes, n => n.text), others = q.trim() ? rank(q, notes.facts, f => f.text + ' ' + f.title).filter(f => f.session !== sid()).slice(0, 20) : [];
  noteList.replaceChildren(...own.length || others.length ? own.map(noteRow) : [empty(q ? 'Nothing found' : 'No notes yet')],
    ...others.map(f => el('li', {}, el('span', { class: 'tag' }, f.kind), el('span', {}, f.text, el('br'), el('span', { class: 'muted' }, f.title)), small('pin', 'Keep for the whole project', () => note({ op: 'add', text: f.text, pin: true })))));
}

// ---- what the next message carries ----

function depths(r) {
  const rows = DEPTHS.map(([id, label, note]) => {
    const m = r.modes[id], share = savedShare(m.saved, m.sent);
    const cells = [el('button', { type: 'button', class: 'bare', title: note, 'aria-pressed': String(id === r.depth), onclick: () => setChoice({ memory: id }) }, label),
      el('span', { class: m.error ? 'err' : '', title: m.error || '' }, `${r.exact ? '' : '≈ '}${count(m.sent)}`), `${m.kept} of ${m.turns}`, share >= 0.5 ? share.toFixed(share < 10 ? 1 : 0) + '%' : '—'];
    return el('tr', { class: id === r.depth ? 'on' : '' }, cells.map(c => el('td', {}, c)));
  });
  return [el('h3', {}, 'What the next message carries'), el('table', { class: 'data' }, el('tr', {}, ['Depth', 'Tokens', 'Turns in full', 'Saved'].map(h => el('th', {}, h))), rows),
    r.modes[r.depth].error && el('p', { class: 'err' }, r.modes[r.depth].error),
    el('p', { class: 'muted' }, r.n_ctx ? `The window holds ${count(r.n_ctx)} tokens. ${count(r.reserve)} of them stay free for the reply.` : 'The server does not say how large its window is.')];
}

function budget(c) {
  const used = c.parts.reduce((n, p) => n + p.tokens, 0), bar = el('div', { id: 'ctxbar' });
  c.parts.forEach((p, i) => {
    const s = el('span', { class: 'p' + i, title: `${p.name}: ${p.tokens}` });
    s.style.width = Math.min(100, 100 * p.tokens / (c.n_ctx || used || 1)) + '%';
    bar.append(s);
  });
  const free = Math.max(0, (c.n_ctx || 0) - used - (c.think || 0) - (c.answer || 0));
  return [el('h3', {}, 'What fills the context'), bar, el('dl', { class: 'pairs' }, c.parts.flatMap((p, i) => [el('dt', {}, el('i', { class: 'pip p' + i }), p.name), el('dd', {}, count(p.tokens))]),
    el('dt', {}, 'together'), el('dd', {}, (c.exact ? '' : '≈ ') + count(used)), ...c.n_ctx ? [['room for thinking', c.think ? count(c.think) : 'no fixed limit'], ['room for the answer', count(c.answer)], ['free', count(free)]].flatMap(([k, v]) => [el('dt', {}, k), el('dd', {}, v)]) : []),
    c.shortened && el('p', { class: 'muted' }, 'Older turns are shortened to fit.'), c.deferred?.length > 0 && el('details', {}, el('summary', {}, `${c.deferred.length} tools by name only, ${count(c.deferred_tokens)} tokens saved`), el('p', {}, 'The model looks one up when it needs it: ' + c.deferred.join(', '))),
    c.by_text && el('p', { class: 'muted' }, 'This model writes its tool calls as text. They are read, repaired and checked before anything runs.'), c.error && el('p', { class: 'err' }, c.error)];
}

const names = (title, items) => items.length > 0 && [el('h3', {}, title), el('ul', { class: 'list facts' }, items.map(x => el('li', {}, el('span', { class: 'mono' }, x))))];
const preview = (title, content) => content && el('details', {}, el('summary', {}, title), el('pre', { class: 'out' }, content));

const session = el('div'), always = el('div');
const load = later(guard(async () => {
  if (!shown('memory')) return;
  const id = sid();
  loadNotes().catch(toast);
  api('/api/memory?' + new URLSearchParams({ s: id })).then(m => always.replaceChildren(preview('Files the model always reads', m.loaded) || ''));
  if (!id) return session.replaceChildren(el('p', { class: 'muted' }, 'What this chat remembers shows up here after the first message.'));
  const as = pref('chat') ? '' : '?agent=1', [r, c] = await Promise.all([api(`/api/sessions/${id}/memory${as}`), api(`/api/sessions/${id}/context${as}`)]);
  if (id !== sid()) return;
  session.replaceChildren(...[depths(r), el('h3', {}, 'Pinned in this chat'), el('ul', { class: 'list facts' }, r.facts.length ? r.facts.map(factRow) : empty('Nothing is pinned. Pin facts, rules and decisions that every model has to know.')),
    el('div', { class: 'row' }, el('button', { type: 'button', onclick: () => pinDialog() }, 'Pin something'),
      el('button', { type: 'button', title: 'The model writes a summary that replaces the older turns', disabled: state.running, onclick: guard(() => api(`/api/sessions/${id}/compact`, {})) }, 'Summarise now')),
    names('Changed files', r.files), names('Still failing', r.failing), budget(c),
    preview('The shared memory as it is sent', r.ledger), preview('The note to the next model', r.handoff)].flat(2).filter(Boolean));
}), 150);

export function initMemory() {
  $('memory').append(session, el('h3', {}, 'Project notes'), el('p', { class: 'muted' }, 'Kept on this computer for every chat in this folder. Pinned notes are always sent, the others only when a model looks for them.'),
    find, noteList, el('form', { class: 'row', onsubmit: e => { e.preventDefault(); if (adding.value.trim()) note({ op: 'add', text: adding.value, pin: false }); adding.value = ''; } }, adding, el('button', {}, 'Add')),
    always, el('div', { class: 'row end' }, el('button', { type: 'button', onclick: guard(async () => {
      if (await sure('Clear all project notes?', 'The file is kept beside the new one, so it can be brought back by hand.', 'Clear')) await note({ op: 'reset' });
    }) }, 'Clear the notes')));
  on('tab', name => { if (name === 'memory') load(); });
  for (const name of ['session', 'choice', 'server']) on(name, load);
  on('status', is => { if (!is) load(); });
}
