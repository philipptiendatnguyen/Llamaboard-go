// Which model answers and how hard it tries: the button below the composer, its popover, and the full model list.
import { $, el, text, state, api, guard, on, tell, pairs } from './core.js';
import { icon } from './icons.js';
import { shortModel, fileName, count, bytes, delay, rank, capLabel, budgetRows } from './stats.js';
import { pref, setPref, mergePrefs } from './prefs.js';

export const TIERS = { low: 'Low', medium: 'Medium', high: 'High', extra: 'Extra', max: 'Max' };
const HOT = ['extra', 'max'];

// ---- the choice: stored with the chat, or as a draft for the next one ----

const KEYS = ['endpoint', 'model', 'effort', 'ultra', 'memory'];
export const choice = () => {
  const from = state.sess || draft();
  return Object.fromEntries(KEYS.map(k => [k, from[k] || (k === 'ultra' ? false : '')]));
};
let picked = null; // a model chosen before the chat exists wins over the default one
// A new chat starts with what was used last, except for the model when the user has set a default.
const draft = () => ({ ...pref('choice', {}), ...(picked || pref('default')) });

export const setChoice = guard(async patch => {
  const next = { ...choice(), ...patch }, s = state.sess;
  if (patch.ultra && pref('chat')) setPref('chat', false); // Ultracode works with tools
  setPref('choice', next);
  if (!s) {
    if ('model' in patch) picked = { endpoint: next.endpoint, model: next.model };
    return tell('choice');
  }
  const before = choice();
  Object.assign(s, next);
  tell('choice');
  try {
    await api('/api/sessions/' + s.id, { choice: next }, 'PATCH');
  } catch (e) {
    Object.assign(s, before);
    tell('choice');
    throw e;
  }
});

// ---- servers and models ----

const seen = new Map(); // the last look at each server
export const endpoints = () => state.info.endpoints || [];
export const endpointOf = id => endpoints().find(e => e.id === id) || endpoints().find(e => e.active) || {};
export const serverView = id => seen.get(endpointOf(id).id);

export async function look(id) {
  const v = await api(`/api/endpoints/${id}/models`);
  seen.set(id, v);
  if (v.online && endpointOf(id).active) state.info.server = v.info;
  tell('models');
  return v;
}

export const forget = id => seen.delete(id);

// infoOf is what is known about a server. For the active one the page always has something.
export const infoOf = ep => seen.get(ep.id)?.info || (ep.active && state.info.server) || {};

export function current() {
  const c = choice(), ep = endpointOf(c.endpoint);
  return { ep, model: c.model || (ep.active && state.tele.model) || infoOf(ep).model || '' };
}

const modelsOf = ep => infoOf(ep).models || [];
export const entryOf = (ep, model) => modelsOf(ep).find(m => m.id === model) || {};

// known looks a fact up for the model that answers next: from its entry, or from the server when it is the one loaded.
function known(fact) {
  const { ep, model } = current(), info = infoOf(ep);
  return [entryOf(ep, model)[fact], model === info.model ? info[fact] : null, ep[fact]].find(v => v || v === false); // 0 and null: nobody has said
}

// contextMax is the window of that model, 0 when nobody has said.
export const contextMax = () => (current().model === state.tele.model && state.tele.n_ctx) || known('n_ctx') || 0;

// sees tells whether it reads images: null when nobody has said.
export const sees = () => known('vision') ?? null;

export async function refreshInfo() {
  state.info = await api('/api/state');
  mergePrefs();
  const known = seen.get(endpointOf('').id);
  if (known && state.info.server?.kind) known.info = state.info.server;
  tell('server');
}

export const pickModel = guard(async (endpoint, model) => {
  closePop();
  await setChoice({ endpoint, model });
  await api(`/api/endpoints/${endpoint}/use`, { model });
  await refreshInfo();
  look(endpoint).catch(() => {}); // the row says it when the server does not answer
});

const inMemory = status => status === 'loaded' || status === 'sleeping';

