// Transcript rendering, streaming, branching, composer, attachments, approvals.
import { $, el, state, api, raw, toast, guard, modal, ensureSession, reloadSession, openSession, refreshSessions } from './app.js';
import { md, splitThink, stableCut } from './md.js';
import { icon } from './icons.js';
import { parseModel, duration, tokens } from './stats.js';
import { slashList, runSlash, engineParams, systemPrompt, download } from './panels.js';

const WINDOW = 200; // older messages load on demand, so the DOM stays small
let shown = WINDOW;
let live = null; // streaming message: {node, text, think, frame}
let attachments = [];
let editing = null; // parent id while editing an earlier message
let history = JSON.parse(localStorage.getItem('history') || '[]');
let hpos = history.length;

const chat = () => $('chat');
const atBottom = () => chat().scrollHeight - chat().scrollTop - chat().clientHeight < 80;
const stick = () => { chat().scrollTop = chat().scrollHeight; };

function pathTo(head) {
  const by = new Map(state.sess.msgs.map(m => [m.id, m]));
  const out = [];
  for (let m = by.get(head); m && out.length <= by.size; m = by.get(m.parent)) out.push(m);
  return out.reverse();
}

export function renderChat() {
  live = null;
  const stickNow = atBottom();
  if (!state.sess) {
    chat().replaceChildren(el('p', { class: 'muted msg' }, 'Type a message to start a session. Ctrl+K commands, Ctrl+B rails, Ctrl+` terminal.'));
    return;
  }
  const path = pathTo(state.sess.head);
  const nodes = path.slice(-shown).map(msgNode);
  if (path.length > shown) nodes.unshift(el('button', { onclick: () => { shown += WINDOW; renderChat(); } }, `Load ${path.length - shown} earlier`));
  chat().replaceChildren(...nodes);
  setRunning(state.running);
  if (stickNow || state.running) stick();
}

function siblings(m) { return state.sess.msgs.filter(x => x.parent === m.parent && x.role === m.role); }

const setHead = guard(async id => {
  await api(`/api/sessions/${state.sess.id}/head`, { id });
  await reloadSession();
});

function body(content, reasoning) {
  const t = splitThink(content);
  const think = [reasoning, t.think].filter(Boolean).join('\n');
  const out = [];
  if (think && $('think').checked) out.push(el('details', {}, el('summary', {}, 'Reasoning'), el('div', { class: 'md', innerHTML: md(think) })));
  out.push(el('div', { class: 'md', innerHTML: md(t.text) })); // md() escapes everything
  return out;
}

function media(a) {
  if (a.type === 'image' && /^image\/[\w.+-]+$/.test(a.mime)) return el('img', { src: `data:${a.mime};base64,${a.data}`, alt: a.name });
  if (a.type === 'audio' && /^audio\/[\w.+-]+$/.test(a.mime)) return el('audio', { controls: true, src: `data:${a.mime};base64,${a.data}` });
  return el('details', {}, el('summary', {}, a.name), el('pre', {}, a.data));
}

const act = (name, label, run) => el('button', { class: 'ic', type: 'button', title: label, 'aria-label': label, onclick: guard(run) }, icon(name));

const after = async () => { await reloadSession(); await refreshSessions(); };

function editReply(m) {
  const text = el('textarea', { rows: 12, value: m.content, 'aria-label': 'Reply text' });
  modal(el('h3', {}, 'Edit reply'), text, el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
    await api(`/api/sessions/${state.sess.id}/edit`, { id: m.id, content: text.value });
    $('modal').close();
    await after();
  }) }, 'Save as new branch')));
}

function deleteMsg(m) {
  modal(el('h3', {}, 'Delete this message?'), el('p', { class: 'muted' }, 'It and every reply below it leave the conversation. Files stay as they are.'),
    el('div', { class: 'row end' }, el('button', { onclick: () => $('modal').close() }, 'Cancel'), el('button', { class: 'err', onclick: guard(async () => {
      await api(`/api/sessions/${state.sess.id}/delete`, { id: m.id });
      $('modal').close();
      await after();
    }) }, 'Delete')));
}

function share(m) {
  const file = async (name, text) => { await download(name, new Blob([text])); $('modal').close(); };
  const session = async format => file(`${state.sess.id}.${format}`, await (await raw(`/api/sessions/${state.sess.id}/export?format=${format}`)).text());
  const row = (label, run) => el('button', { onclick: guard(run) }, label);
  modal(el('h3', {}, 'Export and share'), el('div', { class: 'row wrap' },
    row('Save reply', () => file(`reply-${m.id}.md`, m.content)), row('Save chat as Markdown', () => session('md')),
    row('Save chat as JSON', () => session('json')), row('Read aloud', () => speak(splitThink(m.content).text))));
}

