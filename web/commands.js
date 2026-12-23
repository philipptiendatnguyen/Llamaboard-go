// Slash commands, the command palette and the list of keys.
import { DEPTHS } from './card.js';
import { $, el, state, sid, api, toast, guard, modal, on, tell, later, copy } from './core.js';
import { codeBlock } from './md.js';
import { shortModel, rank } from './stats.js';
import { pref, setPref, PRESETS, setPreset } from './prefs.js';
import { choice, setChoice, pickModel, openPicker, endpoints, serverView, look, TIERS, everyModel } from './picker.js';
import { openRight, openDock } from './layout.js';
import { ensureSession, openSession, newSession, exportDialog, forkSession } from './sessions.js';
import { openBoard } from './board.js';
import { doctor } from './access.js';
import { words } from './work.js';
import { post } from './chat.js';
import { setMode } from './composer.js';
import { openSettings, PAGES } from './settings.js';
import { openLab } from './lab.js';

const q = () => new URLSearchParams({ s: sid() });
const list = (title, items) => modal(el('h3', {}, title), ...items.length ? items : [el('p', { class: 'muted' }, 'Nothing is set up.')]);

// Skills are commands too. The app carries them out: the message goes to it as it is typed.
let skills = [];
const loadSkills = later(async () => { try { skills = await api('/api/skills?' + q()); } catch { /* the last ones stay */ } }, 300);

// work asks for something that needs tools.
async function work(content) {
  if (state.running) return toast('Wait for the reply, or stop it with Esc');
  if (pref('chat')) await setMode(state.sess?.mode || state.info.mode || 'ask');
  await post({ content });
}

// goBack puts the chat and the files back as they were before a message, once the user has seen what that changes.
const goBack = guard(async p => {
  if (state.running) return toast('Stop the reply first');
  const id = sid(), files = await api(`/api/sessions/${id}/rewind`, { msg: p.msg, dry: true }) || [], view = el('div', { class: 'md' });
  view.innerHTML = files.map(f => codeBlock('diff', f.diff || f.path)).join('');
  modal(el('h3', {}, 'Go back to before this message?'), el('p', {}, files.length ? `${files.length} file${files.length === 1 ? ' is' : 's are'} put back as shown.` : 'No file changes. Only the conversation moves back.'), view,
    el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
      await api(`/api/sessions/${id}/rewind`, { msg: p.msg, dry: false });
      $('modal').close();
      await openSession(id);
      tell('input', p.text);
    }) }, 'Go back')));
});

async function rewind() {
  if (!sid()) return toast('There is nothing to rewind yet');
  const points = await api(`/api/sessions/${sid()}/checkpoints`);
  list('Go back to before a message', (points || []).reverse().map(p => el('button', { class: 'row', onclick: () => goBack(p) }, el('span', { class: 'grow ell' }, p.text), el('span', { class: 'muted' }, `${p.files} files`))));
}

const copyLast = guard(async () => {
  const byId = new Map((state.sess?.msgs || []).map(m => [m.id, m]));
  let m = byId.get(state.sess?.head);
  while (m && !(m.role === 'assistant' && words(m).text.trim())) m = byId.get(m.parent);
  if (!m) return toast('There is no answer to copy yet');
  await copy(words(m).text.trim());
});

const compact = async () => { if (sid()) await api(`/api/sessions/${sid()}/compact`, {}); else toast('There is nothing to summarise yet'); };

export async function worktrees() {
  const g = await api('/api/git?' + q());
  if (!g.repo) return toast('This project is not a git repository');
  const id = await ensureSession(), name = el('input', { class: 'grow mono', placeholder: 'new-branch', 'aria-label': 'Name of the new branch' });
  const op = body => guard(async () => { await api('/api/git/worktree', { s: id, ...body }); await openSession(id); await worktrees(); });
  modal(el('h3', {}, `Worktrees, now on ${g.branch || 'no branch'}`), ...(g.worktrees || []).map(w => el('div', { class: 'row' }, el('span', { class: 'grow ell mono', title: w.path }, `${w.branch || '?'}  ${w.path}`),
    w.path === g.root ? el('span', { class: 'tag' }, 'In use') : el('button', { onclick: op({ op: 'switch', path: w.path }) }, 'Use here'), w.path !== g.root && el('button', { onclick: op({ op: 'remove', path: w.path }) }, 'Remove'))),
  el('form', { class: 'row end', onsubmit: e => { e.preventDefault(); op({ op: 'create', branch: name.value.trim() })(); } }, name, el('button', {}, 'Create')), g.status ? el('pre', {}, g.status) : '');
}

