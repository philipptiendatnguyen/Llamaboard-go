// Telemetry strip, engine drawer, utility lab, slash commands, palette.
import { $, el, state, api, raw, toast, guard, modal, showTab, toggleRail, openSession, newSession, ensureSession, refreshSessions, refreshState } from './app.js';
import { send, loadInput } from './chat.js';
import { loadDiff } from './ide.js';
import { inWindow } from './desktop.js';

const sid = () => state.sess?.id || '';

// ---- telemetry: fixed-width cells, so numbers never shift the layout ----
const num = (v, unit = '') => v === null || v === undefined ? '—' : (v >= 100 ? Math.round(v) : v.toFixed(1)) + unit;
export function onTelemetry(t) {
  const dot = $('t-dot');
  dot.className = 'dot' + (t.online ? (t.slots_busy ? ' busy' : ' on') : '');
  dot.title = t.online ? (t.slots_busy ? 'busy' : 'ready') : 'offline';
  $('t-launch').textContent = t.online && t.launch?.startsWith('running') ? '' : t.launch || '';
  if (!t.online) return;
  $('t-model').textContent = (t.model || '—').split(/[\\/]/).pop();
  $('t-slot').textContent = `${t.slots_busy}/${t.slots}` + (t.deferred ? `+${t.deferred}` : '');
  $('t-ptps').textContent = num(t.prompt_tps);
  $('t-gtps').textContent = num(t.gen_tps);
  $('t-cache').textContent = num(t.cache_pct, '%');
  $('t-spec').textContent = num(t.spec_pct, '%');
  $('t-ctx').textContent = t.n_ctx ? `${Math.round(100 * t.ctx_used / t.n_ctx)}%` : '—';
  $('t-ctx').title = `${t.ctx_used} / ${t.n_ctx} tokens`;
  $('t-ram').textContent = t.rss ? (t.rss / 1048576).toFixed(0) + ' MB' : '—';
}

// ---- engine drawer ----
const SAMPLING = [['temperature', 0.05], ['top_p', 0.01], ['top_k', 1], ['min_p', 0.01], ['repeat_penalty', 0.01], ['seed', 1], ['max_tokens', 1]];
const saved = JSON.parse(localStorage.getItem('engine') || '{}');
const store = () => localStorage.setItem('engine', JSON.stringify(saved));

export function engineParams() {
  const p = {};
  for (const [k] of SAMPLING) if (saved[k] !== undefined && saved[k] !== '') p[k] = Number(saved[k]);
  const stop = (saved.stopseq || '').split('\n').filter(Boolean);
  if (stop.length) p.stop = stop;
  if (saved.grammar?.trim()) p.grammar = saved.grammar;
  if (saved.schema?.trim()) {
    try { p.json_schema = JSON.parse(saved.schema); } catch { toast('JSON Schema is not valid JSON; it was not sent'); }
  }
  if (state.info.server?.mode === 'router' && saved.model) p.model = saved.model;
  return p;
}

export const systemPrompt = () => saved.system || '';

let library = JSON.parse(localStorage.getItem('prompts') || '{}');
function renderLibrary() {
  $('promptlib').replaceChildren(el('option', { value: '' }, 'Library…'), ...Object.keys(library).sort().map(n => el('option', { value: n }, n)));
}

const llm = async (path, body) => (await raw('/llm/' + path, body === undefined ? {} : { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })).json();

// The router answers before it has finished, so follow the status until it arrives.
async function settle(id, want) {
  for (let i = 0; i < 120; i++) {
    await new Promise(r => setTimeout(r, 1000));
    await refreshState();
    const now = state.info.server?.models?.find(m => m.id === id)?.status;
    if (now === want || now === 'failed') return;
  }
}

