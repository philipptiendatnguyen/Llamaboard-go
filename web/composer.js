// The message box: text, attachments, commands, history and the token estimate.
import { $, el, text, state, sid, api, toast, guard, on, tell, later, seg } from './core.js';
import { md } from './md.js';
import { icon } from './icons.js';
import { count, bytes } from './stats.js';
import { pref, setPref } from './prefs.js';
import { choice, setChoice, contextMax, sees, openPop, menuItem } from './picker.js';
import { post, stopRun } from './chat.js';
import { slashList, runSlash } from './commands.js';
import { initVoice } from './voice.js';

const input = $('input');
let files = []; // {type, name, mime, data} and what the box shows about them: n, exact, cut
let editing = null; // the parent a changed message goes under
let typed = { n: 0, exact: true }; // tokens of the text in the box
let sending = false;

export function loadInput(value = input.value) {
  input.value = value;
  input.focus();
  changed();
}

const growsAlone = CSS.supports('field-sizing', 'content');
function changed() {
  if (!growsAlone) {
    input.style.height = 'auto';
    input.style.height = Math.min(input.scrollHeight + 2, innerHeight * 0.4) + 'px';
  }
  if (!$('preview').hidden) $('preview').innerHTML = md(input.value);
  suggest();
  measure();
  showQueue();
}

// ---- token estimate ----

async function tokensOf(value) {
  if (!value.trim()) return { n: 0, exact: true };
  try { return await api('/api/count', { s: sid(), text: value }); } catch { return { n: Math.ceil(value.length / 3.4), exact: false }; }
}

const measure = later(async () => {
  const value = input.value, found = await tokensOf(value);
  if (input.value === value) { typed = found; showEstimate(); } // else another count is on its way
}, 400);

// draft is what would be sent now. Pictures and sound only count, so their data stays here.
export const draft = () => ({ content: input.value.trim(), attachments: files.map(f => ({ type: f.type, name: f.name, mime: f.mime, data: f.type === 'text' ? f.data : '' })) });

function showEstimate() {
  const n = files.reduce((sum, f) => sum + (f.n || 0), typed.n), exact = typed.exact && files.every(f => f.exact), max = contextMax();
  tell('typed');
  text($('est'), n ? `${exact ? '' : '~'}${count(n)} token${n === 1 ? '' : 's'}` : '');
  $('est').className = max && n > max ? 'err' : 'muted';
  $('est').title = max && n > max ? `More than the model can read at once (${count(max)})` : exact ? 'Counted by the server' : 'Estimated';
}

// ---- attachments ----

const toBase64 = file => new Promise((ok, no) => {
  const r = new FileReader();
  r.onload = () => ok(r.result.slice(r.result.indexOf(',') + 1));
  r.onerror = () => no(r.error);
  r.readAsDataURL(file);
});

// readText refuses binary files and cuts text that would fill more than half of the model's window.
async function readText(f) {
  let data = await f.text();
  if (data.slice(0, 8000).includes('\0')) throw new Error('it is not a text file');
  const room = Math.floor((contextMax() || 32768) * 1.6), cut = data.length > room; // half the window at a bit over three characters a token
  if (cut) data = data.slice(0, data.lastIndexOf('\n', room) + 1 || room) + `\n[The file goes on. This is the first ${bytes(room)} of ${bytes(data.length)}.]`;
  return { data, cut, ...await tokensOf(data) };
}

const addFiles = guard(async list => {
  for (const f of list) {
    const type = /^image\/(?!svg)/.test(f.type) ? 'image' : f.type.startsWith('audio/') ? 'audio' : 'text';
    try {
      if (f.size > 8 << 20) throw new Error('it is larger than 8 MB');
      if (type === 'image' && sees() === false) throw new Error('this model cannot see images');
      if (type === 'audio' && state.info.server?.audio === false) throw new Error('this model cannot hear audio');
      files.push({ type, name: f.name, mime: f.type, ...type === 'text' ? await readText(f) : { data: await toBase64(f) } });
    } catch (e) {
      toast(`${f.name} was not attached: ${e.message}`, true);
    }
  }
  showFiles();
});

function showFiles() {
  $('attach').replaceChildren(...files.map((f, i) => el('button', { type: 'button', title: 'Remove', onclick: () => { files.splice(i, 1); showFiles(); input.focus(); } },
    el('span', { class: 'ell' }, f.name), f.n > 0 && el('span', { class: f.cut ? 'warn' : 'muted' }, `${f.exact ? '' : '~'}${count(f.n)} tokens${f.cut ? ', shortened' : ''}`), icon('close'))));
  showEstimate();
}

