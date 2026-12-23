// The Environment panel: where a chat works, what the model reads first, who works for it, and who may reach the app from outside.
import { $, el, text, state, sid, api, toast, guard, modal, sure, on, tell, later, toggle, copy } from './core.js';
import { codeBlock } from './md.js';
import { icon } from './icons.js';
import { count, duration, money } from './stats.js';
import { shown, openRight } from './layout.js';
import { ensureSession, reloadSession } from './sessions.js';
import { repoLine, loadRepos } from './repos.js';
import { DEPTHS, depth } from './card.js';
import { openSettings } from './settings.js';

const q = extra => new URLSearchParams({ s: sid(), ...extra });
const btn = (label, run, props) => el('button', { type: 'button', onclick: guard(run), ...props }, label);
const small = (name, label, run) => el('button', { type: 'button', class: 'ic', title: label, 'aria-label': label, onclick: guard(run) }, icon(name));
const tail = path => path.split(/[\\/]/).slice(-3).join('/'); // the end of a path says more than its start
const line = (name, note, ...tools) => el('div', { class: 'line' }, el('span', { class: 'ell grow', title: name }, tail(name)), note && el('span', { class: 'muted' }, note), tools);
const section = (title, box, ...tools) => [el('div', { class: 'row head' }, el('h3', { class: 'grow' }, title), tools), box];
const boxes = Object.fromEntries(['folders', 'repos', 'rules', 'memory', 'doors', 'agents', 'procs', 'plans'].map(k => [k, el('div')]));
const fill = (box, rows, none) => box.replaceChildren(...rows.length ? rows : [el('p', { class: 'muted' }, none)]);

// ---- folders ----

async function openDir(path, remove) {
  const id = await ensureSession();
  await api(`/api/sessions/${id}/dirs`, { path, remove });
  await reloadSession();
}

async function addDir() {
  if (state.info.desktop) {
    const { path } = await api('/api/pick', { kind: 'dir' });
    if (path) await openDir(path);
    return;
  }
  const path = el('input', { class: 'mono', required: true, placeholder: 'Full path', 'aria-label': 'Folder' });
  modal(el('h3', {}, 'Open another folder in this chat'), el('form', { onsubmit: guard(async e => { e.preventDefault(); await openDir(path.value.trim()); $('modal').close(); }) }, path, el('div', { class: 'row end' }, el('button', { class: 'primary' }, 'Open'))));
}

function folders() {
  const root = state.sess?.root || state.info.project || '';
  boxes.folders.replaceChildren(line(root), ...(state.sess?.dirs || []).map(d => line(d, '', small('close', 'Take this folder away from the chat', () => openDir(d, true)))));
}

// ---- instructions ----

const SCOPE = { user: 'Everywhere', parent: 'Folder above', project: 'Project' };

function editRules(f) {
  const area = el('textarea', { rows: 16, class: 'mono', value: f.text || '', 'aria-label': f.name });
  modal(el('h3', {}, f.name), el('p', { class: 'muted' }, f.scope === 'user' ? 'Every model reads this first, in every project.' : f.path || 'A new file in the folder of this project.'), area, el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
    await api('/api/instructions', { s: sid(), scope: f.scope, name: f.name, text: area.value }, 'PUT');
    $('modal').close();
    await rules();
  }) }, 'Save')));
}

async function rules() {
  const r = await api('/api/instructions?' + q()), here = r.files.filter(f => f.scope === 'project').map(f => f.name);
  const view = f => f.scope === 'parent' ? modal(el('h3', {}, f.path), el('pre', {}, f.text)) : editRules(f); // a folder above is not this project's to change
  fill(boxes.rules, r.files.map(f => el('button', { type: 'button', class: 'line', title: f.path, onclick: () => view(f) }, el('span', { class: 'grow ell' }, f.name), el('span', { class: 'muted' }, f.same ? 'Same text as another' : `${SCOPE[f.scope]} · ${count(f.tokens)} tokens`))), 'No instruction files yet. The model reads them before every message.');
  const missing = r.names.filter(n => !here.includes(n));
  boxes.rules.append(el('div', { class: 'row wrap' }, missing.slice(0, here.length ? 0 : 1).map(name => btn(`Write ${name}`, () => editRules({ name, scope: 'project' }))),
    !r.files.some(f => f.scope === 'user') && btn('Write one for all projects', () => editRules({ name: r.names[0], scope: 'user' }))));
}

// ---- who may reach the app ----