export function renderServer(info) {
  const s = info.server || {};
  $('t-model').textContent = (s.model || '—').split(/[\\/]/).pop();
  const url = el('input', { class: 'grow mono', value: info.upstream || '', 'aria-label': 'Server URL' });
  const key = el('input', { class: 'grow', type: 'password', placeholder: 'API key (optional)', 'aria-label': 'API key' });
  const connect = body => guard(async () => { state.info = await api('/api/upstream', body()); renderServer(state.info); });
  const nodes = [
    el('p', { class: info.online ? 'muted' : 'err' }, info.online ? `${s.mode} mode · ${s.slots} slot(s) · ctx ${s.n_ctx}` : (info.error || 'offline')),
    el('div', { class: 'row' }, url), el('div', { class: 'row' }, key, el('button', { onclick: connect(() => ({ url: url.value, key: key.value })) }, 'Connect')),
    el('div', { class: 'row' }, ...(info.presets || []).map(p => el('button', { onclick: connect(() => ({ name: p.name })) }, p.name))),
  ];
  for (const m of s.models || []) {
    const router = s.mode === 'router';
    const act = op => guard(async () => { await llm('models/' + op, { model: m.id }); toast(`${op} requested`); await settle(m.id, op === 'load' ? 'loaded' : 'unloaded'); });
    nodes.push(el('div', { class: 'row' },
      el('span', { class: 'grow ell mono', title: m.id }, m.id.split(/[\\/]/).pop()), el('span', { class: m.status === 'loaded' ? 'ok' : 'muted' }, m.status),
      router && el('button', { onclick: () => { saved.model = m.id; store(); toast('Model selected'); } }, saved.model === m.id ? 'In use' : 'Use'),
      router && el('button', { onclick: act(m.status === 'loaded' ? 'unload' : 'load') }, m.status === 'loaded' ? 'Unload' : 'Load')));
  }
  if (s.mode !== 'router') nodes.push(el('p', { class: 'muted' }, 'Load and unload need llama-server router mode.'));
  $('servers').replaceChildren(...nodes);
}

async function runLab() {
  const op = $('lab-op').value, a = $('lab-a').value, b = $('lab-b').value;
  const bodies = {
    tokenize: () => ({ content: a, with_pieces: true }),
    detokenize: () => ({ tokens: (a.match(/\d+/g) || []).map(Number) }),
    'apply-template': () => ({ messages: [{ role: 'user', content: a }] }),
    infill: () => ({ input_prefix: a, input_suffix: b, n_predict: 128 }),
    'v1/embeddings': () => ({ input: a }),
    rerank: () => ({ query: a, documents: b.split('\n').filter(Boolean) }),
  };
  $('lab-out').textContent = 'Running…';
  try {
    const r = await llm(op, bodies[op]());
    let out = r.prompt ?? r.content ?? null;
    if (op === 'v1/embeddings') out = r.data.map(d => `dim ${d.embedding.length}: ${d.embedding.slice(0, 8).join(', ')} …`).join('\n');
    if (op === 'tokenize') out = `${r.tokens.length} tokens\n` + JSON.stringify(r.tokens).slice(0, 4000);
    $('lab-out').textContent = out ?? JSON.stringify(r, null, 2).slice(0, 8000);
  } catch (e) {
    $('lab-out').textContent = e.message;
  }
}

// ---- slash commands ----
const list = async (path, render) => render(await api(path));
const lines = (title, items) => modal(el('h3', {}, title), ...(items.length ? items : [el('p', { class: 'muted' }, 'Nothing configured.')]));
const skillRows = skills => (skills || []).map(k => el('div', {}, el('div', { class: 'row' }, el('strong', { class: 'grow' }, k.name), el('span', { class: 'mono muted' }, `~${k.tokens} tok`)),
  el('p', { class: 'muted' }, k.description), ...(k.issues || []).map(i => el('p', { class: 'warn' }, i))));

export const download = async (name, blob) => {
  if (inWindow) return api('/api/save', { name, content: await blob.text() }); // a webview has no downloads folder
  const a = el('a', { href: URL.createObjectURL(blob), download: name });
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
};

