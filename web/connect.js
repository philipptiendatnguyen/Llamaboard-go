// The Connectors panel: MCP servers, what they offer, and what the model may use without asking.
import { $, el, api, guard, modal, sure, on, later, tell, toggle } from './core.js';
import { icon } from './icons.js';
import { delay } from './stats.js';
import { shown } from './layout.js';

const DOT = { ready: 'dot on', connecting: 'pulse', failed: 'dot bad', off: 'dot' };
const RULES = [['', 'By mode'], ['allow', 'Allow'], ['ask', 'Ask'], ['off', 'Off']];
const FEW = 6; // rows shown before "Show more"
const at = name => '/api/mcp/' + encodeURIComponent(name);
const open = new Set(), all = new Set(); // servers unfolded, and those shown in full

function toolRow(v, t) {
  const pick = el('select', { 'aria-label': `What the model may do with ${t.name}`, disabled: v.fixed, onchange: guard(() => api(at(v.name) + '/rule', { tool: t.name, rule: pick.value })) }, RULES.map(([id, label]) => el('option', { value: id, selected: id === (t.rule || '') }, label)));
  return el('div', { class: 'line' }, el('span', { class: 'grow ell', title: t.description || t.name }, el('span', { class: 'mono' }, t.name), t.look && el('span', { class: 'muted' }, ' only reads')), pick);
}

async function usePrompt(v, p) {
  const fields = (p.args || []).map(a => [a, el('input', { required: !!a.required, title: a.description || '' })]);
  const run = guard(async e => {
    e?.preventDefault();
    const { text } = await api(at(v.name) + '/prompt', { prompt: p.name, args: Object.fromEntries(fields.map(([a, i]) => [a.name, i.value])) });
    $('modal').close();
    tell('input', text);
  });
  if (!fields.length) return run();
  modal(el('h3', {}, p.name), p.description && el('p', { class: 'muted' }, p.description), el('form', { onsubmit: run }, fields.map(([a, i]) => el('label', {}, a.name, i)), el('div', { class: 'row end' }, el('button', { class: 'primary' }, 'Put into the message box'))));
}

const readResource = (v, r) => guard(async () => { const { text } = await api(at(v.name) + '/read', { uri: r.uri }); modal(el('h3', {}, r.name || r.uri), el('pre', {}, text)); });

function more(v) {
  const rows = [...v.tools.map(t => toolRow(v, t)), ...v.prompts.map(p => el('div', { class: 'line' }, el('span', { class: 'grow ell', title: p.description || '' }, p.name, el('span', { class: 'muted' }, ' prompt')), el('button', { type: 'button', onclick: guard(() => usePrompt(v, p)) }, 'Use'))),
    ...v.resources.map(r => el('div', { class: 'line' }, el('span', { class: 'grow ell', title: r.uri }, r.name || r.uri, el('span', { class: 'muted' }, ' resource')), el('button', { type: 'button', onclick: readResource(v, r) }, 'Read')))];
  const cut = !all.has(v.name) && rows.length > FEW;
  return [...cut ? rows.slice(0, FEW) : rows, cut && el('button', { type: 'button', class: 'bare', onclick: () => { all.add(v.name); draw(); } }, `Show ${rows.length - FEW} more`)];
}

function server(v) {
  const facts = v.state === 'ready' ? [`${v.tools.length} tool${v.tools.length === 1 ? '' : 's'}`, delay(v.ms)].join(' · ') : { connecting: 'Connecting…', off: 'Off', failed: 'Not connected' }[v.state], is = open.has(v.name);
  const head = el('button', { type: 'button', class: 'line', 'aria-expanded': String(is), title: v.target, onclick: () => { if (!open.delete(v.name)) open.add(v.name); draw(); } }, el('i', { class: DOT[v.state] }), el('span', { class: 'ell grow' }, v.name), el('span', { class: 'muted' }, facts), icon('next'));
  return el('div', { class: 'connector' }, head, v.error && el('p', { class: 'err' }, v.error), v.state === 'failed' && el('button', { type: 'button', onclick: again(v) }, 'Reconnect'),
    is && el('div', { class: 'inside' }, more(v), el('div', { class: 'row wrap' }, v.state === 'ready' && el('button', { type: 'button', onclick: again(v) }, 'Reconnect'), !v.fixed && el('button', { type: 'button', onclick: () => form(v) }, 'Change'), el('span', { class: 'grow' }),
      v.fixed ? el('span', { class: 'muted' }, 'Set up in settings.json') : toggle(`Use ${v.name}`, v.state !== 'off', guard(async is => { await api(`${at(v.name)}/${is ? 'reconnect' : 'off'}`, {}); load(); })))));
}
const again = v => guard(async () => { await api(at(v.name) + '/reconnect', {}); load(); });

