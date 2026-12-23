// The task board that all chats and agents of a project share.
import { $, el, api, guard, modal, on } from './core.js';
import { icon } from './icons.js';
import { openSession } from './sessions.js';

const COLUMNS = [['todo', 'To do'], ['doing', 'In progress'], ['done', 'Done']];
const MOVES = { todo: [['take', 'Start'], ['done', 'Done']], doing: [['drop', 'Back'], ['done', 'Done']], done: [['drop', 'Again']] };

const box = el('div', { class: 'board' });
const act = body => guard(async () => draw(await api('/api/board', body)));

function card(c) {
  const edit = () => {
    const words = el('textarea', { rows: 3, value: c.text, 'aria-label': 'Task' }), note = el('textarea', { rows: 3, value: c.note || '', 'aria-label': 'Note', placeholder: 'A note' });
    node.replaceChildren(words, note, el('div', { class: 'row' }, el('button', { type: 'button', class: 'primary', onclick: () => act({ op: 'edit', id: c.id, text: words.value, note: note.value })() }, 'Save')));
    words.focus();
  };
  const small = (name, label, run) => el('button', { type: 'button', class: 'ic', title: label, 'aria-label': label, onclick: run }, icon(name));
  const node = el('div', { class: 'task' }, el('p', {}, c.text), c.note && el('p', { class: 'muted' }, c.note), c.by && (c.owner ? el('button', { type: 'button', class: 'bare tag', title: 'Open this chat', onclick: guard(async () => { await openSession(c.owner); $('modal').close(); }) }, c.by) : el('span', { class: 'tag' }, c.by)),
    el('div', { class: 'row' }, MOVES[c.status].map(([op, label]) => el('button', { type: 'button', onclick: act({ op, id: c.id }) }, label)), el('span', { class: 'grow' }), small('edit', 'Change', edit), small('close', 'Remove', act({ op: 'remove', id: c.id }))));
  return node;
}

function draw(cards) {
  if (box.querySelector('textarea') && document.activeElement?.closest('.task textarea')) return; // someone is changing a task
  box.replaceChildren(...COLUMNS.map(([status, label]) => { const list = cards.filter(c => c.status === status); return el('section', { 'aria-label': label }, el('h3', {}, `${label} ${list.length || ''}`), list.map(card)); }));
}

export const openBoard = guard(async () => {
  draw(await api('/api/board'));
  const words = el('input', { class: 'grow', maxLength: 2000, placeholder: 'A new task', 'aria-label': 'A new task' });
  modal(el('h3', {}, 'Board'), el('p', { class: 'muted' }, 'Every chat and agent in this project sees these tasks, takes one and marks it done.'), el('form', { class: 'row', onsubmit: guard(async e => {
    e.preventDefault();
    if (!words.value.trim()) return;
    draw(await api('/api/board', { op: 'add', text: words.value }));
    words.value = '';
  }) }, words, el('button', { class: 'primary' }, 'Add')), box);
  $('modal').className = 'broad';
  words.focus();
});

export function initBoard() { on('board', cards => { if (box.isConnected) draw(cards || []); }); }
