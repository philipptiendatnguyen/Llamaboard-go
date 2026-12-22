// The Engine panel: sampling, the system prompt with its library, and the server's utility calls.
import { $, el, text, state, sid, api, raw, guard, modal, on, later, seg, segBox } from './core.js';
import { icon } from './icons.js';
import { pref, setPref, FIELDS, LLAMA_ONLY, PRESETS, setPreset, presetName, prompts, savePrompt, removePrompt } from './prefs.js';
import { choice, current, infoOf, serverView } from './picker.js';

const sampling = () => pref('sampling', {});
const setSampling = (key, value) => {
  const next = { ...sampling(), [key]: value };
  if (value === '') delete next[key];
  setPref('sampling', next);
};

// ---- sampling ----

const presets = segBox('Sampling preset'), inputs = {}, schemaError = el('p', { class: 'err', role: 'status' });
const PRESET_ROW = [['', 'Server', 'What the server uses by itself'], ...Object.keys(PRESETS).map(n => [n, n])];

function field([key, step, note]) {
  const input = inputs[key] = el('input', { type: 'number', step, class: 'mono', oninput: () => setSampling(key, input.value) });
  return el('label', { title: note }, key, input);
}

function area(key, label, rows) {
  const input = inputs[key] = el('textarea', { rows, class: 'mono', spellcheck: false, oninput: () => { setSampling(key, input.value); if (key === 'schema') checkSchema(); } });
  return el('label', {}, label, input);
}

function checkSchema() {
  let problem = '';
  try { if (inputs.schema.value.trim()) JSON.parse(inputs.schema.value); } catch (e) { problem = e.message; }
  text(schemaError, problem);
}

function showSampling() {
  const values = sampling(), name = presetName(values), effort = (serverView(choice().endpoint)?.efforts || state.info.efforts || []).find(e => e.tier === (choice().effort || 'medium'));
  for (const [key, input] of Object.entries(inputs)) if (document.activeElement !== input) input.value = values[key] ?? '';
  inputs.max_tokens.placeholder = effort?.max_tokens ? `${effort.max_tokens} by effort` : 'no limit';
  seg(presets, PRESET_ROW, name ?? '', setPreset);
  presets.classList.toggle('custom', name === null); // the values fit no preset, so none is marked
  const extended = infoOf(current().ep).caps?.extended !== false;
  for (const key of LLAMA_ONLY) {
    const label = inputs[key].parentElement;
    label.classList.toggle('off', !extended);
    label.title = extended ? '' : 'Only llama.cpp servers take this, so it is not sent here';
  }
}

// ---- system prompt ----

const scope = segBox('Where the prompt applies'), system = el('textarea', { rows: 6, 'aria-label': 'System prompt', placeholder: 'How the model should behave' });
const library = el('ul', { class: 'list facts' });
let here = false; // the prompt of this chat is shown, not the general one
let unsaved = null; // the chat whose prompt waits to be saved

const saveHere = later(guard(async () => {
  const s = unsaved;
  unsaved = null;
  if (s) await api('/api/sessions/' + s.id, { system: s.system }, 'PATCH');
}), 500);

function write(value) {
  if (!here) return setPref('system', value || null);
  state.sess.system = value;
  unsaved = state.sess;
  saveHere();
}

function showSystem() {
  if (!sid()) here = false;
  seg(scope, [['all', 'All chats'], ['here', 'This chat', 'It replaces the general prompt in this chat']], here ? 'here' : 'all', id => { here = id === 'here' && !!sid(); showSystem(); });
  scope.lastChild.disabled = !sid();
  if (document.activeElement !== system) system.value = here ? state.sess.system || '' : pref('system', '');
  system.placeholder = here ? 'Empty: this chat uses the general prompt' : 'How the model should behave';
}

function promptDialog(p) {
  const name = el('input', { value: p.name || '', required: true }), body = el('textarea', { rows: 8, value: p.text || '', required: true }), pin = el('input', { type: 'checkbox', checked: !!p.pin });
  modal(el('h3', {}, p.id ? 'Change the prompt' : 'New prompt'), el('form', { onsubmit: e => {
    e.preventDefault();
    savePrompt({ ...p, name: name.value.trim(), text: body.value, pin: pin.checked });
    $('modal').close();
  } }, el('label', {}, 'Name', name), el('label', {}, 'Text', body), el('label', { class: 'check' }, pin, 'Keep at the top'), el('p', { class: 'muted' }, '{{date}} and {{model}} are filled in when a message is sent.'),
    el('div', { class: 'row end' }, p.id && el('button', { type: 'button', onclick: () => { removePrompt(p.id); $('modal').close(); } }, 'Delete'), el('button', { class: 'primary' }, 'Save'))));
  name.focus();
}