// words takes a command line apart; quotes hold a part with spaces together.
export const words = line => [...line.matchAll(/"([^"]*)"|'([^']*)'|(\S+)/g)].map(m => m[1] ?? m[2] ?? m[3]);
const join = parts => parts.map(p => /\s/.test(p) || !p ? `"${p}"` : p).join(' ');
const table = lines => Object.fromEntries(lines.split('\n').map(l => l.match(/^\s*([^=:\s]+)\s*[=:]\s*(.*)$/)).filter(Boolean).map(m => [m[1], m[2].trim()]));
const lines = o => Object.entries(o || {}).map(([k, v]) => `${k}=${v}`).join('\n');

function form(v) {
  const c = v?.config || {}, name = el('input', { required: true, value: v?.name || '', disabled: !!v, pattern: '[\\w\\-]+', title: 'Letters, digits, - and _', placeholder: 'files' });
  const target = el('input', { required: true, class: 'mono', value: c.url || join([c.command, ...c.args || []].filter(Boolean)), placeholder: 'npx -y some-server, or https://…' });
  const extra = el('textarea', { rows: 3, class: 'mono', value: lines(c.url ? c.headers : c.env), placeholder: 'NAME=value, one a line. $NAME reads an environment variable' });
  const old = el('input', { type: 'checkbox', checked: c.type === 'sse' });
  modal(el('h3', {}, v ? v.name : 'Add an MCP server'), el('form', { onsubmit: guard(async e => {
    e.preventDefault();
    const to = target.value.trim(), web = /^https?:/i.test(to), [command, ...args] = words(to);
    await api(at(name.value.trim()), { ...web ? { url: to, headers: table(extra.value), type: old.checked ? 'sse' : '' } : { command, args, env: table(extra.value) }, rules: c.rules }, 'PUT');
    $('modal').close();
    open.add(name.value.trim());
    load();
  }) }, el('label', {}, 'Name', name), el('label', {}, 'Command or address', target), el('label', {}, 'Environment of the command, or headers for the address', extra), el('label', { class: 'check' }, old, 'Older servers: SSE instead of streamable HTTP'),
    el('p', { class: 'muted' }, 'A command runs on this computer with your rights. Only add servers you trust.'),
    el('div', { class: 'row end' }, v && el('button', { type: 'button', onclick: guard(async () => {
      if (!await sure(`Remove ${v.name}?`, 'The model can no longer use its tools.', 'Remove')) return;
      await api(at(v.name), undefined, 'DELETE');
      $('modal').close();
      load();
    }) }, 'Remove'), el('button', { class: 'primary' }, v ? 'Save' : 'Add'))));
}

let list = [], whole = false;
function draw() {
  const here = document.activeElement?.title, few = whole ? list : list.slice(0, 12);
  $('connect').replaceChildren(el('div', { class: 'row head' }, el('h3', { class: 'grow' }, 'MCP servers'), el('button', { type: 'button', onclick: () => form() }, 'Add')), ...few.map(server),
    ...few.length < list.length ? [el('button', { type: 'button', class: 'bare', onclick: () => { whole = true; draw(); } }, 'Show more')] : [], ...list.length ? [] : [el('p', { class: 'muted' }, 'None yet. An MCP server gives the model more tools: a browser, a database, your issue tracker.')]);
  if (here) [...$('connect').querySelectorAll('.line')].find(n => n.title === here)?.focus();
}

const load = later(guard(async () => {
  if (!shown('connect')) return;
  list = await api('/api/mcp');
  draw();
}), 150);

export function initConnect() {
  on('tab', name => { if (name === 'connect') load(); });
  on('mcp', load);
  on('wake', load);
}
