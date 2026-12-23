// The settings window: appearance, model servers, performance, data, and what this version is.
import { $, el, state, api, raw, toast, guard, sure, wideModal, on, download, pickFile, copy, seg, segBox, toggle } from './core.js';
import { pref, setPref, applyLook } from './prefs.js';
import { delay } from './stats.js';
import { endpoints, look, forget, refreshInfo, pickModel, serverView } from './picker.js';
import { refreshSessions, newSession } from './sessions.js';
import { remote, schedules, tools } from './access.js';

// set is one line: what it is, the control, and a note where the name does not say enough.
const set = (name, control, note) => el('div', { class: 'set' }, el('span', {}, name), control, note && el('p', {}, note));

// ---- appearance ----

const pickOne = (name, key, options, or) => {
  const box = segBox(name), draw = () => seg(box, options, pref(key, or), id => { setPref(key, id === or ? null : id); draw(); });
  draw();
  return box;
};
const flip = (name, key) => toggle(name, pref(key), is => setPref(key, is || null));

function accents() {
  const names = ['blue', 'green', 'orange', 'rose', 'graphite'];
  const box = el('div', { class: 'row', role: 'radiogroup', 'aria-label': 'Accent colour' });
  const draw = () => box.replaceChildren(...names.map((n, i) => el('button', { type: 'button', role: 'radio', class: `swatch sw-${n}`, title: n, 'aria-label': n, 'aria-checked': String(pref('accent', 'blue') === n), tabIndex: pref('accent', 'blue') === n ? 0 : -1,
    onclick: () => { setPref('accent', i ? n : null); draw(); box.children[i].focus(); },
    onkeydown: e => { const step = { ArrowRight: 1, ArrowLeft: -1 }[e.key]; if (step) box.children[(i + step + names.length) % names.length].click(); } })));
  draw();
  return box;
}

function appearance() {
  const size = el('input', { type: 'range', min: 12, max: 20, step: 1, value: pref('size', 14), 'aria-label': 'Text size', oninput: () => { setPref('size', Number(size.value)); shown.textContent = size.value + ' px'; } }), shown = el('span', { class: 'muted' }, size.value + ' px');
  return [set('Theme', pickOne('Theme', 'theme', [['dark', 'Dark'], ['light', 'Light'], ['system', 'System']], 'dark')), set('Accent', accents()), set('High contrast', toggle('High contrast', pref('contrast') === 'high', is => setPref('contrast', is ? 'high' : null)), 'Stronger lines, and grey text that is easier to read.'),
    set('Density', pickOne('Density', 'density', [['comfortable', 'Comfortable'], ['compact', 'Compact']], 'comfortable')), set('Text of the chat', pickOne('Font', 'font', [['system', 'System'], ['serif', 'Serif'], ['mono', 'Mono']], 'system')), set('Text size', el('div', { class: 'row' }, shown, size)),
    set('Reasoning', pickOne('Reasoning', 'reasoning', [['fold', 'Folds away'], ['open', 'Stays open'], ['hide', 'Hidden']], 'fold'), 'What happens to the thoughts of a model once its answer starts.'),
    set('Line numbers in code', flip('Line numbers in code', 'nums')), set('Wrap long lines of code', flip('Wrap long lines of code', 'wrap')), el('p', { class: 'muted' }, 'Movement follows the setting of your system: with reduced motion, nothing slides or fades.')];
}

// ---- servers ----