function showLibrary() {
  const small = (name, label, run, pressed) => el('button', { type: 'button', class: 'ic', title: label, 'aria-label': label, 'aria-pressed': pressed === undefined ? undefined : String(pressed), onclick: run }, icon(name));
  library.replaceChildren(...prompts().map(p => el('li', {}, el('span', { class: 'ell', title: p.text }, p.name), el('button', { type: 'button', onclick: () => { system.value = p.text; write(p.text); } }, 'Use'),
    small('pin', p.pin ? 'Unpin' : 'Keep at the top', () => savePrompt({ ...p, pin: !p.pin }), p.pin), small('edit', 'Change', () => promptDialog(p)))));
}

// ---- the server's own tools ----

const lines = value => value.split('\n').filter(Boolean);
const TOOLS = {
  tokenize: ['Tokenize', a => ({ content: a, with_pieces: true }), r => `${r.tokens.length} tokens\n` + JSON.stringify(r.tokens).slice(0, 4000)],
  detokenize: ['Detokenize', a => ({ tokens: (a.match(/\d+/g) || []).map(Number) }), r => r.content],
  'apply-template': ['Apply the chat template', a => ({ messages: [{ role: 'user', content: a }] }), r => r.prompt],
  infill: ['Fill in the middle', (a, b) => ({ input_prefix: a, input_suffix: b, n_predict: 128 }), r => r.content, 'Text after the gap'],
  'v1/embeddings': ['Embeddings', a => ({ input: a }), r => r.data.map(d => `${d.embedding.length} dimensions: ${d.embedding.slice(0, 8).join(', ')} …`).join('\n')],
  rerank: ['Rerank', (a, b) => ({ query: a, documents: lines(b) }), r => JSON.stringify(r.results || r, null, 2), 'Documents, one a line'],
};

function tools() {
  const op = el('select', { 'aria-label': 'Call' }, Object.entries(TOOLS).map(([id, [label]]) => el('option', { value: id }, label)));
  const a = el('textarea', { rows: 3, 'aria-label': 'Text', placeholder: 'Text' }), b = el('textarea', { rows: 3, 'aria-label': 'Second text', hidden: true }), out = el('pre', { class: 'out', hidden: true });
  op.onchange = () => { const more = TOOLS[op.value][3]; b.hidden = !more; b.placeholder = more || ''; };
  return el('details', {}, el('summary', {}, 'Calls to the server'), el('form', { class: 'col tools', onsubmit: async e => {
    e.preventDefault();
    out.hidden = false;
    out.textContent = 'Running…';
    const [, body, show] = TOOLS[op.value];
    try {
      const res = await raw('/llm/' + op.value, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body(a.value, b.value)) });
      out.textContent = show(await res.json()).slice(0, 8000);
    } catch (err) { out.textContent = err.message; }
  } }, op, a, b, el('div', { class: 'row end' }, el('button', {}, 'Run')), out));
}

export function initEngine() {
  $('engine').append(el('h3', {}, 'Sampling'), presets, el('div', { class: 'grid' }, FIELDS.map(field)), area('stopseq', 'Stop sequences, one a line', 2), area('grammar', 'Grammar (GBNF)', 3), area('schema', 'JSON schema', 3), schemaError,
    el('h3', {}, 'System prompt'), scope, system, el('h3', {}, 'Prompt library'), library, el('div', { class: 'row' }, el('button', { type: 'button', onclick: () => promptDialog({ text: system.value }) }, 'Save the prompt above…')), tools());
  system.oninput = () => write(system.value);
  const show = () => { showSampling(); showSystem(); showLibrary(); };
  on('server', show);
  on('session', showSystem);
  on('choice', showSampling);
  on('prefs', key => ({ sampling: showSampling, prompts: showLibrary, system: showSystem })[key]?.());
}