// The router answers before it has finished, so follow the status until it arrives.
const setLoaded = guard(async (ep, model, onoff, done) => {
  await api(`/api/endpoints/${ep}/load`, { model, on: onoff });
  for (let i = 0; i < 120; i++) {
    const now = entryOf({ id: ep }, (await look(ep), model)).status;
    done();
    if (now === 'failed') throw new Error(`${shortModel(model)} could not be loaded`);
    if ((onoff ? inMemory(now) : now === 'unloaded') || now === 'available') return;
    await new Promise(r => setTimeout(r, 1000));
  }
});

const same = (a, b) => !!a && !!b && a.endpoint === b.endpoint && a.model === b.model;
const pins = () => pref('pins', []);
// pickHot answers Alt with a number: the pinned models, in the order they were pinned.
export function pickHot(n) {
  const p = pins()[n - 1];
  if (p) pickModel(p.endpoint, p.model); else tell('toast', `No model is pinned as number ${n}. The pin is in the list of all models.`);
}
export function togglePin(ref) {
  setPref('pins', pins().some(p => same(p, ref)) ? pins().filter(p => !same(p, ref)) : [...pins(), ref]);
}

// labels gives every model a short name, or the full one where two would look the same.
function labels(refs) {
  const n = {};
  for (const r of refs) n[shortModel(r.model)] = (n[shortModel(r.model)] || 0) + 1;
  return r => n[shortModel(r.model)] > 1 ? fileName(r.model) : shortModel(r.model);
}

// quick lists what is worth one keystroke: the model in use, the default, pinned and loaded ones.
function quick() {
  const { ep, model } = current(), refs = [];
  const add = (endpoint, model) => { if (model && endpoints().some(e => e.id === endpoint) && !refs.some(r => same(r, { endpoint, model }))) refs.push({ endpoint, model }); };
  add(ep.id, model);
  if (pref('default')) add(pref('default').endpoint, pref('default').model);
  for (const p of pins()) add(p.endpoint, p.model);
  for (const e of endpoints()) for (const m of modelsOf(e)) if (inMemory(m.status)) add(e.id, m.id);
  for (const m of modelsOf(ep)) if (refs.length < 5) add(ep.id, m.id);
  return refs.slice(0, 9);
}

export const everyModel = () => endpoints().flatMap(e => modelsOf(e).map(m => ({ endpoint: e.id, model: m.id, server: e.name })));

// ---- a popover next to its button: arrows move, Esc or a click elsewhere closes ----

let anchor = null;
export function closePop(focus) {
  if (!anchor) return;
  $('picker').hidden = true;
  $('picker').replaceChildren();
  anchor.setAttribute('aria-expanded', 'false');
  if (focus) anchor.focus();
  anchor = null;
}

export function openPop(button, label, items, width = 300) {
  if (anchor === button) return closePop(true);
  closePop();
  anchor = button;
  button.setAttribute('aria-expanded', 'true');
  const box = $('picker'), r = button.getBoundingClientRect();
  const up = r.top > innerHeight - r.bottom, w = Math.min(width, innerWidth - 16);
  const pop = el('div', { class: 'pop', role: 'menu', 'aria-label': label }, items);
  Object.assign(box.style, { width: w + 'px', left: Math.max(8, Math.min(r.right - w, innerWidth - w - 8)) + 'px',
    top: up ? '' : r.bottom + 6 + 'px', bottom: up ? innerHeight - r.top + 6 + 'px' : '' });
  pop.style.maxHeight = Math.max(160, (up ? r.top : innerHeight - r.bottom) - 14) + 'px';
  box.replaceChildren(pop);
  box.hidden = false;
  (pop.querySelector('[aria-checked=true]') || pop.querySelector('.item'))?.focus();
  return pop;
}

export const item = (run, props, ...kids) => el('button', { type: 'button', class: 'item', role: 'menuitem', tabIndex: -1, onclick: run, ...props }, ...kids);
export const menuItem = (label, run) => item(() => { closePop(); guard(run)(); }, {}, label);

function closeSide(focus) {
  const side = $('picker').querySelector('.side');
  if (!side) return;
  side.remove();
  const row = $('picker').querySelector('[aria-expanded=true]');
  row?.setAttribute('aria-expanded', 'false');
  if (focus) row?.focus();
}