const KIND = [['', 'Find out'], ['llama.cpp', 'llama.cpp'], ['ollama', 'Ollama'], ['openai', 'OpenAI, chat completions'], ['openai-responses', 'OpenAI, responses'], ['anthropic', 'Anthropic, messages'], ['gemini', 'Google Gemini']];
const FACTS = [['tools', 'Calls tools'], ['vision', 'Reads images'], ['reasoning', 'Reasons first'], ['prompt_cache', 'Caches prompts']];
const NUMBERS = [['n_ctx', 'Context window, tokens'], ['max_out', 'Longest answer, tokens'], ['rate_in', '$ per 1M read'], ['rate_out', '$ per 1M written'], ['rate_cache', '$ per 1M from the cache']];
const YES = [['', 'Not known'], ['true', 'Yes'], ['false', 'No']];
const select = (options, value) => el('select', {}, options.map(([id, label]) => el('option', { value: id, selected: id === String(value ?? '') }, label)));
const yes = box => box.value ? box.value === 'true' : undefined;
let presets = null; // the providers the app knows

function servers() {
  const box = el('div');
  const draw = guard(async () => {
    presets ||= await api('/api/providers');
    const found = el('div');
    box.replaceChildren(...endpoints().map(row), found, el('div', { class: 'row end' }, el('button', { type: 'button', class: 'primary', onclick: () => form({}) }, 'Add a provider')));
    const known = endpoints().map(e => { try { return new URL(e.url).port; } catch { return ''; } });
    const local = (await api('/api/providers/local')).filter(p => !known.includes(new URL(p.url).port));
    if (local.length) found.replaceChildren(el('h3', {}, 'Found on this computer'), ...local.map(p => el('div', { class: 'line' }, el('i', { class: 'dot on' }), el('strong', {}, p.name), el('span', { class: 'muted grow ell' }, `${p.models.length} models${p.loaded?.length ? `, ${p.loaded.length} loaded` : ''}`), el('button', { type: 'button', onclick: () => form({ name: p.name, url: p.url, kind: p.kind }) }, 'Add'))));
  });
  const again = async () => { await refreshInfo(); if (box.isConnected) await draw(); };

  function row(e) {
    const dot = el('i', { class: 'dot busy' }), facts = el('span', { class: 'muted ell grow' }, 'Checking…');
    const say = v => {
      dot.className = 'dot ' + (v.online ? 'on' : 'bad');
      facts.textContent = v.online ? [v.info.kind, delay(v.ping_ms), `${v.info.models?.length || 0} models`].join(' · ') : v.error;
      facts.title = facts.textContent;
    };
    look(e.id).then(say, err => say({ online: false, error: err.message }));
    const price = e.rate_in || e.rate_out ? `$${e.rate_in || 0} / $${e.rate_out || 0} per 1M` : e.local && 'Local · $0';
    return el('div', { class: 'server' }, el('div', { class: 'row' }, dot, el('strong', {}, e.name), e.active && el('span', { class: 'tag' }, 'In use'), e.fixed && el('span', { class: 'tag', title: 'Set up in settings.json' }, 'Fixed'), facts,
      !e.active && el('button', { type: 'button', onclick: guard(async () => { await pickModel(e.id, e.default || serverView(e.id)?.info.model || ''); await draw(); }) }, 'Use'), !e.fixed && el('button', { type: 'button', onclick: () => form(e) }, 'Change')),
    el('p', { class: 'muted mono ell' }, [e.url, e.key && (e.key.startsWith('env:') ? e.key : `key ${e.key}`), price].filter(Boolean).join(' · ')));
  }

  function form(e) {
    const local = e.id === 'local', list = el('datalist', { id: 'models-of' }), models = structuredClone(e.models || {});
    const input = (key, props) => el('input', { value: e[key] || '', ...props });
    const name = input('name', { required: true, maxLength: 60, disabled: local }), url = input('url', { required: true, class: 'mono', placeholder: 'http://127.0.0.1:8080' }), key = input('key', { class: 'mono', autocomplete: 'off', type: 'password', placeholder: 'None' });
    key.onfocus = () => key.select(); // a stored one shows as dots, and typing replaces it
    const kind = select(KIND, e.kind), vision = select(YES, e.vision), bearer = el('input', { type: 'checkbox', checked: e.auth === 'bearer' }), usual = input('default', { class: 'mono', placeholder: 'The first one' });
    const number = (k, from = e) => el('input', { type: 'number', min: 0, step: 'any', value: from[k] || '', placeholder: 'Not known' }), ctx = number('n_ctx'), rateIn = number('rate_in'), rateOut = number('rate_out');
    usual.setAttribute('list', 'models-of');
    const bearerRow = el('label', { class: 'check' }, bearer, 'Send the key as Authorization: Bearer, not as x-api-key'), hint = el('p', { class: 'muted' }), verdict = el('p', { role: 'status', class: 'muted' });
    const adapt = () => {
      const p = presets.find(p => p.url === url.value.trim());
      bearerRow.hidden = kind.value !== 'anthropic';
      hint.textContent = `The key is kept in the key store of your system, or encrypted with your passphrase where there is none. It never shows up in settings, logs or exports.${p?.env ? ` Write env:${p.env} to read it from that environment variable instead.` : ' Write env:NAME to read it from an environment variable instead.'}`;
    };
    kind.onchange = url.onchange = adapt;
    const preset = !e.id && select([['', 'Another address'], ...presets.map((p, i) => [String(i), p.name])]);
    if (preset) preset.onchange = () => { const p = presets[preset.value]; if (p) [name.value, url.value, kind.value] = [p.name.split(',')[0], p.url, p.kind]; adapt(); };
    const entry = () => ({ id: e.id, name: name.value, url: url.value.trim(), key: key.value.trim(), kind: kind.value, auth: kind.value === 'anthropic' && bearer.checked ? 'bearer' : '', default: usual.value.trim(), vision: yes(vision), n_ctx: Number(ctx.value) || 0, rate_in: Number(rateIn.value) || 0, rate_out: Number(rateOut.value) || 0, models });
    const offer = found => list.replaceChildren(...found.map(m => el('option', { value: m.id })));
    if (e.id) offer(serverView(e.id)?.info.models || []);
    const test = guard(async () => {
      verdict.className = 'muted';
      verdict.textContent = 'Asking…';
      try {
        const r = await api('/api/providers/test', entry()), n = r.info.models?.length || 0;
        offer(r.info.models || []);
        verdict.className = 'ok';
        verdict.textContent = `It answers in ${delay(r.ping_ms)} as ${KIND.find(k => k[0] === r.info.kind)?.[1] || r.info.kind}, with ${n} model${n === 1 ? '' : 's'}.`;
      } catch (err) { verdict.className = 'err'; verdict.textContent = err.message; }
    });
    const save = guard(async ev => {
      ev.preventDefault();
      if (local) await api('/api/upstream', { url: url.value.trim(), key: key.value.trim() });
      else forget((await api('/api/endpoints', entry())).id);
      await again();
    });
    const remove = guard(async () => {
      if (!await sure(`Remove ${e.name}?`, 'Chats that used it stay. Their next message needs another model.', 'Remove')) return;
      await api('/api/endpoints/' + e.id, undefined, 'DELETE');
      await again();
    });

    // what the user knows better than the server, model by model
    const which = el('input', { class: 'mono', placeholder: 'Name of a model' }), about = el('div');
    which.setAttribute('list', 'models-of');
    const describe = () => {
      const id = which.value.trim(), m = models[id] || {};
      if (!id) return about.replaceChildren(...Object.keys(models).length ? [el('div', { class: 'row wrap' }, Object.keys(models).map(k => el('button', { type: 'button', class: 'mono', onclick: () => { which.value = k; describe(); } }, k)))] : []);
      const keep = (k, v) => { const next = { ...models[id], [k]: v }; if (v === undefined) delete next[k]; if (Object.keys(next).length) models[id] = next; else delete models[id]; };
      about.replaceChildren(el('div', { class: 'grid' }, NUMBERS.map(([k, label]) => { const n = number(k, m); if (m[k] === 0) n.value = 0; n.onchange = () => keep(k, n.value === '' ? undefined : Number(n.value)); return el('label', {}, label, n); }), FACTS.map(([k, label]) => { const s = select(YES, m[k]); s.onchange = () => keep(k, yes(s)); return el('label', {}, label, s); })));
    };
    which.onchange = describe;
    describe();
    adapt();
    box.replaceChildren(list, el('h3', {}, e.id ? e.name : 'New provider'), el('form', { onsubmit: save }, preset && el('label', {}, 'Provider', preset), el('div', { class: 'grid' }, el('label', {}, 'Name', name), el('label', {}, 'Address', url), el('label', {}, 'API key', key), !local && el('label', {}, 'Speaks', kind),
      !local && el('label', {}, 'Model to start with', usual), !local && el('label', {}, 'Context window, tokens', ctx), !local && el('label', {}, '$ per 1M tokens read', rateIn), !local && el('label', {}, '$ per 1M tokens written', rateOut), !local && el('label', {}, 'Reads images', vision)), bearerRow, hint,
    el('div', { class: 'row' }, el('button', { type: 'button', onclick: test }, 'Test connection'), verdict),
    !local && el('details', {}, el('summary', {}, 'Single models'), el('p', {}, 'Where the server does not say, or says it wrong.'), el('label', {}, 'Model', which), about),
    el('div', { class: 'row end' }, e.id && !local && el('button', { type: 'button', onclick: remove }, 'Remove'), el('span', { class: 'grow' }), el('button', { type: 'button', onclick: draw }, 'Cancel'), el('button', { class: 'primary' }, 'Save'))));
    (preset || (local ? url : name)).focus();
  }
  draw();
  return [box];
}