async function fork(m) {
  const s = await api(`/api/sessions/${state.sess.id}/fork`, { id: m.id });
  await refreshSessions();
  await openSession(s.id);
}

function editPrompt(m) {
  editing = m.parent;
  attachments = [...(m.attachments || [])];
  renderAttach();
  loadInput(m.content);
  $('branchnote').textContent = 'Editing: sends a new branch';
}

// The footer always has the same rows, with or without telemetry, so nothing shifts.
function footer(m) {
  const reply = m.role === 'assistant';
  const plain = reply && !m.calls?.length && m.content;
  const actions = el('div', { class: 'actions' },
    act('copy', 'Copy', () => navigator.clipboard?.writeText(m.content)),
    !reply ? act('edit', 'Edit and resend', () => editPrompt(m)) : plain && act('edit', 'Edit', () => editReply(m)),
    reply && act('regen', 'Regenerate', () => post({ regenerate: true, parent: m.parent })),
    plain && act('cont', 'Continue', () => post({ continue: m.id, parent: m.parent })),
    act('fork', 'Fork from here', () => fork(m)),
    reply && act('export', 'Export and share', () => share(m)),
    act('trash', 'Delete', () => deleteMsg(m)));
  if (!reply) return el('div', { class: 'foot' }, actions);
  const pills = el('div', { class: 'pills' }, ...parseModel(m.model).map((t, i) => el('span', { class: 'pill', title: t }, !i && icon('chip'), t)));
  const st = m.stats;
  if (st?.gen_n) {
    const t = tokens(st);
    pills.append(el('span', { class: 'tok' }, el('button', { type: 'button' }, `${t.total} tokens`),
      el('span', { role: 'tooltip' }, `prompt ${t.prompt} · gen ${t.gen} · cache ${t.cache}%`)),
    el('span', { class: 'stat' }, duration(st.elapsed_ms)),
    el('span', { class: 'stat', title: `prompt ${st.prompt_tps.toFixed(1)} tok/s · first token ${duration(st.ttft_ms)}` }, `${st.gen_tps.toFixed(2)} tok/s`));
  }
  return el('div', { class: 'foot' }, pills, actions);
}

function msgNode(m) {
  if (m.role === 'tool') {
    const bad = m.content.startsWith('error:');
    return el('div', { class: 'msg tool' },
      el('details', {}, el('summary', { class: bad ? 'err' : '' }, `${m.name} · ${m.content.split('\n')[0].slice(0, 90)}`),
        el('pre', {}, m.diff || m.content)),
      ...(m.attachments || []).map(media));
  }
  if (m.role === 'summary') return el('div', { class: 'msg summary' }, el('details', {}, el('summary', {}, 'Compacted history'), el('div', { class: 'md', innerHTML: md(m.content) })));
  const sib = siblings(m);
  const i = sib.indexOf(m);
  const head = sib.length > 1 && el('header', {},
    act('prev', 'Previous branch', () => setHead(sib[(i + sib.length - 1) % sib.length].id)),
    el('span', {}, `${i + 1}/${sib.length}`),
    act('next', 'Next branch', () => setHead(sib[(i + 1) % sib.length].id)));
  const calls = (m.calls || []).map(c => el('div', { class: 'muted mono ell' }, `→ ${c.function.name} ${c.function.arguments.slice(0, 160)}`));
  const content = m.role === 'user' ? [el('div', { class: 'md', innerHTML: md(m.content) })] : body(m.text_calls ? '' : m.content, m.reasoning);
  return el('div', { class: 'msg ' + m.role }, head, el('div', { class: 'body' }, ...content, ...(m.attachments || []).map(media), ...calls), footer(m));
}

export function onMsg(m) {
  if (!state.sess || state.sess.msgs.some(x => x.id === m.id)) return;
  const stickNow = atBottom();
  state.sess.msgs.push(m);
  state.sess.head = m.id;
  const node = msgNode(m);
  if (m.role === 'assistant' && live) { live.node.replaceWith(node); live = null; }
  else chat().append(node);
  if (stickNow) stick();
}

export function onDelta({ text, reasoning }) {
  if (!live) {
    const think = el('details', { hidden: true }, el('summary', {}, 'Reasoning'), streamBox());
    const answer = streamBox();
    const node = el('div', { class: 'msg assistant live' }, el('div', { class: 'body' }, think, answer));
    chat().append(node);
    live = { node, think, answer, text: '', reasoning: '', frame: 0 };
  }
  live.text += text;
  live.reasoning += reasoning;
  live.frame ||= requestAnimationFrame(paint); // at most one DOM commit per frame
}

const streamBox = () => el('div', { class: 'md' }, el('div', { class: 'md' }), el('div', { class: 'md' }));