// openSide shows a second panel beside the first: right if there is room, else left, else on top of it.
function openSide(row, content, width, focus) {
  if (row.ariaExpanded === 'true') { if (focus) $('picker').querySelector('.side .item, .side input')?.focus(); return; }
  closeSide();
  row.setAttribute('aria-expanded', 'true');
  const r = $('picker').getBoundingClientRect();
  const where = r.right + width + 14 < innerWidth ? '' : r.left > width + 14 ? ' lhs' : ' over';
  const side = el('div', { class: 'pop side' + where, role: 'menu', 'aria-label': row.dataset.name }, content);
  if (where === ' over') side.prepend(item(() => closeSide(true), {}, icon('prev'), 'Back'));
  else side.style.width = width + 'px';
  side.style.maxHeight = Math.max(200, r.bottom - 10) + 'px';
  $('picker').append(side);
  if (focus) (side.querySelector('input') || side.querySelector('[aria-checked=true]') || side.querySelector('.item'))?.focus();
}

function popKeys(e) {
  const pop = e.target.closest('.pop'), side = pop?.classList.contains('side');
  if (e.key === 'Escape' || e.key === 'ArrowLeft' && side && e.target.tagName !== 'INPUT') {
    e.preventDefault();
    e.stopPropagation();
    return side ? closeSide(true) : closePop(true);
  }
  if (e.key === 'Tab') return closePop();
  const items = [...pop?.querySelectorAll('.item') || []];
  const step = { ArrowDown: 1, ArrowUp: -1 }[e.key];
  if (step) {
    e.preventDefault();
    const at = items.indexOf(document.activeElement);
    items[at < 0 ? (step > 0 ? 0 : items.length - 1) : (at + step + items.length) % items.length]?.focus();
  } else if (e.key === 'ArrowRight' && e.target.ariaHasPopup) {
    e.preventDefault();
    e.target.click();
  } else if (/^[1-9]$/.test(e.key) && e.target.tagName !== 'INPUT') {
    pop.querySelector(`[data-key="${e.key}"]`)?.click();
  } else if (e.key === 'Enter' && e.target.tagName === 'INPUT') {
    e.preventDefault();
    items[0]?.click();
  }
}

// ---- the model button and what it opens ----

const effortText = c => [TIERS[c.effort] || TIERS.medium, c.ultra && ' · Ultracode'];
const hotMark = () => el('span', { class: 'warn', title: 'Uses more time, tokens and context' }, icon('warn'));

let drawn = '';
function renderPill() {
  const c = choice(), { model, ep } = current(), key = JSON.stringify([c, model, ep.name]);
  if (key === drawn) return;
  drawn = key;
  $('pill').replaceChildren(el('b', { title: model }, model ? shortModel(model) : 'Pick a model'), el('span', {}, effortText(c)), HOT.includes(c.effort) && hotMark() || '');
  $('ultra').setAttribute('aria-checked', String(c.ultra));
  $('ultra').title = c.ultra ? 'Ultracode is on: the model plans and runs the workflow' : 'Ultracode: big coding tasks, the model plans and runs the workflow';
  $('chip-server').lastChild.textContent = ep.name || 'Local';
}

function modelRow(r, i, name) {
  const ep = endpointOf(r.endpoint), m = entryOf(ep, r.model), now = current(), mine = r.endpoint === now.ep.id && r.model === now.model;
  return item(() => pickModel(r.endpoint, r.model), { role: 'menuitemradio', 'aria-checked': String(mine), 'data-key': String(i + 1), title: r.model },
    el('span', { class: 'ell' }, name(r)),
    same(pref('default'), r) && el('span', { class: 'tag' }, 'Default'),
    inMemory(m.status) ? el('span', { class: 'tag' }, m.status === 'loaded' ? 'Loaded' : 'Asleep') : !ep.active && el('span', { class: 'tag' }, ep.name),
    m.n_ctx > 0 && el('span', { class: 'tag' }, count(m.n_ctx) + ' ctx'),
    mine ? el('span', { class: 'tick' }, icon('check')) : el('span', { class: 'key' }, i + 1));
}