// ---- performance ----

function performance() {
  const number = (key, or, min, max, unit = 1) => {
    const input = el('input', { type: 'number', min, max, step: 'any', value: pref(key, or) / unit, onchange: () => {
      const v = Math.min(max, Math.max(min, input.value === '' || isNaN(input.value) ? or / unit : Number(input.value)));
      input.value = v;
      setPref(key, v * unit);
    } });
    return input;
  };
  const level = el('select', { 'aria-label': 'Log', onchange: () => setPref('log_level', level.value) }, ['debug', 'info', 'warn', 'error'].map(l => el('option', { value: l, selected: l === pref('log_level', 'info') }, l)));
  return [set('Ask the server for its state every … seconds', number('poll_ms', 1000, 0.5, 60, 1000), 'Speed while a reply is written does not depend on this: it comes with the reply.'), set('Measure this computer every … seconds', number('sys_ms', 2000, 1, 60, 1000), 'Only while the Monitor panel can be seen.'),
    set('Give up on a silent server after … seconds', number('timeout_s', 300, 10, 3600), 'Reading a long prompt can take minutes on a slow computer.'),
    set('Let the model sleep after … minutes', number('idle_min', 10, 0, 1440), 'It leaves the memory until the next message, which then takes a few seconds longer. 0 keeps it. Only for the server this app starts, from its next start on.'),
    set('Never think longer than … tokens', number('think_cap', 0, 0, 1048576), '0 sets no limit of your own: effort and the free context decide.'), set('Log', level, 'Kept in memory and only saved with the diagnostics file.'), el('p', { class: 'muted' }, 'A minimised or hidden window asks for nothing and stops all animations.')];
}