function doorRows(a) {
  const flip = (label, path, is, note) => el('div', { class: 'line' }, el('span', { class: 'grow' }, label, note && el('small', {}, note)), toggle(label, is, guard(async on => {
    try { showDoors(await api('/api/access/' + path, { on })); } catch (e) { showDoors(a); throw e; }
  })));
  const code = el('div', { class: 'qr' });
  if (a.remote.on && a.remote.qr) code.innerHTML = a.remote.qr; // drawn by this app's own server
  return [flip('Remote Control', 'remote', a.remote.on, a.remote.on ? 'Scan the code on a phone in the same network.' : 'Watch and steer from a phone in the same network.'),
    a.remote.on && code, a.remote.on && a.remote.urls.map(u => el('div', { class: 'line' }, el('span', { class: 'mono ell grow', title: u }, u.replace(/#.*/, '')), small('copy', 'Copy the address with its pairing code', () => copy(u)))),
    flip('Approve apps from phone', 'approve', a.approve, 'A paired phone or channel may allow what the model asks for.'),
    a.api.on && line(`Local API on port ${a.api.port}`, 'On')].flat(2).filter(Boolean);
}
const showDoors = a => boxes.doors.replaceChildren(...doorRows(a));

// ---- agents and processes ----

const MARK = { running: 'pulse', waiting: 'dot busy', done: 'dot on', failed: 'dot bad', stopped: 'dot' };
const WORD = { running: 'works', waiting: 'waits for your answer', done: 'is done', failed: 'failed', stopped: 'was stopped' };

async function mergeDialog(a) {
  const path = `/api/sessions/${sid()}/agents/${a.id}`, m = await api(path + '/diff', {}), view = el('div', { class: 'md' });
  view.innerHTML = codeBlock('diff', m.diff || '');
  const go = guard(async () => {
    const r = await api(path + '/merge', {});
    $('modal').close();
    toast(r?.text || 'Merged');
    loadAgents();
  });
  modal(el('h3', {}, `What ${a.name} changed`), m.clashes?.length > 0 && el('p', { class: 'warn' }, 'Both sides changed these, and the merge marks the places: ' + m.clashes.join(', ')), m.left?.length > 0 && el('p', { class: 'warn' }, 'Left out: ' + m.left.join(', ')), view,
    el('div', { class: 'row end' }, el('button', { class: 'primary', disabled: state.running, title: state.running ? 'The chat has to be finished first' : '', onclick: go }, 'Merge into the workspace')));
}

function agentRow(a) {
  const path = `/api/sessions/${sid()}/agents/${a.id}`, live = a.state === 'running' || a.state === 'waiting', words = el('input', { class: 'grow', placeholder: 'Tell it something', 'aria-label': `Message to ${a.name}` });
  const discard = async () => {
    if (await sure(`Discard the work of ${a.name}?`, 'Its worktree is removed with everything it changed there.', 'Discard')) { await api(path + '/discard', {}); loadAgents(); }
  };
  return el('details', { class: 'agent' }, el('summary', {}, el('i', { class: MARK[a.state] }), el('span', { class: 'grow ell' }, a.name), a.files > 0 && el('span', { class: 'diffsum' }, el('span', { class: 'ok' }, `+${a.add}`), ' ', el('span', { class: 'err' }, `−${a.del}`)),
    el('span', { class: 'muted' }, duration(1000 * ((a.ended || Date.now() / 1000) - a.began))), live && small('stop', `Stop ${a.name}`, async () => { await api(path + '/stop', {}); loadAgents(); })),
  el('p', {}, a.text || `It ${WORD[a.state]}.`), el('p', {}, `${count(a.tokens)} tokens${a.cost ? ', ' + money(a.cost) : ''}${a.worktree ? ', in its own worktree' : ''}`),
  el('form', { class: 'row', onsubmit: guard(async e => { e.preventDefault(); if (!words.value.trim()) return; await api(path + '/send', { text: words.value }); words.value = ''; toast(live ? 'It reads that before its next step' : 'It goes on'); loadAgents(); }) }, words, el('button', {}, 'Send')),
  !live && a.worktree && el('div', { class: 'row wrap' }, a.files > 0 && btn('Review and merge', () => mergeDialog(a)), btn('Discard', discard)));
}

// loadAgents reads the helpers of the open chat. Their tokens and time count in the numbers above the message box.
export const loadAgents = later(async () => {
  const id = sid();
  let list = [];
  try { list = id ? await api(`/api/sessions/${id}/agents`) : []; } catch { /* the chat was archived */ }
  if (id !== sid()) return;
  const live = list.filter(a => a.state === 'running' || a.state === 'waiting'), wait = live.filter(a => a.state === 'waiting').length, ready = list.filter(a => a.files > 0 && !live.includes(a)).length;
  state.helpers = { tokens: 0, cost: 0, ms: 0 };
  for (const a of list) {
    state.helpers.tokens += a.tokens;
    state.helpers.cost += a.cost;
    state.helpers.ms += 1000 * Math.max(0, (a.ended || Date.now() / 1000) - a.began);
  }
  const chip = $('helpers'), [dot, label] = chip.children, open = new Set([...boxes.agents.querySelectorAll('details[open]')].map(d => d.dataset.id));
  chip.hidden = !live.length && !ready;
  dot.className = wait ? 'dot busy' : live.length ? 'pulse' : 'dot on';
  text(label, [live.length > wait && `${live.length - wait} agent${live.length - wait === 1 ? '' : 's'} at work`, wait && `${wait} agent${wait === 1 ? '' : 's'} waiting for you`, ready && `${ready} to merge`].filter(Boolean).join(', '));
  if (!boxes.agents.contains(document.activeElement) || document.activeElement.tagName !== 'INPUT') { // someone is writing to one of them
    fill(boxes.agents, list.map(a => { const n = agentRow(a); n.dataset.id = a.id; n.open = open.has(a.id); return n; }), 'None in this chat. The model hands work over by itself, or when you ask for it.');
  }
  tell('helpers');
}, 200);

async function procs() {
  const list = await api('/api/procs?' + q());
  const output = p => guard(async () => { const r = await api('/api/procs/' + p.id); modal(el('h3', {}, p.command), el('pre', {}, r.text || 'Nothing was printed.')); });
  fill(boxes.procs, list.map(p => el('div', { class: 'line' }, el('i', { class: p.running ? 'pulse' : 'dot' }), el('button', { type: 'button', class: 'bare mono ell grow', title: p.command, onclick: output(p) }, p.command), el('span', { class: 'muted' }, p.running ? duration(1000 * p.seconds) : p.outcome),
    p.running && small('stop', 'Stop this process', async () => { await api('/api/term/kill', { id: p.id }); setTimeout(load, 400); }))), 'No program is running.');
}

async function plans() {
  const list = await api('/api/schedules');
  fill(boxes.plans, list.map(t => el('div', { class: 'line' }, el('i', { class: t.state === 'running' ? 'pulse' : t.runs?.[0]?.code ? 'dot bad' : t.paused ? 'dot' : 'dot on' }), el('span', { class: 'grow ell', title: t.prompt }, t.name),
    el('span', { class: 'muted' }, t.state === 'running' ? 'Running' : t.paused ? 'Paused' : t.next ? new Date(t.next * 1000).toLocaleString([], { weekday: 'short', hour: '2-digit', minute: '2-digit' }) : ''))), 'Nothing is planned.');
}

function memory() {
  const facts = state.sess?.facts?.length || 0;
  boxes.memory.replaceChildren(el('div', { class: 'line', title: DEPTHS.find(d => d[0] === depth())[2] }, el('span', { class: 'grow' }, 'Depth'), el('span', { class: 'muted' }, depth())), line('Pinned in this chat', String(facts)));
}

const load = later(guard(async () => {
  if (!shown('env')) return;
  folders();
  memory();
  loadAgents();
  await Promise.all([loadRepos().then(list => fill(boxes.repos, list.filter(r => r.repo).map(r => repoLine(r, () => openRight('diff'))), 'This folder is not a git repository.')), rules(), api('/api/access').then(showDoors), procs(), plans()]);
}), 150);

export function initEnv() {
  $('env').append(...section('Workspace', boxes.folders, btn('Add folder', addDir)), ...section('Repositories', boxes.repos), ...section('Instructions', boxes.rules), ...section('Memory', boxes.memory, btn('Open', () => openRight('memory'))),
    ...section('Agents', boxes.agents), ...section('Processes', boxes.procs), ...section('Scheduled tasks', boxes.plans, btn('Manage', () => openSettings('Schedules'))), ...section('From outside', boxes.doors, btn('Set up', () => openSettings('Remote'))));
  $('helpers').onclick = () => { openRight('env'); boxes.agents.previousElementSibling.scrollIntoView({ block: 'start' }); };
  on('tab', name => { if (name === 'env') load(); });
  on('session', () => { load(); loadAgents(); });
  on('server', load);
  on('agent', loadAgents);
  on('schedules', load);
  on('choice', () => { if (shown('env')) memory(); });
  on('status', is => { loadAgents(); if (!is) load(); });
  on('wake', load);
}
