// Slash commands, the command palette and the list of keys.
import { $, el, state, sid, api, toast, guard, modal, on, tell } from './core.js';
import { shortModel, rank } from './stats.js';
import { pref, setPref, PRESETS, setPreset } from './prefs.js';
import { choice, setChoice, pickModel, openPicker, everyModel, endpoints, serverView, look, TIERS } from './picker.js';
import { openRight, openDock } from './layout.js';
import { ensureSession, openSession, newSession, refreshSessions, exportDialog } from './sessions.js';
import { post } from './chat.js';
import { setMode } from './composer.js';
import { DEPTHS } from './card.js';
import { openSettings, PAGES } from './settings.js';
import { openLab } from './lab.js';

const q = () => new URLSearchParams({ s: sid() });
const list = (title, items) => modal(el('h3', {}, title), ...items.length ? items : [el('p', { class: 'muted' }, 'Nothing is set up.')]);

const skillRows = skills => skills.map(k => el('div', {}, el('div', { class: 'row' }, el('strong', { class: 'grow' }, k.name), el('span', { class: 'mono muted' }, `~${k.tokens} tokens`)),
  el('p', { class: 'muted' }, k.description), (k.issues || []).map(i => el('p', { class: 'warn' }, i))));
const skills = async () => await api('/api/skills?' + q()) || [];

export async function mcpList() {
  return Object.entries(await api('/api/mcp') || {}).map(([name, v]) => el('div', {}, el('strong', {}, name), v.error ? el('p', { class: 'err' }, v.error)
    : el('p', { class: 'muted mono' }, [...v.tools || [], ...v.resources || [], ...v.prompts || []].join('  ') || 'no tools'), !v.error && el('p', { class: 'muted' }, `${(v.resources || []).length} resources, ${(v.prompts || []).length} prompts`)));
}

// work asks for something that needs tools.
async function work(content) {
  if (pref('chat')) await setMode('ask');
  await post({ content });
}

async function rewind() {
  if (!sid()) return toast('There is nothing to rewind yet');
  const id = sid(), points = await api(`/api/sessions/${id}/checkpoints`);
  list('Go back to before a message', (points || []).reverse().map(p => el('button', { class: 'row', onclick: guard(async () => {
    const files = await api(`/api/sessions/${id}/rewind`, { msg: p.msg, dry: true }) || [];
    modal(el('h3', {}, 'Go back to before this message?'), el('p', {}, files.length ? `${files.length} file(s) are put back as they were.` : 'No file changes. Only the conversation moves back.'), files.map(f => el('pre', {}, f.diff || f.path)),
      el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
        await api(`/api/sessions/${id}/rewind`, { msg: p.msg, dry: false });
        $('modal').close();
        await openSession(id);
        tell('input', p.text);
      }) }, 'Go back')));
  }) }, el('span', { class: 'grow ell' }, p.text), el('span', { class: 'muted' }, `${p.files} files`))));
}

export async function worktrees() {
  const g = await api('/api/git?' + q());
  if (!g.repo) return toast('This project is not a git repository');
  const id = await ensureSession(), name = el('input', { class: 'grow mono', placeholder: 'new-branch', 'aria-label': 'Name of the new branch' });
  const op = body => guard(async () => { await api('/api/git/worktree', { s: id, ...body }); await openSession(id); await worktrees(); });
  modal(el('h3', {}, `Worktrees, now on ${g.branch || 'no branch'}`), ...(g.worktrees || []).map(w => el('div', { class: 'row' }, el('span', { class: 'grow ell mono', title: w.path }, `${w.branch || '?'}  ${w.path}`),
    w.path === g.root ? el('span', { class: 'tag' }, 'In use') : el('button', { onclick: op({ op: 'switch', path: w.path }) }, 'Use here'), w.path !== g.root && el('button', { onclick: op({ op: 'remove', path: w.path }) }, 'Remove'))),
  el('form', { class: 'row end', onsubmit: e => { e.preventDefault(); op({ op: 'create', branch: name.value.trim() })(); } }, name, el('button', {}, 'Create')), g.status ? el('pre', {}, g.status) : '');
}