const exportAs = format => guard(async () => {
  if (!sid()) return toast('No session');
  const res = await raw(`/api/sessions/${sid()}/export?format=${format}`);
  await download(`${sid()}.${format}`, await res.blob());
});

async function rewind() {
  if (!sid()) return;
  const points = await api(`/api/sessions/${sid()}/checkpoints`);
  lines('Rewind to before a message', points.reverse().map(p => el('button', { class: 'row', onclick: guard(async () => {
    const preview = await api(`/api/sessions/${sid()}/rewind`, { msg: p.msg, dry: true });
    modal(el('h3', {}, 'Rewind preview'), el('p', {}, preview.length ? `${preview.length} file(s) will be restored.` : 'No files change; only the conversation moves back.'),
      ...preview.map(f => el('pre', {}, f.diff || f.path)),
      el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
        await api(`/api/sessions/${sid()}/rewind`, { msg: p.msg, dry: false });
        $('modal').close();
        await openSession(sid());
        loadInput(p.text);
      }) }, 'Restore')));
  }) }, el('span', { class: 'grow ell' }, p.text), el('span', { class: 'mono muted' }, `${p.files} files`))));
}

async function worktree() {
  const g = await api('/api/git?' + new URLSearchParams({ s: sid() }));
  if (!g.repo) return toast('The project is not a git repository');
  const id = await ensureSession();
  const name = el('input', { class: 'grow mono', placeholder: 'new-branch' });
  const op = body => guard(async () => { await api('/api/git/worktree', { s: id, ...body }); await openSession(id); await worktree(); });
  modal(el('h3', {}, `Worktrees · on ${g.branch || 'detached'}`),
    ...(g.worktrees || []).map(w => el('div', { class: 'row' }, el('span', { class: 'grow ell mono', title: w.path }, `${w.branch || '?'}  ${w.path}`),
      el('button', { onclick: op({ op: 'switch', path: w.path }) }, w.path === g.root ? 'Current' : 'Use here'),
      el('button', { onclick: op({ op: 'remove', path: w.path }) }, 'Remove'))),
    el('div', { class: 'row end' }, name, el('button', { onclick: () => op({ op: 'create', branch: name.value.trim() })() }, 'Create')),
    g.status && el('pre', {}, g.status));
}

async function memory() {
  const m = await api('/api/memory?' + new URLSearchParams({ s: sid() }));
  const text = el('textarea', { rows: 8, value: m.auto });
  modal(el('h3', {}, 'Auto memory'), text, el('div', { class: 'row end' }, el('button', { onclick: guard(async () => { await api('/api/memory', { text: text.value }, 'PUT'); $('modal').close(); }) }, 'Save')),
    el('h3', {}, 'Loaded into the agent'), el('pre', {}, m.loaded || 'Nothing: add AGENTS.md to the project.'));
}

const agentPrompt = text => { $('agent').checked = true; return send(text); };