function effortRows() {
  const c = choice(), now = c.effort || 'medium', facts = el('div', { class: 'facts2' });
  let at = now; // the tier the figures below the list belong to
  const rows = Object.entries(TIERS).map(([tier, name]) => {
    const look = () => { at = tier; fill(); };
    return item(() => { setChoice({ effort: tier }); closePop(true); }, { role: 'menuitemradio', 'aria-checked': String(tier === now), onpointerenter: look, onfocus: look },
      el('span', {}, name), tier === 'medium' && el('span', { class: 'tag' }, 'Recommended'), HOT.includes(tier) && hotMark(),
      el('span', { class: 'cap muted' }), el('span', { class: 'tick' }, tier === now && icon('check')));
  });
  const fill = showBudget = () => {
    const b = state.budget, of = tier => b?.efforts.find(e => e.tier === tier), mine = of(at);
    Object.keys(TIERS).forEach((tier, i) => { text(rows[i].querySelector('.cap'), capLabel(of(tier), b)); rows[i].title = of(tier)?.note || ''; });
    if (!mine) return facts.replaceChildren(el('p', {}, 'Working out what is free…'));
    facts.replaceChildren(el('p', {}, TIERS[at] + ' for the next message'), pairs(budgetRows(mine, b, current().model === state.tele.model && state.tele.gen_tps)),
      el('p', {}, mine.think ? 'Ceiling only; slower if fully used.' : mine.note));
  };
  fill();
  tell('budget?');
  const flip = () => {
    setChoice({ ultra: !choice().ultra });
    for (const n of $('picker').querySelectorAll('.side .big, .side .switch')) n.setAttribute('aria-checked', String(choice().ultra));
    $('picker').querySelector('[data-name=Effort] .ell').textContent = effortText(choice()).filter(Boolean).join('');
  };
  return [...rows, el('hr'), facts, el('hr'),
    item(flip, { class: 'item big', role: 'menuitemcheckbox', 'aria-checked': String(c.ultra) }, el('span', { class: 'grow' }, 'Ultracode', el('br'), el('span', { class: 'muted' }, 'Big coding tasks. The model plans and runs the workflow.')),
      el('span', { class: 'switch', 'aria-checked': String(c.ultra) }))];
}

let showBudget = () => {}; // refreshes the open effort list

export function openPicker() {
  const c = choice(), refs = quick(), name = labels(refs);
  let hover = 0;
  const more = (label, kids, content, width) => {
    const show = focus => openSide(row, content(), width, focus);
    const row = item(() => show(true), { 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'data-name': label,
      onpointerenter: e => { if (e.pointerType === 'mouse') hover = setTimeout(show, 120); }, onpointerleave: () => clearTimeout(hover) }, ...kids, el('span', { class: 'key' }, icon('next')));
    return row;
  };
  openPop($('pill'), 'Model and effort', [
    ...refs.map((r, i) => modelRow(r, i, name)), refs.length ? el('hr') : el('p', {}, 'No model yet. Start or add a server first.'),
    more('Effort', ['Effort', el('span', { class: 'muted ell' }, effortText(c)), HOT.includes(c.effort) && hotMark()], effortRows, 320), el('hr'),
    more('More models', ['More models'], moreModels, 420)]);
  look(current().ep.id).catch(() => {}); // newer facts for the next look
}

// ---- the full list, by server ----

function moreModels() {
  const list = el('div');
  const q = el('input', { type: 'search', placeholder: 'Search models', 'aria-label': 'Search models', oninput: () => draw() });
  const failed = {};
  const draw = () => {
    const here = document.activeElement?.dataset.ref;
    list.replaceChildren(...endpoints().flatMap(e => group(e, q.value.trim(), failed[e.id], draw)),
      el('hr'), item(() => { closePop(); tell('settings', 'Servers'); }, {}, 'Manage servers'));
    if (here) [...list.querySelectorAll('[data-ref]')].find(n => n.dataset.ref === here)?.focus();
  };
  draw();
  for (const e of endpoints()) look(e.id).catch(err => { failed[e.id] = err.message; }).then(() => list.isConnected && draw());
  return [q, list];
}