async function review() {
  const diff = sid() ? await api('/api/diff?' + q()) : [];
  if (!diff.length) return toast('There are no changes to review');
  const body = diff.map(f => `--- ${f.path} ${f.note || ''}\n` + (f.hunks || []).map(h => `@@ line ${h.new_start + 1}\n${h.lines.join('')}`).join('\n')).join('\n');
  await work('Review this diff for bugs, security problems and missing error handling. List findings with file and line, most severe first. Do not edit files.\n\n```diff\n' + body.slice(0, 8000) + '\n```');
}

// name: what it does, how, and whether it takes the text behind the command
const COMMANDS = {
  help: ['Commands and keys', () => showKeys()],
  model: ['Model and effort', openPicker],
  plan: ['Read-only plan mode, on or off', async () => { await setMode($('mode').value === 'plan' ? 'ask' : 'plan'); toast('The model may now: ' + $('mode').selectedOptions[0].text.toLowerCase()); }],
  diff: ['Review the changes', () => openRight('diff')],
  rewind: ['Go back, files included', rewind],
  resume: ['Open another chat', () => openPalette()],
  fork: ['Copy this chat', async () => {
    if (!sid()) return toast('There is nothing to copy yet');
    const s = await api(`/api/sessions/${sid()}/fork`, {});
    await refreshSessions();
    await openSession(s.id);
  }],
  context: ['What fills the context', () => openRight('memory')],
  compact: ['Summarise the older turns', async () => { if (sid()) await api(`/api/sessions/${sid()}/compact`, {}); else toast('There is nothing to summarise yet'); }],
  worktree: ['Git worktrees', worktrees],
  hooks: ['Hooks from settings.json', async () => list('Hooks', Object.entries(await api('/api/hooks') || {}).flatMap(([event, hooks]) => hooks.map(h => el('div', { class: 'row' }, el('strong', {}, event), el('span', { class: 'mono' }, h.matcher || '*'), el('span', { class: 'mono muted grow ell', title: h.command }, h.command)))))],
  skills: ['Skills and what they cost', async () => list('Skills', skillRows(await skills()))],
  'skill-doctor': ['Problems in skills', async () => list('Skills with problems', skillRows((await skills()).filter(k => k.issues?.length)))],
  mcp: ['MCP servers', async () => list('MCP servers', await mcpList())],
  'code-review': ['Have the changes reviewed', review],
  init: ['Write AGENTS.md', () => work('Explore this project (glob, read the main files), then write a short AGENTS.md: what it is, layout, build and test commands, conventions.')],
  memory: ['Shared memory and project notes', () => openRight('memory')],
  export: ['Save this chat to a file', () => exportDialog(sid())],
  compare: ['One prompt, several models', rest => openLab('Compare', rest), true],
  bench: ['Measure a model', () => openLab('Benchmark')],
  settings: ['Settings', () => openSettings()],
};

export const slashList = () => Object.entries(COMMANDS).map(([name, [help]]) => ({ name, help }));
export const runSlash = guard(async (name, rest) => {
  const [, run, takesRest] = COMMANDS[name];
  await run(rest);
  if (rest?.trim() && !takesRest) tell('input', rest);
});

// ---- keys ----

const KEYS = [['Enter', 'Send'], ['Shift Enter', 'New line'], ['Up, Down', 'Earlier messages'], ['Esc', 'Stop the reply, close what is open'], ['Ctrl K', 'Go to anything'], ['Ctrl N', 'New chat (Alt N in a browser)'], ['Ctrl /', 'To the message box'],
  ['Ctrl Shift M', 'Model and effort'], ['1 to 9', 'Pick a model in that list'], ['Ctrl B', 'Chats and files'], ['Ctrl Shift B', 'Changes, memory, monitor'], ['Ctrl `', 'Terminal'], ['Ctrl J', 'Requests'], ['Ctrl ,', 'Settings'], ['J, K', 'Next and last change'], ['A, X', 'Accept or reject it'], ['?', 'This list']];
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
    ...['diff', 'plan', 'memory', 'monitor', 'engine'].map(tab => go(document.querySelector(`[data-group=right] [data-tab=${tab}]`).textContent, 'panel', () => openRight(tab))), go('Terminal', 'Ctrl `', () => openDock('term')), go('Requests', 'Ctrl J', () => openDock('wire')),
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
  $('conn').onclick = () => openSettings('Servers');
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