const COMMANDS = {
  help: ['Commands and keys', () => lines('Commands', [...Object.entries(COMMANDS).map(([n, [h]]) => el('div', { class: 'row' }, el('span', { class: 'mono' }, '/' + n), el('span', { class: 'muted' }, h))),
    el('pre', {}, 'Ctrl/Cmd+K palette · Ctrl/Cmd+B left rail · +Shift right rail · Ctrl+` terminal\nEsc stop · j/k hunks · a accept · x reject · Up/Down history')])],
  model: ['Server and models', () => { toggleRail('right', true); showTab('right', 'engine'); $('servers').scrollIntoView(); }],
  plan: ['Read-only plan mode', () => { $('mode').value = $('mode').value === 'plan' ? 'ask' : 'plan'; $('mode').onchange(); toast('Mode: ' + $('mode').value); }],
  diff: ['Review changes', () => { toggleRail('right', true); showTab('right', 'diff'); }],
  rewind: ['Restore files and history', rewind],
  resume: ['Open a session', () => openPalette('')],
  fork: ['Copy this session', async () => { if (!sid()) return; const s = await api(`/api/sessions/${sid()}/fork`, {}); await refreshSessions(); await openSession(s.id); }],
  context: ['Token budget', () => { toggleRail('right', true); showTab('right', 'context'); }],
  compact: ['Summarize history', async () => { if (sid()) await api(`/api/sessions/${sid()}/compact`, {}); }],
  worktree: ['Git worktrees', worktree],
  hooks: ['Configured hooks', () => list('/api/hooks', h => lines('Hooks', Object.entries(h || {}).flatMap(([ev, hs]) => hs.map(x => el('div', { class: 'row' }, el('strong', {}, ev), el('span', { class: 'mono' }, x.matcher || '*'), el('span', { class: 'mono muted grow ell' }, x.command))))))],
  skills: ['Skills and token cost', () => list('/api/skills?' + new URLSearchParams({ s: sid() }), k => lines('Skills', skillRows(k)))],
  'skill-doctor': ['Find skill problems', () => list('/api/skills?' + new URLSearchParams({ s: sid() }), k => lines('Skill doctor', skillRows((k || []).filter(x => x.issues))))],
  mcp: ['MCP servers', () => list('/api/mcp', m => lines('MCP servers', Object.entries(m).map(([n, v]) => el('div', {}, el('strong', {}, n), v.error ? el('p', { class: 'err' }, v.error) : el('p', { class: 'muted mono' }, [...v.tools, ...(v.resources || []), ...(v.prompts || [])].join('  ') || 'no tools'),
    el('p', { class: 'muted' }, `${(v.resources || []).length} resources · ${(v.prompts || []).length} prompts`)))))],
  'code-review': ['Review the working diff', async () => {
    if (!sid()) return toast('No session');
    const d = await api('/api/diff?' + new URLSearchParams({ s: sid() }));
    if (!d.length) return toast('No changes to review');
    const text = d.map(f => `--- ${f.path} ${f.note || ''}\n` + (f.hunks || []).map(h => `@@ line ${h.new_start + 1}\n${h.lines.join('')}`).join('\n')).join('\n');
    await agentPrompt('Review this diff for bugs, security problems and missing error handling. List findings with file and line, most severe first. Do not edit files.\n\n```diff\n' + text.slice(0, 8000) + '\n```');
  }],
  init: ['Write AGENTS.md', () => agentPrompt('Explore this project (glob, read the main files), then write a short AGENTS.md: what it is, layout, build and test commands, conventions.')],
  memory: ['Project memory', memory],
  export: ['Download JSON or Markdown', () => modal(el('h3', {}, 'Export'), el('div', { class: 'row' }, el('button', { onclick: exportAs('md') }, 'Markdown'), el('button', { onclick: exportAs('json') }, 'JSON')))],
};

export const slashList = () => Object.entries(COMMANDS).map(([name, [help]]) => ({ name, help }));
export const runSlash = guard(async (name, rest) => {
  await COMMANDS[name][1]();
  if (rest?.trim()) loadInput(rest);
});

// ---- palette ----
let palette = [], pick = 0;
function filterPalette() {
  const q = $('pal-q').value.toLowerCase();
  const found = palette.filter(p => p.label.toLowerCase().includes(q)).slice(0, 40);
  pick = Math.max(0, Math.min(pick, found.length - 1));
  $('pal-list').replaceChildren(...found.map((p, i) => el('li', { class: i === pick ? 'on' : '', onclick: () => { $('palette').close(); p.run(); } },
    el('span', { class: 'grow ell' }, p.label), el('span', { class: 'muted' }, p.hint))));
  $('pal-list').children[pick]?.scrollIntoView({ block: 'nearest' });
}