// Finished blocks are parsed once; only the unfinished tail is parsed again.
function renderStream(box, src) {
  const [done, tail] = box.children;
  if (!src.startsWith(box.src || '')) { done.replaceChildren(); box.src = ''; }
  const from = box.src?.length || 0;
  const cut = from + stableCut(src.slice(from));
  if (cut > from) done.insertAdjacentHTML('beforeend', md(src.slice(from, cut))); // md() escapes everything
  box.src = src.slice(0, cut);
  tail.innerHTML = md(src.slice(cut));
}

function paint() {
  if (!live) return;
  live.frame = 0;
  const stickNow = atBottom();
  const t = splitThink(live.text);
  const think = [live.reasoning, t.think].filter(Boolean).join('\n');
  live.think.hidden = !think || !$('think').checked;
  if (!live.think.hidden) renderStream(live.think.lastElementChild, think);
  renderStream(live.answer, t.text);
  if (stickNow) stick();
}

function setRunning(on) {
  state.running = on;
  $('stop').hidden = !on;
  $('send').disabled = on;
}

export function onStatus({ running, error }) {
  setRunning(running);
  if (error) toast(error, true);
  if (running) $('lanes').replaceChildren();
}

export const stopRun = guard(() => api(`/api/sessions/${state.sess.id}/cancel`, {}));

export function addPrompt(p) {
  if (document.getElementById('p-' + p.id)) return;
  const card = el('div', { class: 'card', id: 'p-' + p.id });
  if (p.kind === 'approval') {
    const answer = (allow, always) => guard(() => api('/api/approve', { id: p.id, allow, always }));
    card.append(el('strong', {}, `Allow ${p.tool}?`), el('pre', {}, p.diff || p.args),
      el('div', { class: 'row' }, el('button', { class: 'primary', onclick: answer(true, false) }, 'Allow once'),
        el('button', { onclick: answer(true, true) }, `Always for this session`), el('button', { onclick: answer(false, false) }, 'Deny')));
  } else {
    const input = el('input', { class: 'grow', 'aria-label': 'Answer' });
    const answer = text => guard(() => api('/api/answer', { id: p.id, text }))();
    card.append(el('strong', {}, p.question || 'The agent has a question'),
      el('div', { class: 'row' }, ...(p.options || []).map(o => el('button', { onclick: () => answer(String(o)) }, String(o)))),
      el('form', { class: 'row', onsubmit: e => { e.preventDefault(); answer(input.value); } }, input, el('button', {}, 'Answer')));
  }
  $('prompts').append(card);
}

export function resolvePrompt(id) { document.getElementById('p-' + id)?.remove(); }

export function onAgent({ id, name, state: st, text }) {
  let lane = document.getElementById('a-' + id);
  if (!lane) {
    lane = el('div', { class: 'lane', id: 'a-' + id }, el('div', { class: 'row' }, el('strong', { class: 'grow ell' }, name || 'subagent'), el('span', { class: 'muted' })), el('p'));
    $('lanes').append(lane);
  }
  const badge = lane.firstChild.lastChild;
  const p = lane.lastChild;
  if (st === 'delta') p.textContent = (p.textContent + text).slice(-220);
  else {
    badge.textContent = st;
    badge.className = st === 'done' ? 'ok' : st === 'error' ? 'err' : 'warn';
    if (st !== 'start') p.textContent = text.slice(0, 220);
  }
}

export function loadInput(text) {
  $('input').value = text;
  $('input').focus();
  autosize();
  suggest();
}

function autosize() {
  const i = $('input');
  i.style.height = 'auto';
  i.style.height = Math.min(i.scrollHeight + 2, innerHeight * 0.4) + 'px';
  if (!$('preview').hidden) $('preview').innerHTML = md(i.value);
}

let pick = 0;
function suggest() {
  const m = $('input').value.match(/^\/([\w-]*)$/);
  const found = m ? slashList().filter(c => c.name.startsWith(m[1])) : [];
  $('menu').hidden = !found.length;
  pick = Math.min(pick, Math.max(0, found.length - 1));
  $('menu').replaceChildren(...found.map((c, i) => el('button', { type: 'button', class: i === pick ? 'on' : '', onclick: () => choose(c.name) },
    el('span', { class: 'mono' }, '/' + c.name), el('span', { class: 'muted' }, c.help))));
}

function choose(name) {
  $('menu').hidden = true;
  loadInput('');
  runSlash(name, '');
}

async function post(extra) {
  const id = await ensureSession();
  const replacing = extra.regenerate || extra.continue;
  if (replacing) { state.sess.head = extra.parent; renderChat(); } // before the first token arrives
  try {
    await api(`/api/sessions/${id}/send`, { agent: $('agent').checked, params: engineParams(), system: systemPrompt(), ...extra });
  } catch (e) {
    if (replacing) await reloadSession();
    throw e;
  }
}

export const send = guard(async (content, extra = {}) => {
  await post({ content, ...extra });
});

