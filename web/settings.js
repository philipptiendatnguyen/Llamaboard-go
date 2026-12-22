// The settings window: appearance, model servers, performance, data, and what this version is.
import { $, el, state, api, raw, toast, guard, sure, wideModal, on, download, pickFile, copy, seg, segBox, toggle } from './core.js';
import { pref, setPref, applyLook } from './prefs.js';
import { delay } from './stats.js';
import { endpoints, look, forget, refreshInfo, pickModel, serverView } from './picker.js';
import { refreshSessions, newSession } from './sessions.js';
import { mcpList } from './commands.js';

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

const KIND = [['', 'Find out'], ['llama.cpp', 'llama.cpp'], ['ollama', 'Ollama'], ['openai', 'OpenAI-compatible']];
const NEW = { name: '', url: '', kind: '', key: '', n_ctx: 0, rate_in: 0, rate_out: 0 };

function servers() {
  const box = el('div');
  const draw = () => box.replaceChildren(...endpoints().map(row), el('div', { class: 'row end' }, ...[['Ollama', 'http://127.0.0.1:11434', 'ollama'], ['LM Studio', 'http://127.0.0.1:1234', 'openai']].filter(([, url]) => !endpoints().some(e => e.url === url))
    .map(([name, url, kind]) => el('button', { type: 'button', onclick: () => form({ ...NEW, name, url, kind }) }, `Add ${name}`)), el('button', { type: 'button', class: 'primary', onclick: () => form(NEW) }, 'Add a server')));
  const again = async () => { await refreshInfo(); if (box.isConnected) draw(); };

  function row(e) {
    const dot = el('i', { class: 'dot busy' }), facts = el('span', { class: 'muted ell grow' }, 'Checking…');
    const say = v => {
      dot.className = 'dot ' + (v.online ? 'on' : 'bad');
      facts.textContent = v.online ? [v.info.kind, delay(v.ping_ms), `${v.info.models?.length || 0} models`].join(' · ') : v.error;
      facts.title = facts.textContent;
    };
    look(e.id).then(say, err => say({ online: false, error: err.message }));
    return el('div', { class: 'server' }, el('div', { class: 'row' }, dot, el('strong', {}, e.name), e.active && el('span', { class: 'tag' }, 'In use'), e.fixed && el('span', { class: 'tag', title: 'Set up in settings.json' }, 'Fixed'), facts,
      !e.active && el('button', { type: 'button', onclick: guard(async () => { await pickModel(e.id, serverView(e.id)?.info.model || ''); draw(); }) }, 'Use'), !e.fixed && el('button', { type: 'button', onclick: () => form(e) }, 'Change')),
    el('p', { class: 'muted mono ell' }, [e.url, e.key && `key ${e.key}`, (e.rate_in || e.rate_out) && `$${e.rate_in || 0} / $${e.rate_out || 0} per 1M`].filter(Boolean).join(' · ')));
  }

  function form(e) {
    const local = e.id === 'local';
    const input = (key, props) => el('input', { value: e[key] || '', ...props });
    const name = input('name', { required: true, maxLength: 60, disabled: local }), url = input('url', { required: true, class: 'mono', placeholder: 'http://127.0.0.1:8080' }), key = input('key', { class: 'mono', autocomplete: 'off', placeholder: e.id ? 'None' : 'sk-… or env:NAME' });
    const kind = el('select', {}, KIND.map(([id, label]) => el('option', { value: id, selected: id === (e.kind || '') }, label)));
    const vision = el('select', {}, [['', 'Not known'], ['true', 'Yes'], ['false', 'No']].map(([id, label]) => el('option', { value: id, selected: id === String(e.vision ?? '') }, label)));
    const ctx = input('n_ctx', { type: 'number', min: 0, placeholder: 'If the server does not say' }), rateIn = input('rate_in', { type: 'number', min: 0, step: 'any', placeholder: '0' }), rateOut = input('rate_out', { type: 'number', min: 0, step: 'any', placeholder: '0' });
    const save = guard(async ev => {
      ev.preventDefault();
      if (local) await api('/api/upstream', { url: url.value.trim(), key: key.value.trim() });
      else {
        const { id } = await api('/api/endpoints', { id: e.id, name: name.value, url: url.value, key: key.value, kind: kind.value, vision: vision.value ? vision.value === 'true' : undefined, n_ctx: Number(ctx.value) || 0, rate_in: Number(rateIn.value) || 0, rate_out: Number(rateOut.value) || 0 });
        forget(id);
      }
      await again();
    });
    const remove = guard(async () => {
      if (!await sure(`Remove ${e.name}?`, 'Chats that used it stay. Their next message needs another model.', 'Remove')) return;
      await api('/api/endpoints/' + e.id, undefined, 'DELETE');
      await again();
    });
    box.replaceChildren(el('h3', {}, e.id ? e.name : 'New server'), el('form', { onsubmit: save }, el('div', { class: 'grid' }, el('label', {}, 'Name', name), el('label', {}, 'Address', url), el('label', { title: 'Write env:NAME to read it from an environment variable' }, 'API key', key), !local && el('label', {}, 'Kind', kind),
      !local && el('label', {}, 'Context window, tokens', ctx), !local && el('label', {}, 'Reads images', vision), !local && el('label', {}, 'Price of 1M tokens read, $', rateIn), !local && el('label', {}, 'Price of 1M tokens written, $', rateOut)),
    el('p', { class: 'muted' }, 'A key is kept on this computer in a file only you can read, or outside the app with env:NAME. It never shows up in logs, exports or requests on display.'),
    el('div', { class: 'row end' }, e.id && !local && el('button', { type: 'button', onclick: remove }, 'Remove'), el('span', { class: 'grow' }), el('button', { type: 'button', onclick: draw }, 'Cancel'), el('button', { class: 'primary' }, 'Save'))));
    (local ? url : name).focus();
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
  const result = el('p', {}, 'It asks GitHub for the latest release and sends nothing else.'), extra = el('div');
  const check = guard(async () => {
    const u = await api('/api/update', {});
    result.replaceChildren(...u.newer ? [`${u.latest} is out. `, el('a', { href: u.url, target: '_blank', rel: 'noopener noreferrer' }, 'Open the download page')] : [`This is the latest version (${u.current}).`]);
  });
  Promise.all([api('/api/remote'), mcpList()]).then(([r, mcp]) => {
    const qr = el('div', { class: 'qr' });
    if (r.qr) qr.innerHTML = r.qr; // drawn by this app's own server
    extra.replaceChildren(el('h3', {}, 'Use it from a phone'), el('p', { class: 'muted' }, r.enabled ? 'Scan the code on a phone in the same network.' : r.hint), r.qr ? qr : '', ...(r.urls || []).map(u => el('p', { class: 'mono' }, u)), el('h3', {}, 'MCP servers'), ...mcp.length ? mcp : [el('p', { class: 'muted' }, 'None are set up in settings.json.')]);
  }).catch(toast);
  return [set('Llamaboard-go', el('span', {}, state.info.version), 'A desktop workbench for llama.cpp, Ollama and OpenAI-compatible servers.'), set('Project', el('span', { class: 'mono' }, state.info.project)),
    el('div', { class: 'set' }, el('span', {}, 'Look for updates once a day'), flip('Look for updates once a day', 'updates'), result), el('div', { class: 'row end' }, el('button', { type: 'button', onclick: check }, 'Check now')), extra];
}

// ---- the window ----

const VIEWS = { Appearance: appearance, Servers: servers, Performance: performance, Data: data, About: about };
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