// ---- commands ----

let pick = 0, offered = [];
function suggest() {
  const m = input.value.match(/^\/([\w:-]*)$/), at = mention();
  if (at) return offerFiles(at[2]);
  offer(m ? slashList().filter(c => c.name.startsWith(m[1])).map(c => ({ label: '/' + c.name, note: c.help, run: () => choose(c) })) : []);
}

function offer(items) {
  offered = items;
  $('menu').hidden = !items.length;
  if (!items.length) return input.removeAttribute('aria-activedescendant');
  pick = Math.min(pick, items.length - 1);
  $('menu').replaceChildren(...items.map((c, i) => el('button', { type: 'button', id: 'cmd-' + i, role: 'option', tabIndex: -1, 'aria-selected': String(i === pick), class: i === pick ? 'on' : '',
    onclick: c.run }, el('span', { class: 'mono' }, c.label), el('span', { class: 'muted ell' }, c.note || ''))));
  input.setAttribute('aria-activedescendant', 'cmd-' + pick);
  $('menu').children[pick].scrollIntoView({ block: 'nearest' });
}

function choose(c) {
  if (c.skill) return loadInput(`/${c.name} `); // what it is about can be added
  loadInput('');
  runSlash(c.name, '');
}

// ---- files named with @ ----

const mention = () => input.value.slice(0, input.selectionEnd).match(/(^|\s)@([^\s@]*)$/);

const offerFiles = later(async q => {
  let found = [];
  try { found = await api('/api/files?' + new URLSearchParams({ s: sid(), q })); } catch { /* nothing is offered then */ }
  if (mention()?.[2] !== q) return; // typed on meanwhile
  offer(found.map(path => ({ label: path, run: guard(() => name(path)) })));
}, 120);

// name puts a file into the message: its path for a model with tools, which reads it itself, or else its text.
async function name(path) {
  const end = input.selectionEnd, start = end - mention()[2].length - 1, chat = pref('chat');
  if (chat) await addFiles([new File([(await api('/api/file?' + new URLSearchParams({ s: sid(), path }))).text], path, { type: 'text/plain' })]);
  const put = chat ? '' : `\`${path}\` `, value = input.value;
  loadInput(value.slice(0, start) + put + value.slice(end));
  input.setSelectionRange(start + put.length, start + put.length);
}

// ---- messages handed over while the model works ----

let queue = [];
function showQueue() {
  $('queue').hidden = !state.running || !input.value.trim();
  $('queued').replaceChildren(...queue.map(t => el('div', { class: 'row muted' }, el('span', { class: 'tag' }, 'Queued'), el('span', { class: 'ell' }, t))));
}

const enqueue = guard(async () => {
  const words = input.value.trim();
  if (!state.running) return submit();
  if (!words) return;
  if (files.length) return toast('Files can be sent once the reply is finished');
  await api('/api/steer', { s: sid(), text: words });
  queue.push(words);
  loadInput('');
});

// ---- sending ----

const submit = guard(async () => {
  const content = input.value.trim();
  if (sending || !content && !files.length) return;
  const slash = content.match(/^\/([\w-]+)\s*([\s\S]*)$/);
  const command = slash && slashList().find(c => c.name === slash[1]);
  if (command && !command.skill) {
    loadInput('');
    return runSlash(slash[1], slash[2]);
  }
  if (state.running) return toast('Ctrl+Enter hands it over while the model works, Esc stops the reply');
  if (command && pref('chat')) await setMode(mode || 'ask'); // it needs tools
  sending = true;
  try {
    await post({ content, attachments: files.map(({ type, name, mime, data }) => ({ type, name, mime, data })), ...editing === null ? {} : { parent: editing } });
  } finally {
    sending = false;
  }
  if (content && content.length <= 4000) setPref('history', [...pref('history', []).filter(h => h !== content), content].slice(-100));
  reset();
});

function reset() {
  [files, editing, at] = [[], null, null];
  text($('branchnote'), '');
  showFiles();
  loadInput('');
}

function edit(m) {
  editing = m.parent;
  files = (m.attachments || []).map(a => ({ ...a }));
  text($('branchnote'), 'Editing. It is sent as a new version, Esc cancels.');
  showFiles();
  loadInput(m.content);
}