const submit = guard(async () => {
  if (state.running) return;
  const text = $('input').value.trim();
  if (!text && !attachments.length) return;
  const slash = text.match(/^\/([\w-]+)\s*([\s\S]*)$/);
  if (slash && slashList().some(c => c.name === slash[1])) {
    loadInput('');
    return runSlash(slash[1], slash[2]);
  }
  const extra = { content: text, attachments };
  if (editing !== null) { extra.parent = editing; state.sess.head = editing; renderChat(); }
  await post(extra);
  history = [...history.filter(h => h !== text), text].slice(-100);
  hpos = history.length;
  localStorage.setItem('history', JSON.stringify(history));
  attachments = [];
  editing = null;
  $('branchnote').textContent = '';
  renderAttach();
  loadInput('');
  stick();
});

function renderAttach() {
  $('attach').replaceChildren(...attachments.map((a, i) => el('button', { type: 'button', title: 'Remove', onclick: () => { attachments.splice(i, 1); renderAttach(); } }, `${a.name} ×`)));
}

const toBase64 = file => new Promise((ok, no) => {
  const r = new FileReader();
  r.onload = () => ok(r.result.slice(r.result.indexOf(',') + 1));
  r.onerror = () => no(r.error);
  r.readAsDataURL(file);
});

const addFiles = guard(async files => {
  for (const f of files) {
    if (f.size > 8 << 20) { toast(f.name + ' is over 8 MB'); continue; }
    const kind = f.type.startsWith('image/') ? 'image' : f.type.startsWith('audio/') ? 'audio' : 'text';
    if (kind === 'image' && state.info.server && !state.info.server.vision) toast('The loaded model reports no vision support');
    if (kind === 'audio' && state.info.server && !state.info.server.audio) toast('The loaded model reports no audio support');
    attachments.push({ type: kind, name: f.name, mime: f.type, data: kind === 'text' ? await f.text() : await toBase64(f) });
  }
  renderAttach();
});

let audio = null;
async function speak(text) {
  if (audio) { audio.pause(); audio = null; speechSynthesis.cancel(); return; }
  try {
    const res = await raw('/llm/v1/audio/speech', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ input: text.slice(0, 4000), voice: 'alloy' }) });
    const url = URL.createObjectURL(await res.blob());
    audio = new Audio(url);
    audio.onended = () => { URL.revokeObjectURL(url); audio = null; };
    await audio.play();
  } catch {
    audio = null; // server has no TTS model: use the browser voice
    speechSynthesis.cancel();
    speechSynthesis.speak(new SpeechSynthesisUtterance(text.slice(0, 4000)));
  }
}

export function initChat() {
  $('composer').onsubmit = e => { e.preventDefault(); submit(); };
  $('stop').onclick = stopRun;
  $('think').onchange = renderChat;
  $('input').oninput = () => { autosize(); suggest(); };
  $('input').onkeydown = e => {
    const menu = !$('menu').hidden;
    const i = $('input');
    if (menu && (e.key === 'ArrowDown' || e.key === 'ArrowUp')) {
      e.preventDefault();
      const n = $('menu').children.length;
      pick = (pick + (e.key === 'ArrowDown' ? 1 : n - 1)) % n;
      suggest();
      $('menu').children[pick]?.scrollIntoView({ block: 'nearest' });
    } else if (menu && (e.key === 'Tab' || e.key === 'Enter')) {
      e.preventDefault();
      choose($('menu').children[pick].firstChild.textContent.slice(1));
    } else if (menu && e.key === 'Escape') {
      e.stopPropagation();
      $('menu').hidden = true;
    } else if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && !matchMedia('(pointer:coarse)').matches) {
      e.preventDefault();
      submit();
    } else if (e.key === 'ArrowUp' && i.selectionStart === 0 && hpos > 0) {
      e.preventDefault();
      loadInput(history[--hpos]);
      i.setSelectionRange(0, 0);
    } else if (e.key === 'ArrowDown' && i.selectionStart === i.value.length && hpos < history.length) {
      e.preventDefault();
      loadInput(history[++hpos] || '');
    }
  };
  $('tg-preview').onclick = () => { $('preview').hidden = !$('preview').hidden; autosize(); };
  $('file').onchange = e => { addFiles([...e.target.files]); e.target.value = ''; };
  addEventListener('dragover', e => e.preventDefault());
  addEventListener('drop', e => { e.preventDefault(); addFiles([...e.dataTransfer.files]); });
  $('input').onpaste = e => { if (e.clipboardData.files.length) { e.preventDefault(); addFiles([...e.clipboardData.files]); } };
  document.addEventListener('click', e => {
    if (e.target.matches('[data-copy]')) navigator.clipboard?.writeText(e.target.nextElementSibling.textContent);
  });
}