// ---- data ----

function data() {
  const dir = el('span', { class: 'mono' }, '…');
  api('/api/data').then(d => { dir.textContent = d.dir; }).catch(toast);
  const restore = () => pickFile('.json', async content => {
    let backup;
    try { backup = JSON.parse(content); } catch { throw new Error('This file is not a settings backup'); }
    if (!await sure('Replace the settings?', 'All settings and servers become those of the backup. API keys are not part of it: servers you still have keep theirs.', 'Replace')) return;
    await api('/api/backup', backup);
    await refreshInfo();
    applyLook();
    openSettings('Data');
    toast('Settings restored');
  });
  const reset = (what, title, note) => guard(async () => {
    if (!await sure(title, note, 'Reset')) return;
    const { dir: aside } = await api('/api/data/reset', what);
    if (what.chats) { newSession(); await refreshSessions(); }
    await refreshInfo();
    applyLook();
    toast('The old files are in ' + aside);
  });
  const button = (label, run) => el('button', { type: 'button', onclick: guard(run) }, label);
  return [set('Folder of this app', state.info.desktop ? button('Open', () => api('/api/data/open', {})) : button('Copy the path', () => copy(dir.textContent)), dir),
    set('Settings backup', el('div', { class: 'row' }, button('Save…', async () => download('llamaboard-settings.json', JSON.stringify(await api('/api/backup'), null, 1))), button('Restore…', restore)), 'Settings, prompts and servers, without API keys. Chats are exported one by one from the list.'),
    set('Diagnostics file', button('Save…', async () => download('llamaboard-diagnostics.txt', await (await raw('/api/diagnostics')).text())), 'For a bug report: versions, settings and the log, without chats, keys, names or addresses.'),
    set('Reset the settings', button('Reset…', reset({ settings: true }, 'Reset all settings?', 'Settings, prompts, servers and usage totals start over. The old files are moved to a folder named “removed”.'))),
    set('Remove all chats of this project', button('Remove…', reset({ chats: true }, 'Remove all chats of this project?', 'Chats, their file history and the project notes are moved to a folder named “removed”. The files of the project stay as they are.')))];
}

