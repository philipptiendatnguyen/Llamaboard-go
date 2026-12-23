// Three pages of the settings: reaching the app from outside, scheduled tasks, and the tools the model works with.
import { el, state, sid, api, toast, guard, modal, sure, on, toggle, copy } from './core.js';
import { pref, setPref } from './prefs.js';
import { endpoints, TIERS } from './picker.js';
import { duration, count } from './stats.js';

const q = () => new URLSearchParams({ s: sid() });
const btn = (label, run, props) => el('button', { type: 'button', onclick: guard(run), ...props }, label);
const set = (name, control, ...notes) => el('div', { class: 'set' }, el('span', {}, name), control, notes.filter(Boolean).map(n => el('p', {}, n)));
const select = (label, options, value, change) => { const s = el('select', { 'aria-label': label, onchange: () => change?.(s.value) }, options.map(([id, name]) => el('option', { value: id, selected: id === value }, name))); return s; };
const when = at => new Date(at * 1000).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' });

// part is a piece of a page that loads by itself and can load again.
function part(read, rows) {
  const box = el('div'), show = v => box.replaceChildren(...rows(v, load, show).flat(2).filter(Boolean)), load = box.again = guard(async () => show(await read()));
  load();
  return box;
}

// secretField takes a key and never shows one that is stored.
function secretField(name, stored, saved, label = 'Key') {
  const input = el('input', { type: 'password', autocomplete: 'off', placeholder: stored ? `${label}: stored` : label, 'aria-label': `${label} for ${name}` });
  return el('form', { class: 'row', onsubmit: guard(async e => { e.preventDefault(); await api('/api/secrets/' + name, { value: input.value }, 'PUT'); input.value = ''; saved(); }) }, input, el('button', {}, stored ? 'Replace' : 'Save'),
    stored && btn('Delete', async () => { await api('/api/secrets/' + name, { value: '' }, 'PUT'); saved(); }));
}

// ---- from outside ----