function group(e, query, failed, draw) {
  const v = seen.get(e.id), info = infoOf(e), error = failed || v?.error;
  const state = v ? (v.online ? 'on' : 'bad') : failed ? 'bad' : 'busy';
  const all = rank(query, modelsOf(e), m => m.id), found = all.slice(0, 60);
  const head = el('div', { class: 'group' }, el('i', { class: 'dot ' + state }), el('strong', {}, e.name),
    el('span', { class: 'grow ell', title: error || '' }, error || (v ? [info.kind, delay(v.ping_ms)].filter(Boolean).join(' · ') : 'Checking…')));
  const typed = query && info.kind === 'openai' && !found.some(m => m.id === query)
    && item(() => pickModel(e.id, query), {}, `Use “${query}” on ${e.name}`); // such servers do not always list every model
  const note = all.length > found.length ? `${all.length - found.length} more. Type to narrow the list.` : !found.length && v?.online && !typed && (query ? 'No match here' : 'No models listed');
  return [head, ...found.map(m => modelLine(e, m, info, draw)), typed, note && el('p', {}, note)].filter(Boolean);
}

const STATUS = { loaded: 'loaded', sleeping: 'asleep', loading: 'loading…', failed: 'failed to load' };
function modelLine(e, m, info, draw) {
  const ref = { endpoint: e.id, model: m.id }, now = current(), isDefault = same(pref('default'), ref), pinned = pins().some(p => same(p, ref));
  const facts = [m.params, m.quant, m.n_ctx > 0 ? count(m.n_ctx) + ' ctx' : m.n_ctx_train > 0 && count(m.n_ctx_train) + ' ctx', m.size > 0 && bytes(m.size), m.vision && 'vision', STATUS[m.status]].filter(Boolean);
  const at = pins().findIndex(p => same(p, ref)) + 1, small = (name, label, pressed, run) => el('button', { type: 'button', class: 'ic', title: label, 'aria-label': label, 'aria-pressed': String(pressed), onclick: () => { run(); draw(); } }, icon(name));
  const loaded = inMemory(m.status);
  return el('div', { class: 'model' },
    item(() => pickModel(e.id, m.id), { 'data-ref': e.id + m.id, title: m.id }, el('span', { class: 'grow' }, el('span', { class: 'ell' }, fileName(m.id)), el('br'), el('span', { class: 'muted' }, facts.join(' · '))),
      now.ep.id === e.id && now.model === m.id && el('span', { class: 'tick' }, icon('check'))),
    info.caps?.load && el('button', { type: 'button', disabled: m.status === 'loading', onclick: () => setLoaded(e.id, m.id, !loaded, draw) }, loaded ? 'Unload' : 'Load'),
    small('pin', pinned ? `Unpin. Alt+${at} picks it` : 'Pin to the short list and give it a key', pinned, () => togglePin(ref)),
    small('flag', isDefault ? 'No longer the default' : 'Use for new chats', isDefault, () => setPref('default', isDefault ? null : ref)));
}

export function initPicker() {
  $('pill').onclick = openPicker;
  $('ultra').onclick = () => setChoice({ ultra: !choice().ultra });
  $('chip-server').onclick = () => tell('settings', 'Servers');
  $('picker').addEventListener('keydown', popKeys);
  document.addEventListener('pointerdown', e => { if (anchor && !$('picker').contains(e.target) && !anchor.contains(e.target)) closePop(); });
  addEventListener('resize', () => closePop());
  on('session', () => { if (state.sess) picked = null; });
  for (const name of ['choice', 'session', 'server', 'models']) on(name, renderPill);
  on('prefs', key => { if (key === 'choice' || key === 'default') renderPill(); });
  on('telemetry', () => { if (!choice().model) renderPill(); });
  on('budget', () => {
    const b = state.budget, e = b?.efforts.find(e => e.tier === b.tier);
    $('pill').title = 'Model and effort (Ctrl+Shift+M)' + (e ? '\n' + budgetRows(e, b).filter(Boolean).slice(0, 3).map(r => r.join(': ')).join('\n') : '');
    if ($('picker').querySelector('.facts2')) showBudget();
  });
}