// ---- history ----

let at = null; // position in the history, null for the message being written
function older(step) {
  const all = pref('history', []), next = (at ?? all.length) + step;
  if (next < 0 || next > all.length) return false;
  at = next;
  loadInput(all[at] || '');
  if (step < 0) input.setSelectionRange(0, 0);
  return true;
}

// ---- what the model may do ----

let mode = '';
const SIDES = [['chat', 'Chat', 'Talk only. The model gets no tools'], ['code', 'Code', 'The model reads and changes the project, within the mode below the message']];
function showMode() {
  if (state.sess) mode = state.sess.mode;
  const code = mode || state.info.mode || 'ask';
  $('mode').value = pref('chat') ? 'chat' : code;
  seg($('kind'), SIDES, pref('chat') ? 'chat' : 'code', side => setMode(side === 'chat' ? 'chat' : code));
  tell('mode');
}

export const setMode = guard(async next => {
  setPref('chat', next === 'chat' || null);
  if (next === 'chat') return choice().ultra && setChoice({ ultra: false }); // it cannot work without tools
  mode = next;
  if (state.sess) {
    await api('/api/sessions/' + sid(), { mode }, 'PATCH');
    state.sess.mode = mode;
  }
  showMode();
});

function keys(e) {
  const menu = !$('menu').hidden, step = { ArrowDown: 1, ArrowUp: -1 }[e.key];
  if (e.isComposing) return;
  if (menu && step) {
    pick = (pick + step + offered.length) % offered.length;
    offer(offered);
  } else if (menu && (e.key === 'Tab' || e.key === 'Enter') && !e.ctrlKey && !e.metaKey) offered[pick].run();
  else if (menu && e.key === 'Escape') $('menu').hidden = true;
  else if (editing !== null && e.key === 'Escape') reset();
  else if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) enqueue();
  else if (e.key === 'Enter' && !e.shiftKey && !matchMedia('(pointer:coarse)').matches) submit();
  else if (e.key === 'ArrowUp' && !e.shiftKey && input.selectionEnd === 0 && older(-1)) { /* done */ }
  else if (e.key === 'ArrowDown' && !e.shiftKey && input.selectionStart === input.value.length && at !== null && older(1)) { /* done */ }
  else return;
  e.preventDefault();
  e.stopPropagation();
}

export function initComposer() {
  $('composer').onsubmit = e => { e.preventDefault(); submit(); };
  $('stop').onclick = stopRun;
  input.oninput = () => { pick = 0; changed(); };
  input.onkeydown = keys;
  input.onpaste = e => { if (e.clipboardData.files.length) { e.preventDefault(); addFiles([...e.clipboardData.files]); } };
  $('tg-preview').onclick = () => {
    $('preview').hidden = !$('preview').hidden;
    $('tg-preview').setAttribute('aria-pressed', String(!$('preview').hidden));
    changed();
  };
  $('btn-attach').onclick = () => openPop($('btn-attach'), 'Add to the message', [menuItem('Attach files…', () => $('file').click()), menuItem('Mention a file of the project', () => loadInput(input.value.replace(/(\S)$/, '$1 ') + '@'))], 240);
  $('queue').onclick = enqueue;
  initVoice(words => loadInput(input.value.replace(/(\S)$/, '$1 ') + words));
  $('file').onchange = e => { addFiles([...e.target.files]); e.target.value = ''; };
  $('mode').onchange = () => setMode($('mode').value);
  let over = 0;
  const hide = () => { $('drop').hidden = true; };
  addEventListener('dragover', e => {
    e.preventDefault(); // or the page would open the file
    $('drop').hidden = !e.dataTransfer.types.includes('Files');
    clearTimeout(over);
    over = setTimeout(hide, 600);
  });
  addEventListener('drop', e => { e.preventDefault(); hide(); addFiles([...e.dataTransfer.files]); });
  let chat = '';
  on('session', () => {
    if (chat !== sid()) {
      if (editing !== null) reset(); // it belonged to the other chat
      queue = [];
    }
    chat = sid();
    showMode();
    showQueue();
  });
  on('status', is => { if (!is) queue = []; showQueue(); });
  on('msg', m => { if (m.role === 'user' && queue.includes(m.content)) { queue.splice(queue.indexOf(m.content), 1); showQueue(); } });
  on('prefs', key => { if (key === 'chat') showMode(); });
  on('server', showMode);
  on('input', loadInput);
  on('edit', edit);
}