// name: what it does, how, and whether it takes the text behind the command
const COMMANDS = {
  help: ['Commands and keys', () => showKeys()],
  model: ['Model and effort', openPicker],
  diff: ['Review the changes', () => openRight('diff')],
  rewind: ['Go back, files included', rewind],
  resume: ['Open another chat', () => openPalette()],
  fork: ['Copy this chat', () => sid() ? forkSession(sid()) : toast('There is nothing to copy yet')],
  context: ['What fills the context', () => openRight('memory')],
  compact: ['Summarise the older turns', compact],
  worktree: ['Git worktrees', worktrees],
  hooks: ['Commands that run by themselves', () => openSettings('Tools')],
  skills: ['Skills and what they cost', () => openSettings('Tools')],
  mcp: ['MCP servers', () => openRight('connect')],
  agents: ['Agents at work for this chat', () => openRight('env')],
  board: ['Tasks that all agents share', openBoard],
  schedule: ['Tasks at set times', () => openSettings('Schedules')],
  remote: ['Use it from a phone', () => openSettings('Remote')],
  doctor: ['Check that everything works', doctor],
  memory: ['Shared memory and project notes', () => openRight('memory')],
  export: ['Save this chat to a file', () => exportDialog(sid())],
  compare: ['One prompt, several models', rest => openLab('Compare', rest), true],
  bench: ['Measure a model', () => openLab('Benchmark')],
  settings: ['Settings', () => openSettings()],
};

export const slashList = () => [...skills.filter(k => k.menu && !COMMANDS[k.name]).map(k => ({ name: k.name, help: [k.hint, k.description].filter(Boolean).join('  '), skill: true })), ...Object.entries(COMMANDS).map(([name, [help]]) => ({ name, help }))];
export const runSlash = guard(async (name, rest) => {
  if (!COMMANDS[name]) return work(`/${name} ${rest || ''}`.trim());
  const [, run, takesRest] = COMMANDS[name];
  await run(rest);
  if (rest?.trim() && !takesRest) tell('input', rest);
});

// ---- keys ----

const KEYS = [['Enter', 'Send'], ['Ctrl Enter', 'Hand it over while the model works'], ['Shift Enter', 'New line'], ['Up, Down', 'Earlier messages'], ['Esc', 'Stop the reply, close what is open'], ['Ctrl K', 'Go to anything'], ['Ctrl N', 'New chat (Alt N in a browser)'], ['Ctrl /', 'To the message box'],
  ['Ctrl Shift M', 'Model and effort'], ['1 to 9', 'Pick a model in that list'], ['Ctrl B', 'Chats'], ['Alt Left, Right', 'Back and forward through the chats'], ['Ctrl Shift B', 'Environment, connectors, changes'], ['Alt 1 to 9', 'Pinned model of that number'], ['Ctrl `', 'Terminal'], ['Ctrl J', 'Requests'], ['Ctrl ,', 'Settings'], ['J, K', 'Next and last change'], ['A, X', 'Accept or reject it'], ['?', 'This list']];
const mac = /Mac|iP/.test(navigator.platform);

export function showKeys() {
  modal(el('h3', {}, 'Keys'), el('div', { class: 'keys' }, KEYS.flatMap(([keys, what]) => [el('span', {}, keys.split(' ').map(k => /^(to|,)$/.test(k) ? k + ' ' : el('kbd', {}, mac && k === 'Ctrl' ? '⌘' : k.replace(',', '') || ','))), el('span', {}, what)])),
    el('h3', {}, 'Commands'), el('div', { class: 'keys' }, slashList().flatMap(c => [el('span', { class: 'mono' }, '/' + c.name), el('span', {}, c.help)])));
}

// ---- palette ----

let entries = [], pick = 0;