export function openPalette(prefill = '') {
  palette = [
    ...state.sessions.map(s => ({ label: s.title, hint: 'session', run: guard(() => openSession(s.id)) })),
    ...slashList().map(c => ({ label: '/' + c.name, hint: c.help, run: () => runSlash(c.name, '') })),
    { label: 'New session', hint: '', run: guard(newSession) },
    { label: 'Toggle terminal', hint: 'Ctrl+`', run: () => { $('termwrap').hidden = !$('termwrap').hidden; } },
    { label: 'Remote control', hint: 'pair a phone', run: () => { toggleRail('right', true); showTab('right', 'info'); } },
  ];
  pick = 0;
  $('pal-q').value = prefill;
  $('palette').showModal();
  filterPalette();
}

async function renderInfo() {
  const [r, mcp] = [await api('/api/remote'), await api('/api/mcp')];
  const box = $('info');
  box.replaceChildren(el('h3', {}, 'Project'), el('p', { class: 'mono' }, state.info.project), el('h3', {}, 'Remote control'),
    el('p', { class: 'muted' }, r.enabled ? 'Scan to drive these sessions from a phone on the same network.' : r.hint));
  if (r.qr) {
    const wrap = el('div');
    wrap.innerHTML = r.qr; // generated by the server from digits only
    box.append(wrap);
  }
  for (const u of r.urls || []) box.append(el('p', { class: 'mono' }, u));
  box.append(el('h3', {}, 'MCP'), el('p', { class: 'muted' }, Object.keys(mcp).join(', ') || 'none'));
}

export function initPanels() {
  $('sampling').replaceChildren(...SAMPLING.map(([k, step]) => el('label', {}, k, el('input', { type: 'number', step, class: 'mono', placeholder: 'default', value: saved[k] ?? '', oninput: e => { saved[k] = e.target.value; store(); } }))));
  for (const id of ['stopseq', 'grammar', 'schema', 'system']) {
    $(id).value = saved[id] || '';
    $(id).oninput = () => {
      saved[id] = $(id).value;
      store();
      if (id === 'schema') {
        try { if (saved.schema.trim()) JSON.parse(saved.schema); $('schema-err').textContent = ''; } catch (e) { $('schema-err').textContent = e.message; }
      }
    };
  }
  renderLibrary();
  $('promptlib').onchange = () => { const n = $('promptlib').value; if (n) { $('system').value = library[n]; $('system').oninput(); } };
  $('prompt-save').onclick = () => {
    const name = el('input', { class: 'grow', value: $('promptlib').value, placeholder: 'name' });
    modal(el('h3', {}, 'Save system prompt'), el('form', { class: 'row', onsubmit: e => {
      e.preventDefault();
      if (!name.value.trim()) return;
      library[name.value.trim()] = $('system').value;
      localStorage.setItem('prompts', JSON.stringify(library));
      renderLibrary();
      $('modal').close();
    } }, name, el('button', {}, 'Save')));
  };
  $('prompt-del').onclick = () => { delete library[$('promptlib').value]; localStorage.setItem('prompts', JSON.stringify(library)); renderLibrary(); };
  $('lab-op').onchange = () => { $('lab-b').hidden = !['infill', 'rerank'].includes($('lab-op').value); };
  $('lab-run').onclick = guard(runLab);
  $('t-model').onclick = () => runSlash('model');
  $('pal-q').oninput = () => { pick = 0; filterPalette(); };
  $('pal-q').onkeydown = e => {
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); pick += e.key === 'ArrowDown' ? 1 : -1; filterPalette(); }
    else if (e.key === 'Enter') { e.preventDefault(); $('pal-list').children[pick]?.click(); }
  };
  document.querySelector('.tabs[data-group="right"]').addEventListener('click', e => { if (e.target.dataset.tab === 'info') guard(renderInfo)(); });
  $('import').onclick = () => {
    const input = el('input', { type: 'file', accept: '.json', onchange: guard(async () => {
      const s = await api('/api/import', JSON.parse(await input.files[0].text()));
      await refreshSessions();
      await openSession(s.id);
    }) });
    input.click();
  };
  loadDiff();
}