// ---- about ----

function about() {
  const result = el('p', {}, 'It asks GitHub for the latest release and sends nothing else.');
  const check = guard(async () => {
    const u = await api('/api/update', {});
    result.replaceChildren(...u.newer ? [`${u.latest} is out. `, el('a', { href: u.url, target: '_blank', rel: 'noopener noreferrer' }, 'Open the download page')] : [`This is the latest version (${u.current}).`]);
  });
  return [set('Llamaboard-go', el('span', {}, state.info.version), 'A desktop workbench for local and cloud models.'), set('Project', el('span', { class: 'mono' }, state.info.project)),
    el('div', { class: 'set' }, el('span', {}, 'Look for updates once a day'), flip('Look for updates once a day', 'updates'), result), el('div', { class: 'row end' }, el('button', { type: 'button', onclick: check }, 'Check now'))];
}

// ---- the window ----

const VIEWS = { Appearance: appearance, Servers: servers, Tools: tools, Schedules: schedules, Remote: remote, Performance: performance, Data: data, About: about };
export const PAGES = Object.keys(VIEWS);

// pages is a wide window with its sections listed on the left. The laboratory uses it too.
export function pages(views, name, label) {
  const section = el('section', { tabIndex: -1 }), nav = el('nav', { role: 'tablist', 'aria-label': label, 'aria-orientation': 'vertical' });
  const open = at => {
    for (const b of nav.children) { const is = b.textContent === at; b.setAttribute('aria-selected', String(is)); b.tabIndex = is ? 0 : -1; }
    section.replaceChildren(...views[at]().filter(Boolean));
    section.scrollTop = 0;
  };
  nav.append(...Object.keys(views).map((v, i, all) => el('button', { type: 'button', role: 'tab', onclick: () => open(v), onkeydown: e => {
    const step = { ArrowDown: 1, ArrowRight: 1, ArrowUp: -1, ArrowLeft: -1 }[e.key];
    if (!step) return;
    e.preventDefault();
    const next = nav.children[(i + step + all.length) % all.length];
    next.focus();
    next.click();
  } }, v)));
  open(name);
  wideModal(el('div', { class: 'pages' }, nav, section));
  nav.querySelector('[aria-selected=true]').focus();
}

export function openSettings(name) { pages(VIEWS, name in VIEWS ? name : 'Appearance', 'Settings'); }

export function initSettings() {
  $('modal-close').onclick = () => $('modal').close();
  on('update', u => toast(`Version ${u.latest} is out. Settings, About has the link.`));
}