function collect() {
  const now = choice(), go = (label, hint, run) => ({ label, hint, run });
  return [go('New chat', 'Ctrl N', newSession), ...state.sessions.map(s => go(s.title, s.folder || 'chat', () => openSession(s.id))),
    ...everyModel().map(m => go(shortModel(m.model), `model on ${m.server}`, () => pickModel(m.endpoint, m.model))),
    ...Object.entries(TIERS).map(([id, name]) => go(`Effort: ${name}`, 'effort', () => setChoice({ effort: id }))), go(now.ultra ? 'Ultracode off' : 'Ultracode on', 'effort', () => setChoice({ ultra: !now.ultra })),
    ...DEPTHS.map(([id, name, note]) => go(`Shared memory: ${name}`, note, () => setChoice({ memory: id }))),
    ...Object.keys(PRESETS).map(name => go(`Sampling: ${name}`, 'preset', () => setPreset(name))), go('Sampling: server defaults', 'preset', () => setPreset('')),
    ...[['dark', 'Dark'], ['light', 'Light'], ['system', 'Like the system']].map(([id, name]) => go(`Theme: ${name}`, 'theme', () => setPref('theme', id))),
    ...['env', 'connect', 'diff', 'files', 'plan', 'memory', 'monitor', 'engine'].map(tab => go(document.querySelector(`[data-group=right] [data-tab=${tab}]`).textContent, 'panel', () => openRight(tab))), go('Terminal', 'Ctrl `', () => openDock('term')), go('Requests', 'Ctrl J', () => openDock('wire')),
    ...PAGES.map(name => go(`Settings: ${name}`, 'settings', () => openSettings(name))), go('Keys', '?', showKeys),
    ...slashList().map(c => go('/' + c.name, c.help, () => runSlash(c.name, '')))];
}

function fill() {
  const found = rank($('pal-q').value, entries, p => p.label + ' ' + p.hint).slice(0, 50);
  pick = Math.max(0, Math.min(pick, found.length - 1));
  $('pal-list').replaceChildren(...found.length ? found.map((p, i) => el('li', { role: 'option', id: 'pal-' + i, 'aria-selected': String(i === pick), class: i === pick ? 'on' : '', onclick: () => { $('palette').close(); guard(p.run)(); } },
    el('span', { class: 'grow ell' }, p.label), el('span', { class: 'muted ell' }, p.hint))) : [el('li', { class: 'muted' }, 'Nothing found')]);
  $('pal-q').setAttribute('aria-activedescendant', 'pal-' + pick);
  $('pal-list').children[pick].scrollIntoView({ block: 'nearest' });
}

export function openPalette() {
  entries = collect();
  pick = 0;
  $('pal-q').value = '';
  if (!$('palette').open) $('palette').showModal();
  fill();
  for (const e of endpoints()) { // servers nobody has asked yet
    if (serverView(e.id)?.id !== e.id) look(e.id).then(() => { if ($('palette').open) { entries = collect(); fill(); } }, () => {});
  }
}

export function initCommands() {
  $('btn-palette').onclick = openPalette;
  $('btn-lab').onclick = () => openLab('Compare');
  $('btn-settings').onclick = () => openSettings();
  $('conn').onclick = $('status-chip').onclick = () => openSettings('Servers');
  $('p-copy').onclick = copyLast;
  $('p-review').onclick = () => runSlash('review');
  $('p-audit').onclick = () => runSlash('audit');
  $('p-board').onclick = openBoard;
  $('p-compact').onclick = guard(compact);
  const list = () => $('btn-list').setAttribute('aria-pressed', String(pref('checklist', true)));
  $('btn-list').onclick = () => setPref('checklist', !pref('checklist', true));
  on('prefs', key => { if (key === 'checklist') list(); });
  on('server', () => { list(); loadSkills(); });
  on('session', loadSkills);
  on('mcp', loadSkills); // their prompts are commands
  on('status', is => { if (!is) loadSkills(); }); // it may have written one
  on('rewind', goBack);
  $('pal-q').oninput = () => { pick = 0; fill(); };
  $('pal-q').onkeydown = e => {
    const step = { ArrowDown: 1, ArrowUp: -1 }[e.key];
    if (step) pick += step;
    else if (e.key !== 'Enter') return;
    e.preventDefault();
    if (step) fill(); else $('pal-list').children[pick].click();
  };
  for (const id of ['palette', 'modal', 'ask']) $(id).addEventListener('click', e => { if (e.target === e.currentTarget) e.target.close(); }); // beside the box
  on('slash', name => runSlash(name, ''));
  on('settings', openSettings);
}