function doors(a, load, show) {
  const port = (value, label) => el('input', { type: 'number', min: 1024, max: 65535, value: value || '', 'aria-label': label, class: 'short' });
  const rp = port(a.remote.port, 'Port of Remote Control'), ap = port(a.api.port, 'Port of the local API'), bp = port(a.browser, 'Port of the browser');
  const tunnel = el('input', { value: a.remote.public || '', placeholder: 'https://… of your tunnel, if you use one', 'aria-label': 'Public address' });
  const send = (path, body) => guard(async () => { try { show(await api('/api/access/' + path, body())); } catch (e) { load(); throw e; } })();
  const code = el('div', { class: 'qr' });
  if (a.remote.on && a.remote.qr) code.innerHTML = a.remote.qr; // drawn by this app's own server
  return [el('h3', {}, 'Remote Control'), set('Watch and steer from a phone', toggle('Remote Control', a.remote.on, is => send('remote', () => ({ on: is, port: Number(rp.value) || 0, public: tunnel.value.trim() }))), 'Off until you turn it on. A phone gets in only with the code below, and that code changes every time. The connection inside your network is not encrypted: use a tunnel with https on networks you do not trust.'),
    set('Port', rp), set('Address of a tunnel', tunnel), a.remote.on && [code, ...a.remote.urls.map(u => el('div', { class: 'line' }, el('span', { class: 'mono ell grow' }, u.replace(/#.*/, '')), btn('Copy with the code', () => copy(u))))],
    set('Approve from phone', toggle('Approve from phone', a.approve, is => send('approve', () => ({ on: is }))), 'Lets paired phones and channels answer when the model asks for permission.'),
    el('h3', {}, 'Local API'), set('For scripts on this computer', toggle('Local API', a.api.on, is => send('api', () => ({ on: is, port: Number(ap.value) || 0 }))), 'Sessions, tools, permissions and models over HTTP and JSON-RPC, only at 127.0.0.1 and only with the token. API.md describes it.', a.api.error && el('span', { class: 'err' }, a.api.error)), set('Port', ap),
    a.api.on && el('div', { class: 'row wrap' }, el('span', { class: 'mono grow ell' }, a.api.url), btn('Copy the token', () => copy(a.api.token)), btn('New token', async () => { if (await sure('Make a new token?', 'Scripts with the old one lose access.', 'New token')) await send('api', () => ({ on: true, renew: true, port: a.api.port })); })),
    el('h3', {}, 'Browser'), set('Debugging port of your browser', el('div', { class: 'row' }, bp, btn(a.browser ? 'Disconnect' : 'Connect', async () => {
      const r = await api('/api/access/browser', { port: a.browser ? 0 : Number(bp.value) || 9222 });
      toast(r.port ? `Connected. ${r.tabs} tab${r.tabs === 1 ? ' is' : 's are'} open` : 'Disconnected');
      load();
    })), 'The model can then read the page, the console and the requests of a tab. Start the browser yourself, with a profile of its own:', el('span', { class: 'mono' }, 'chrome --remote-debugging-port=9222 --user-data-dir=<a new folder>'))];
}

const CHANNEL = { telegram: ['Telegram', 'Make a bot with @BotFather and store its token here. Then pair: send the code to the bot.'], discord: ['Discord', 'The token of a bot that may read and write in the channel. Without the Message Content intent it hears only direct messages and mentions.'],
  webhook: ['Webhook', 'Sends a JSON message to an address. It cannot answer.'], mcp: ['MCP channel', 'A server from the Connectors panel that brings messages, such as a bridge to iMessage.'] };

function channel(c, show) {
  const [name, note] = CHANNEL[c.kind], to = el('input', { value: c.to || '', placeholder: c.kind === 'webhook' ? 'https://…' : 'Channel ID', 'aria-label': `Where ${name} sends to` });
  const server = el('input', { value: c.server || '', placeholder: 'Server', 'aria-label': 'MCP server' }), tool = el('input', { value: c.tool || '', placeholder: 'Tool that sends', 'aria-label': 'Tool that sends' });
  const save = is => guard(async () => { try { show(await api('/api/channels/' + c.kind, { on: is, to: to.value, server: server.value, tool: tool.value }, 'PUT')); } catch (e) { show(await api('/api/channels')); throw e; } })();
  const op = (label, path) => btn(label, async () => { const list = await api(`/api/channels/${c.kind}/${path}`, {}); if (path === 'test') toast('Sent'); show(Array.isArray(list) ? list : await api('/api/channels')); });
  return el('div', { class: 'server' }, el('div', { class: 'row' }, el('strong', { class: 'grow' }, name), c.on && el('span', { class: 'muted' }, c.error ? '' : c.paired ? 'Paired' : c.kind === 'webhook' ? 'On' : 'Not paired yet'), toggle(name, c.on, save)), el('p', { class: 'muted' }, note), c.error && el('p', { class: 'err' }, c.error),
    c.code && el('p', {}, 'Send this code there within ten minutes: ', el('strong', { class: 'mono' }, c.code)),
    c.kind !== 'mcp' && secretField(c.kind, c.key, async () => show(await api('/api/channels')), c.kind === 'webhook' ? 'Secret, if wanted' : 'Token'),
    (c.kind === 'discord' || c.kind === 'webhook') && el('div', { class: 'row' }, to, btn('Save', () => save(c.on))), c.kind === 'mcp' && el('div', { class: 'row' }, server, tool, btn('Save', () => save(c.on))),
    c.on && el('div', { class: 'row' }, c.kind !== 'webhook' && (c.paired ? op('Unpair', 'unpair') : op('Pair', 'pair')), op('Send a test', 'test')));
}

export const remote = () => [part(() => api('/api/access'), doors), el('h3', {}, 'Channels'), el('p', { class: 'muted' }, 'They tell you when a run ends or waits for you. You can write back to steer it.'), part(() => api('/api/channels'), (list, load, show) => list.map(c => channel(c, show)))];

// ---- scheduled tasks ----

const MODES = [['plan', 'Plan, read only'], ['ask', 'Manual: whatever needs a yes is refused'], ['edits', 'Accept edits'], ['auto', 'Auto'], ['restricted', 'Allowed list only']];

function taskForm(t, done) {
  const field = (key, props) => el('input', { value: t[key] ?? '', ...props });
  const name = field('name', { required: true, maxLength: 100 }), at = field('when', { required: true, class: 'mono', placeholder: '0 9 * * 1-5' }), dir = field('dir', { class: 'mono', placeholder: state.info.project }), model = field('model', { class: 'mono', placeholder: 'The one in use' });
  const prompt = el('textarea', { rows: 6, required: true, value: t.prompt || '' }), steps = field('max_steps', { type: 'number', min: 0, placeholder: 'By effort' }), effort = select('Effort', Object.entries(TIERS), t.effort || 'medium'), mode = select('Mode', MODES, t.mode || 'plan');
  return [el('h3', {}, t.id ? t.name : 'New task'), el('form', { onsubmit: guard(async e => {
    e.preventDefault();
    done(await api('/api/schedules/' + (t.id || 'new'), { name: name.value, when: at.value, prompt: prompt.value, dir: dir.value.trim() || state.info.project, model: model.value.trim(), effort: effort.value, mode: mode.value, max_steps: Number(steps.value) || 0, paused: !!t.paused }, 'PUT'));
  }) }, el('div', { class: 'grid' }, el('label', {}, 'Name', name), el('label', { title: 'Minute, hour, day, month, weekday; or @daily, @hourly, @every 30m' }, 'When, as in cron', at), el('label', {}, 'Folder', dir), el('label', {}, 'Model', model), el('label', {}, 'Effort', effort), el('label', {}, 'Mode', mode), el('label', {}, 'Most steps', steps)),
  el('label', {}, 'What to do', prompt), el('p', { class: 'muted' }, 'Nobody is there to answer, so whatever the mode would ask for is refused. It runs while this app is open; a time that was missed is left out.'),
  el('div', { class: 'row end' }, el('button', { type: 'button', onclick: () => done() }, 'Cancel'), el('button', { class: 'primary' }, 'Save')))];
}

export function schedules() {
  const box = part(() => api('/api/schedules'), (list, load, show) => {
    const done = l => l ? show(l) : load(), edit = t => box.replaceChildren(...taskForm(t, done)), op = (t, name) => async () => show(await api(`/api/schedules/${t.id}/${name}`, {}));
    return [...list.map(t => el('div', { class: 'server' }, el('div', { class: 'row' }, el('i', { class: t.state === 'running' ? 'pulse' : t.paused ? 'dot' : 'dot on' }), el('strong', { class: 'grow ell' }, t.name), el('span', { class: 'muted' }, t.state === 'running' ? 'Running' : t.paused ? 'Paused' : t.next ? 'Next ' + when(t.next) : ''),
      t.state === 'running' ? btn('Stop', op(t, 'stop')) : btn('Run now', op(t, 'run')), btn(t.paused ? 'Go on' : 'Pause', op(t, t.paused ? 'resume' : 'pause')), btn('Change', () => edit(t)), btn('Delete', async () => { if (await sure(`Delete ${t.name}?`, 'Its log goes with it. The chats it made stay.', 'Delete')) show(await api('/api/schedules/' + t.id, undefined, 'DELETE')); })),
    el('p', { class: 'muted ell mono' }, `${t.when}  ${t.dir}`), t.runs?.length > 0 && el('details', { class: 'fold' }, el('summary', {}, `${t.runs.length} run${t.runs.length === 1 ? '' : 's'}, the last ${t.runs[0].code ? 'failed' : 'went well'}`),
      t.runs.map(r => el('div', { class: 'run' }, el('div', { class: 'row' }, el('i', { class: r.code ? 'dot bad' : 'dot on' }), el('span', { class: 'grow' }, when(r.at)), el('span', { class: 'muted' }, `${duration(1000 * r.seconds)}, ${r.steps} steps, ${count(r.tokens)} tokens, ${r.files} files`)), el('p', { class: r.error ? 'err' : 'muted' }, r.error || r.text)))))),
    !list.length && el('p', { class: 'muted' }, 'Nothing is planned. A task runs a prompt at set times, without anyone at the keyboard.'), el('div', { class: 'row end' }, btn('New task', () => edit({}), { class: 'primary' }))];
  });
  watch = () => { if (box.isConnected && !box.querySelector('form')) box.again(); };
  return [box];
}
let watch = () => {}; // refreshes the page of the tasks while it is open

// ---- what the model works with ----

function vault(v, load) {
  const pass = el('input', { type: 'password', autocomplete: 'off', 'aria-label': 'Passphrase', required: true });
  const plain = endpoints().filter(e => e.plain_key).map(e => e.name);
  return [set('API keys and tokens are kept in', el('span', {}, v.name), v.kind === 'system' ? 'The key store of your system. They are never written to a settings file, a log or an export.' : 'Encrypted with your passphrase. They are never written to a settings file, a log or an export.'),
    v.locked && el('form', { class: 'row', onsubmit: guard(async e => { e.preventDefault(); await api('/api/vault/unlock', { passphrase: pass.value }); toast('Unlocked'); load(); }) }, pass, el('button', { class: 'primary' }, 'Unlock')),
    plain.length > 0 && el('p', { class: 'warn' }, `The key of ${plain.join(', ')} stands readable in a file of this app. Write env:NAME there instead, or enter the key again in Servers once there is a key store.`)];
}

const ENGINES = [['', 'Off'], ['searxng', 'SearXNG, your own server'], ['brave', 'Brave Search'], ['tavily', 'Tavily']];
function search(has, load) {
  const s = pref('search', {}), url = el('input', { value: s.url || '', class: 'mono', placeholder: 'http://127.0.0.1:8888', 'aria-label': 'Address of SearXNG', onchange: () => setPref('search', { ...pref('search', {}), url: url.value.trim() }) });
  return [set('Web search', select('Web search', ENGINES, s.engine || '', engine => { setPref('search', engine ? { ...s, engine } : null); load(); }), 'Pages can be read without it. Searching needs one of these.'),
    s.engine === 'searxng' && set('Address', url, 'Its settings must allow the JSON format.'), s.engine && s.engine !== 'searxng' && set('Key', secretField('search', has.search, load))];
}

function hookList(h, load) {
  const rows = hooks => Object.entries(hooks || {}).flatMap(([event, list]) => list.map(x => el('div', { class: 'line' }, el('strong', {}, event), el('span', { class: 'mono' }, x.matcher || '*'), el('span', { class: 'mono muted grow ell', title: x.command || x.prompt }, x.command || `Asks a model: ${x.prompt}`))));
  const trust = (f, allow) => guard(async () => {
    if (allow && !await sure('Allow these hooks?', `${f.path} starts these commands on this computer, by itself. If the file changes you are asked again.`, 'Allow')) return;
    await api('/api/hooks/trust', { s: sid(), path: f.path, hash: f.hash, allow });
    load();
  });
  return [...rows(h.own), ...h.project.map(f => el('div', { class: 'server' }, el('div', { class: 'row' }, el('strong', { class: 'mono grow ell' }, f.path), f.error ? '' : f.trusted ? el('button', { type: 'button', onclick: trust(f, false) }, 'Do not allow') : el('button', { type: 'button', class: 'primary', onclick: trust(f, true) }, 'Allow…')), f.changed && el('p', { class: 'warn' }, 'Changed since you allowed them. Until you allow them again they do not run, and every tool call asks you.'), f.error ? el('p', { class: 'err' }, f.error) : rows(f.hooks))),
    !h.project.length && !rows(h.own).length && el('p', { class: 'muted' }, `None. Hooks run a command at ${h.events.join(', ')}. They live in .llamaboard/hooks.json of a project; those in .claude/settings.json are read too.`)];
}

const skillRow = k => el('details', { class: 'fold' }, el('summary', {}, el('span', { class: 'mono grow ell' }, '/' + k.name), k.issues?.length > 0 && el('span', { class: 'warn' }, 'Has problems'), el('span', { class: 'muted' }, k.source)), el('p', {}, k.description), el('p', { class: 'muted' }, [k.auto ? 'The model may start it by itself' : 'Only you start it', k.fork && 'runs as an agent of its own', k.model && `uses ${k.model}`, `~${count(k.tokens)} tokens`].filter(Boolean).join(', ')),
  (k.issues || []).map(i => el('p', { class: 'warn' }, i)), k.path && el('p', { class: 'mono muted' }, k.path));

export function tools() {
  const c = pref('classifier', {}), voice = el('input', { value: pref('voice', ''), placeholder: 'whisper-1', 'aria-label': 'Model for dictation', onchange: () => setPref('voice', voice.value.trim() || null) });
  const judge = el('input', { value: c.model || '', class: 'mono', placeholder: 'Model name', 'aria-label': 'Model that judges', onchange: () => setPref('classifier', judge.value.trim() ? { ...pref('classifier', {}), model: judge.value.trim() } : null) });
  const at = select('Server of that model', endpoints().map(e => [e.id, e.name]), c.endpoint || endpoints().find(e => e.active)?.id, endpoint => setPref('classifier', { ...pref('classifier', {}), endpoint }));
  return [el('h3', {}, 'Keys'), part(() => api('/api/vault'), vault), el('h3', {}, 'Web'), part(() => api('/api/secrets'), search),
    el('h3', {}, 'Auto mode'), set('A small model looks at risky steps first', el('div', { class: 'row' }, at, judge), 'Rules decide without it, and what they forbid stays forbidden. A fast local model is enough. Without a name, the rules decide alone.'),
    el('h3', {}, 'Dictation'), set('Model that writes down what you say', voice, 'Needs a server in use that offers /v1/audio/transcriptions. The button shows up once a name is set.'),
    el('h3', {}, 'Hooks'), part(() => api('/api/hooks?' + q()), hookList), el('h3', {}, 'Skills'), part(() => api('/api/skills?' + q()), list => list.map(skillRow))];
}

// ---- doctor ----

export const doctor = guard(async () => {
  const DOT = { ok: 'dot on', warn: 'dot busy', fail: 'dot bad', off: 'dot' }, WORD = { ok: 'Fine', warn: 'Look at this', fail: 'Broken', off: 'Not in use' };
  modal(el('h3', {}, 'Doctor'), part(() => api('/api/doctor?' + q()), list => list.map(f => el('div', { class: 'finding' }, el('i', { class: DOT[f.state], role: 'img', 'aria-label': WORD[f.state] }), el('strong', {}, f.name), el('span', { class: f.state === 'off' ? 'muted' : '' }, f.text)))));
});

export function initAccess() { on('schedules', () => watch()); }
