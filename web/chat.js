// The conversation: which part of it the page holds, the reply being written, branches and message actions.
import { $, el, text, state, sid, api, raw, toast, guard, modal, sure, on, tell, copy, download, animate } from './core.js';
import { md, codeBlock, plain, splitThink } from './md.js';
import { LiveText } from './stream.js';
import { icon } from './icons.js';
import { shortModel, duration, count, rate, money, tokens, gist } from './stats.js';
import { pref, samplingParams } from './prefs.js';
import { choice, openPop, menuItem, TIERS } from './picker.js';
import { ensureSession, reloadSession, refreshSessions, openSession, exportDialog } from './sessions.js';
import { pinDialog } from './memory.js';
import { openDock } from './layout.js';

const MAX = 120, STEP = 40; // messages in the page at once; the others are built when they are scrolled to
const chat = $('chat'), log = $('log');
const tail = el('div', { id: 'tail' }); // after the messages: the plan, the reply being written or what it waits for
const plan = el('section', { id: 'plan', 'aria-label': 'Plan' });
const waiting = el('div', { class: 'wait' }, el('i', { class: 'pulse' }), el('span'));

let byId = new Map();
let path = [], from = 0, to = 0; // the branch on screen, and the part of it that is in the page
const nodes = new Map(); // message id to its element
let follow = true, lastTop = 0; // whether the view sticks to the end
let live = null; // the reply being written
let joined = false; // it had begun before this page listened
let answered = false; // the current run has stored a message
let failure = ''; // why the last run stopped
let asking = false; // a request is on its way to the app

// ---- which messages are in the page ----

function pathTo(head) {
  const out = [];
  for (let m = byId.get(head); m && out.length <= byId.size; m = byId.get(m.parent)) out.push(m);
  return out.reverse();
}

const stick = () => { chat.scrollTop = chat.scrollHeight; lastTop = chat.scrollTop; };

function put(m, i) {
  const n = msgNode(m, i);
  nodes.set(m.id, n);
  near.observe(n);
  return n;
}

function drop(i) {
  const n = nodes.get(path[i].id);
  if (n) { near.unobserve(n); n.remove(); }
  nodes.delete(path[i].id);
}

// Only messages near the screen have content. Further away an empty box of the same height stands in for each.
const near = new IntersectionObserver(seen => {
  for (const { target: n, isIntersecting, boundingClientRect: r } of seen) if (isIntersecting) fill(n); else if (r.height) hollow(n, r.height);
}, { root: chat, rootMargin: '1500px 0px' });

function fill(n) {
  if (!n.dataset.hollow) return;
  const i = path.findIndex(m => m.id === n.dataset.id);
  if (i < 0) return;
  delete n.dataset.hollow;
  n.replaceChildren(...msgNode(path[i], i).childNodes);
  n.style.height = '';
}

const fillAll = () => { for (const n of nodes.values()) fill(n); };

// hollow leaves alone what the reader has opened, marked or is playing.
function hollow(n, height) {
  const picked = getSelection();
  if (n.dataset.hollow || n === nodes.get(path.at(-1)?.id) || n.contains(document.activeElement) || n.querySelector('details[open],img,audio,[data-code][aria-pressed=true]')
    || pref('reasoning') !== 'open' && n.querySelector('.think>[aria-expanded=true]') || !picked.isCollapsed && picked.containsNode(n, true)) return;
  n.dataset.hollow = '1';
  n.ariaLive = 'off'; // coming back is no news for a screen reader
  n.style.height = height + 'px';
  n.replaceChildren();
}

function draw(start, end) {
  [from, to] = [Math.max(0, start), Math.min(path.length, end)];
  nodes.clear();
  near.disconnect();
  log.replaceChildren(...path.length ? path.slice(from, to).map((m, i) => put(m, from + i)) : [welcome()], tail);
  showTail();
}

export function renderChat() {
  const seen = !follow && [...log.children].find(n => n.dataset.id && n.getBoundingClientRect().bottom > chat.getBoundingClientRect().top);
  const top = seen && seen.getBoundingClientRect().top;
  live = null;
  byId = new Map((state.sess?.msgs || []).map(m => [m.id, m]));
  path = pathTo(state.sess?.head);
  const at = seen ? path.findIndex(m => m.id === seen.dataset.id) : -1;
  if (at < 0) return toLatest(true);
  draw(at - STEP / 2, at + STEP);
  chat.scrollTop += nodes.get(path[at].id).getBoundingClientRect().top - top;
  lastTop = chat.scrollTop;
}

// grow adds messages on one side and takes them away on the other. What is on screen stays where it is.
function grow(up) {
  const keep = nodes.get(path[up ? from : to - 1].id), before = keep.getBoundingClientRect().top;
  chat.style.overflowAnchor = 'none'; // the browser must not correct the position a second time
  if (up) {
    const start = Math.max(0, from - STEP);
    keep.before(...path.slice(start, from).map((m, i) => put(m, start + i)));
    from = start;
    if (!state.running) while (to - from > MAX) drop(--to);
  } else {
    const end = Math.min(path.length, to + STEP);
    tail.before(...path.slice(to, end).map((m, i) => put(m, to + i)));
    to = end;
    while (to - from > MAX) drop(from++);
  }
  showTail();
  chat.scrollTop += keep.getBoundingClientRect().top - before;
  lastTop = chat.scrollTop;
  requestAnimationFrame(() => { chat.style.overflowAnchor = ''; });
}

function onScroll() {
  const top = chat.scrollTop, gap = chat.scrollHeight - top - chat.clientHeight, whole = to === path.length;
  if (gap < 40 && whole) follow = true;
  else if (top < lastTop - 1) follow = false;
  lastTop = top;
  if (top < 800 && from > 0) grow(true);
  else if (gap < 800 && !whole) grow(false);
  offer();
}

// offer shows the way back to the end once the reader has left it.
const offer = () => $('jump').classList.toggle('on', !follow && (to < path.length || chat.scrollHeight - chat.scrollTop - chat.clientHeight > 200));

function toLatest(fresh) {
  follow = true;
  if (fresh === true || to < path.length) draw(path.length - STEP, path.length);
  stick();
  if (from > 0 && chat.scrollTop < 800) grow(true); // short messages do not fill the window
  offer();
}

// jumpTo shows one message, also when it is on another branch.
const jumpTo = guard(async id => {
  let m = byId.get(id);
  if (!m) return;
  if (!path.includes(m)) {
    for (let next = m; next; next = state.sess.msgs.filter(x => x.parent === m.id).at(-1)) m = next;
    await api(`/api/sessions/${sid()}/head`, { id: m.id });
    state.sess.head = m.id;
    path = pathTo(m.id);
  }
  follow = false;
  const at = path.findIndex(x => x.id === id);
  draw(at - STEP / 2, at + STEP);
  const n = nodes.get(id), show = () => n.scrollIntoView({ block: 'center' });
  show();
  requestAnimationFrame(show); // the messages above have their real height now
  n.classList.add('found');
  setTimeout(() => n.classList.remove('found'), 2500);
});

function welcome() {
  const ready = state.info.server?.model || state.tele.online;
  const start = (label, run) => el('button', { type: 'button', onclick: run }, label);
  return el('div', { class: 'empty' }, el('strong', {}, ready ? 'What are we working on?' : 'No model yet'),
    el('p', {}, ready ? 'Type a message, drop a file, or press Ctrl+K.' : 'The app looks for llama-server by itself. Other servers can be added in the settings.'),
    el('div', { class: 'row wrap' }, start('Explain this project', () => tell('input', 'Explain what this project does and how it is laid out.')),
      start('Review my changes', () => tell('slash', 'code-review')), start('Compare two models', () => tell('slash', 'compare'))));
}

// ---- one message ----

function media(a) {
  if (a.type === 'image' && /^image\/[\w.+-]+$/.test(a.mime)) return el('img', { src: `data:${a.mime};base64,${a.data}`, alt: a.name });
  if (a.type === 'audio' && /^audio\/[\w.+-]+$/.test(a.mime)) return el('audio', { controls: true, src: `data:${a.mime};base64,${a.data}` });
  return folded(a.name, () => el('pre', {}, a.data));
}

// folded builds its content when it is opened for the first time.
const folded = (title, build, cls = '') => el('details', { ontoggle: e => { if (e.target.open && e.target.children.length < 2) e.target.append(build()); } }, el('summary', { class: cls }, title));

const html = (cls, code) => el('div', { class: cls, innerHTML: code }); // only for what md() and codeBlock() return: they escape everything
const act = (name, label, run) => el('button', { class: 'ic', type: 'button', title: label, 'aria-label': label, onclick: guard(run) }, icon(name));

// foldThink opens or closes reasoning. What moves because of it slides there.
function foldThink(row, open) {
  const [button, box] = row.children, next = row.nextElementSibling;
  const tops = () => [row, next].map(n => n?.getBoundingClientRect().top || 0);
  const [a, b] = tops();
  button.setAttribute('aria-expanded', String(open));
  box.hidden = !open;
  if (open) row.fill?.();
  if (follow) stick();
  const [c, d] = tops(), near = v => Math.max(-160, Math.min(160, v));
  if (a !== c) animate(log, [{ transform: `translateY(${near(a - c)}px)` }, { transform: 'none' }]);
  if (next && b - d !== a - c) animate(next, [{ transform: `translateY(${near(b - d - a + c)}px)` }, { transform: 'none' }]);
  if (open) animate(box, [{ opacity: 0 }, { opacity: 1 }]);
}

function thinkRow(label, open) {
  const row = el('div', { class: 'think' }, el('button', { type: 'button', 'aria-expanded': String(open), onclick: () => foldThink(row, row.lastChild.hidden) }, label, icon('next')),
    el('div', { hidden: !open }));
  return row;
}

const thought = st => !st?.reason_ms ? 'Thoughts' : `Thought for ${duration(st.reason_ms)}` + (st.reason_n ? ` · ${count(st.reason_n)} tokens` : '');

const thinking = (m, t) => pref('reasoning') === 'hide' ? '' : [m.reasoning, t.think].filter(Boolean).join('\n');

function doneThinking(src, st) {
  const row = thinkRow(el('span', {}, thought(st)), false);
  row.fill = () => { row.lastChild.replaceChildren(html('md', md(src))); row.fill = null; };
  if (pref('reasoning') === 'open') { row.fill(); row.lastChild.hidden = false; row.firstChild.setAttribute('aria-expanded', 'true'); }
  return row;
}

function siblings(m) { return state.sess.msgs.filter(x => x.parent === m.parent && x.role === m.role && !x.auto); }

const setHead = guard(async id => {
  let m = byId.get(id);
  for (let next = m; next; next = state.sess.msgs.filter(x => x.parent === m.id).at(-1)) m = next; // the newest end of that branch
  await api(`/api/sessions/${sid()}/head`, { id: m.id });
  state.sess.head = m.id;
  follow = false;
  renderChat();
  tell('stats');
});

function branches(m) {
  const all = siblings(m), i = all.indexOf(m), n = all.length;
  return n > 1 && el('header', {}, act('prev', 'Previous version', () => setHead(all[(i + n - 1) % n].id)), el('span', {}, `${i + 1} of ${n}`),
    act('next', 'Next version', () => setHead(all[(i + 1) % n].id)));
}

// The line between two models, so the thread shows who built on whose work.
function handover(m, i) {
  if (!m.model) return;
  let j = i - 1;
  while (j >= 0 && !path[j].model) j--;
  return j >= 0 && path[j].model !== m.model && el('p', { class: 'turn' }, `${shortModel(path[j].model)} handed over to ${shortModel(m.model)}`);
}

// held says what really limited the thinking of a reply. Older chats did not record it.
const held = st => !st?.control ? '' : st.think_cap ? `Thinking was capped at ${count(st.think_cap)} tokens` + (st.reason_n ? `, ${count(st.reason_n)} used` : '')
  : { level: 'The server got an effort level, no token cap', prompt: 'Guided by instructions, no cap was sent', default: 'Nothing was sent, the server decided', off: 'Thinking was off' }[st.control] || '';

function badges(m) {
  const st = m.stats, out = [el('span', { title: m.model }, shortModel(m.model) || 'Assistant')];
  if (m.effort) out.push(el('span', { title: held(st) }, TIERS[m.effort] + (m.mode === 'ultracode' ? ' · Ultracode' : '')));
  if (!st?.gen_n) return out;
  const t = tokens(st), by = st.source ? 'Measured here: this server reports no timings. ' : '';
  out.push(el('span', { title: `${by}Peak ${rate(st.peak_tps)} tok/s${st.prompt_tps ? `, prompt ${rate(st.prompt_tps)} tok/s` : ''}` }, `${rate(st.gen_tps)} tok/s`),
    el('span', { title: `Prompt ${t.prompt}${t.cache === null ? '' : `, ${t.cache}% of it from the cache`}. Written ${t.gen}.` }, `${count(t.total)} tokens`),
    el('span', { title: 'Until the first token' }, `first after ${duration(st.ttft_ms)}`), el('span', { title: 'In total' }, duration(st.elapsed_ms)));
  if (st.cost) out.push(el('span', {}, money(st.cost)));
  if (st.finish === 'length') out.push(el('span', { class: 'warn', title: 'The reply reached the token limit. Continue, or raise max_tokens if you have set it.' }, 'cut off at the token limit'));
  return out;
}

function footer(m) {
  const reply = m.role === 'assistant', whole = reply && !m.calls?.length && m.content;
  const more = act('more', 'More', () => openPop(more, 'Message', [
    menuItem('Copy as plain text', () => copy(plain(splitThink(m.content).text))),
    menuItem('Pin to the chat’s memory…', () => pinDialog(getSelection().toString().trim() || plain(splitThink(m.content).text), m.id)),
    reply && menuItem(voice ? 'Stop reading aloud' : 'Read aloud', () => speak(splitThink(m.content).text)),
    reply && menuItem('Save this reply…', () => download(`reply-${m.id}.md`, m.content)),
    menuItem('Export the chat…', () => exportDialog(sid())), el('hr'), menuItem('Delete…', () => deleteMsg(m))], 230));
  more.setAttribute('aria-haspopup', 'menu');
  return el('div', { class: 'foot' }, reply && el('div', { class: 'pills' }, badges(m)), el('div', { class: 'actions' },
    act('copy', 'Copy', () => copy(m.content)),
    !reply ? act('edit', 'Edit and send again', () => tell('edit', m)) : whole && act('edit', 'Edit', () => editReply(m)),
    reply && act('regen', 'Answer again', () => post({ regenerate: true, parent: m.parent })),
    whole && state.info.server?.caps?.continue !== false && act('cont', 'Continue', () => post({ continue: m.id, parent: m.parent })),
    act('fork', 'Copy the chat up to here', () => fork(m)), more));
}

function msgNode(m, i) {
  const node = el('div', { class: 'msg ' + (m.auto ? 'note' : m.role) }, handover(m, i));
  node.dataset.id = m.id;
  if (m.auto) node.append(el('span', { class: 'tag' }, 'Ultracode'), el('span', {}, m.content));
  else if (m.role === 'tool') {
    node.append(folded(`${m.name} · ${m.content.split('\n')[0].slice(0, 90)}`, () => m.diff ? html('md', codeBlock('diff', m.diff)) : el('pre', {}, m.content), m.content.startsWith('error:') ? 'err' : ''), ...(m.attachments || []).map(media));
  } else if (m.role === 'summary') node.append(folded('Earlier messages, summarised', () => html('md', md(m.content))));
  else if (m.role === 'user') node.append(...[branches(m), el('div', { class: 'body' }, html('md', md(m.content)), (m.attachments || []).map(media)), footer(m)].filter(Boolean));
  else {
    const t = splitThink(m.text_calls ? '' : m.content), think = thinking(m, t);
    node.append(...[branches(m), el('div', { class: 'body' }, think && doneThinking(think, m.stats), html('md', md(t.text)), calls(m)), footer(m)].filter(Boolean));
  }
  return node;
}

const calls = m => (m.calls || []).map(c => el('div', { class: 'muted mono ell', title: c.function.arguments.slice(0, 2000) }, `→ ${c.function.name} ${gist(c.function.arguments).slice(0, 160)}`));

// ---- message actions ----

function editReply(m) {
  const box = el('textarea', { rows: 14, value: m.content, 'aria-label': 'Reply text' });
  modal(el('h3', {}, 'Edit reply'), box, el('div', { class: 'row end' }, el('button', { class: 'primary', onclick: guard(async () => {
    await api(`/api/sessions/${sid()}/edit`, { id: m.id, content: box.value });
    $('modal').close();
    await reloadSession();
  }) }, 'Save as a new version')));
}

async function deleteMsg(m) {
  if (!await sure('Delete this message?', 'It and every reply below it leave the conversation. Files stay as they are.', 'Delete')) return;
  await api(`/api/sessions/${sid()}/delete`, { id: m.id });
  await reloadSession();
  await refreshSessions();
}

async function fork(m) {
  const s = await api(`/api/sessions/${sid()}/fork`, { id: m.id });
  await refreshSessions();
  await openSession(s.id);
  toast('This is a copy. The original chat is unchanged.');
}

let voice = null;
async function speak(content) {
  const hush = () => { voice = null; speechSynthesis.cancel(); };
  if (voice) { voice.pause?.(); return hush(); }
  try {
    const res = await raw('/llm/v1/audio/speech', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ input: content.slice(0, 4000), voice: 'alloy' }) });
    const url = URL.createObjectURL(await res.blob());
    voice = new Audio(url);
    voice.onended = () => { URL.revokeObjectURL(url); voice = null; };
    await voice.play();
  } catch { // the server has no speech model, so the system's voice reads
    voice = new SpeechSynthesisUtterance(plain(content).slice(0, 4000));
    voice.onend = () => { voice = null; };
    speechSynthesis.speak(voice);
  }
}

// ---- the reply being written ----

function startLive() {
  const label = el('span', {}, 'Thinking'), row = thinkRow(label, true), answer = el('div', { class: 'md answer' }), thoughts = el('div', { class: 'md' });
  row.hidden = true;
  row.firstChild.prepend(el('i', { class: 'pulse' }));
  row.lastChild.append(thoughts);
  const n = 1 + state.sess.msgs.filter(x => x.parent === (path.at(-1)?.id || '') && x.role === 'assistant').length;
  const head = n > 1 && el('header', {}, el('span', {}, `${n} of ${n}`));
  const node = el('div', { class: 'msg assistant live new' }, head, el('div', { class: 'body' }, joined && el('p', { class: 'muted' }, 'The beginning of this reply shows up when it is finished.'), row, answer));
  live = { node, head, row, label, answer, text: '', reasoning: '', frame: 0, at: 0, done: false, thoughts: new LiveText(thoughts), words: new LiveText(answer), shown: '' };
  row.fill = () => paint(Infinity);
}

export function onDelta(d) {
  if (!live) startLive();
  live.text += d.text;
  live.reasoning += d.reasoning;
  live.frame ||= requestAnimationFrame(paint);
}

// paint writes what has arrived since the last time, at most 30 times a second.
function paint(now) {
  const l = live;
  if (!l) return;
  if (now - l.at < 32) { l.frame = requestAnimationFrame(paint); return; }
  [l.frame, l.at] = [0, now === Infinity ? l.at : now];
  const t = splitThink(l.text), think = thinking(l, t), box = l.row.lastChild;
  if (think) l.row.hidden = false;
  if (t.text && !l.done) { // the answer begins, so its reasoning steps back
    l.done = true;
    l.row.querySelector('.pulse')?.remove();
    if (think && !box.hidden && pref('reasoning') !== 'open') foldThink(l.row, false);
  }
  if (think && !box.hidden) {
    const low = box.scrollHeight - box.scrollTop - box.clientHeight < 40;
    l.thoughts.set(think);
    if (low) box.scrollTop = box.scrollHeight;
  }
  l.words.set(l.shown = t.text);
  if (!l.node.isConnected) showTail();
  if (follow) stick(); else offer();
}

export function onStream(l) {
  if (!live || !l.reason_ms) return;
  const said = (l.thinking ? 'Thinking ' : 'Thought for ') + `${Math.round(l.reason_ms / 1000)}s` + (l.reason_n ? ` · ${count(l.reason_n)} tokens` : '');
  text(live.label, said);
  if (l.thinking && pref('reasoning') === 'hide') phase(said);
}

// finish turns the live reply into a message. The nodes stay, so nothing flashes or jumps.
function finish(l, m, i) {
  cancelAnimationFrame(l.frame);
  const t = splitThink(m.text_calls ? '' : m.content), think = thinking(m, t), body = l.row.parentElement;
  if (think) l.row.replaceWith(doneThinking(think, m.stats)); else l.row.remove();
  if (t.text.startsWith(l.shown)) l.words.set(t.text); else l.answer.innerHTML = md(t.text);
  if (joined) body.firstChild.remove();
  l.answer.classList.remove('answer');
  l.node.className = 'msg assistant';
  l.node.dataset.id = m.id;
  body.append(...calls(m));
  l.head?.remove?.();
  l.node.prepend(...[handover(m, i), branches(m)].filter(Boolean));
  l.node.append(footer(m));
  return l.node;
}

export function onMsg(m) {
  if (byId.has(m.id)) return;
  const last = path.at(-1)?.id || '', whole = to === path.length;
  answered = true;
  state.sess.msgs.push(m);
  state.sess.head = m.id;
  byId.set(m.id, m);
  if (m.parent !== last) { // written on another branch, by another window
    joined = false;
    renderChat();
    return tell('stats');
  }
  if (!path.length) log.replaceChildren(tail);
  path.push(m);
  const mine = m.role === 'assistant' && live;
  if (whole) {
    const n = mine ? finish(live, m, to) : msgNode(m, to);
    if (!mine) n.classList.add('new');
    nodes.set(m.id, n);
    tail.before(n);
    near.observe(n);
    to++;
    if (follow) while (to - from > MAX) drop(from++);
  }
  if (m.role === 'assistant') [live, joined] = [null, false];
  phase(m.role === 'tool' ? 'Reading the result…' : 'Waiting for the first token…');
  showTail(); // the size observer keeps the view at the end
  tell('stats');
}

// ---- the end of the thread ----

function phase(what) { text(waiting.lastChild, what); }

export const onPhase = d => phase(d.text);
export const onProgress = p => { if (p.total) phase(`Reading the prompt… ${Math.round(100 * p.processed / p.total)}%`); };
export const onTool = t => phase(`Running ${t.name}…`);

export const isDone = status => /^(done|completed?|finished|cancell?ed|skipped|x)$/i.test(status || '');
export const todoRow = t => el('li', { class: isDone(t.status) ? 'done' : t.status }, el('span', { class: 'box' }), el('span', { class: 'text' }, t.text));

export function renderPlan() {
  const todos = state.sess?.todos || [], done = todos.filter(t => isDone(t.status)).length;
  plan.replaceChildren(el('div', { class: 'row' }, el('strong', { class: 'grow' }, 'Plan'), el('span', { class: 'muted' }, `${done} of ${todos.length} done`)),
    el('ul', { class: 'list todos' }, todos.map(todoRow)));
  $('todos').replaceChildren(...todos.length ? todos.map(todoRow) : [el('li', { class: 'muted' }, 'No plan yet. Ultracode and plan mode write one.')]);
  showTail();
}

function trouble() {
  const last = path.at(-1);
  return el('div', { class: 'card', role: failure ? 'alert' : 'note' }, el('strong', {}, failure ? 'The reply stopped' : 'No reply yet'),
    el('p', { class: 'muted' }, failure ? failure[0].toUpperCase() + failure.slice(1) : 'The last message was not answered.'),
    el('div', { class: 'row wrap' }, last?.role === 'user' && el('button', { onclick: guard(() => post({ regenerate: true, parent: last.id })) }, 'Try again'),
      failure && el('button', { onclick: () => openDock('wire') }, 'Show the request')));
}

function showTail() {
  let want = [];
  if (to === path.length) {
    if (state.running || asking) want = [state.sess?.todos?.length && (choice().ultra || state.sess.mode === 'plan') && plan, live && (live.shown || !live.row.hidden) ? live.node : waiting].filter(Boolean);
    else if (failure || path.at(-1)?.role === 'user') want = [tail.querySelector('.card') || trouble()];
  }
  if (want.length !== tail.children.length || want.some((n, i) => n !== tail.children[i])) tail.replaceChildren(...want);
}

export function setRunning(is) {
  state.running = is;
  $('stop').hidden = !is;
  $('send').hidden = is;
  chat.ariaBusy = String(is); // a screen reader waits for the whole reply
  tell('status', is);
  showTail();
}

export async function onStatus({ running, error }) {
  if (running) {
    [answered, failure, joined] = [false, '', false];
    $('lanes').replaceChildren();
    phase('Waiting for the first token…');
    return setRunning(true);
  }
  failure = error || '';
  setRunning(false);
  if (error || !answered || live) await reloadSession();
}

export const stopRun = guard(() => api(`/api/sessions/${sid()}/cancel`, {}));

// post starts a run. extra says what is asked: a new message, another answer, or more of the last one.
export async function post(extra) {
  const id = await ensureSession();
  [asking, failure] = [true, ''];
  phase('Waiting for the first token…');
  if ('parent' in extra) { state.sess.head = extra.parent; renderChat(); } else showTail(); // before the first token arrives
  toLatest();
  try {
    await api(`/api/sessions/${id}/send`, { agent: !pref('chat'), params: samplingParams(), system: pref('system', ''), ...extra });
  } catch (e) {
    asking = false;
    if ('parent' in extra) await reloadSession(); else showTail();
    throw e;
  }
  asking = false;
}

// ---- approvals, questions, subagents ----

export function addPrompt(p) {
  if (document.getElementById('p-' + p.id)) return;
  const card = el('div', { class: 'card', id: 'p-' + p.id, role: 'alert' });
  if (p.kind === 'approval') {
    const answer = (allow, always) => guard(() => api('/api/approve', { id: p.id, allow, always }));
    card.append(el('strong', {}, `Allow ${p.tool}?`), p.diff ? html('md', codeBlock('diff', p.diff)) : el('pre', {}, p.args),
      el('div', { class: 'row wrap' }, el('button', { class: 'primary', onclick: answer(true, false) }, 'Allow once'),
        el('button', { onclick: answer(true, true) }, 'Always in this chat'), el('button', { onclick: answer(false, false) }, 'Deny')));
  } else {
    const input = el('input', { class: 'grow', 'aria-label': 'Answer' });
    const answer = value => guard(() => api('/api/answer', { id: p.id, text: value }))();
    card.append(el('strong', {}, p.question || 'The model has a question'),
      el('div', { class: 'row wrap' }, (p.options || []).map(o => el('button', { onclick: () => answer(String(o)) }, String(o)))),
      el('form', { class: 'row', onsubmit: e => { e.preventDefault(); answer(input.value); } }, input, el('button', {}, 'Answer')));
  }
  $('prompts').append(card);
  phase('Waiting for your answer…');
}

export function resolvePrompt(id) { document.getElementById('p-' + id)?.remove(); }

export function onAgent({ id, name, state: st, text: said }) {
  let lane = document.getElementById('a-' + id);
  if (!lane) {
    lane = el('div', { class: 'lane', id: 'a-' + id }, el('div', { class: 'row' }, el('strong', { class: 'grow ell' }, name || 'Subagent'), el('span', { class: 'muted' })), el('p'));
    $('lanes').append(lane);
  }
  const badge = lane.firstChild.lastChild, p = lane.lastChild;
  if (st === 'delta') p.textContent = (p.textContent + said).slice(-220);
  else {
    badge.textContent = st;
    badge.className = st === 'done' ? 'ok' : st === 'error' ? 'err' : 'warn';
    if (st !== 'start') p.textContent = said.slice(0, 220);
  }
}

// ---- setup ----

export function initChat() {
  chat.addEventListener('scroll', onScroll, { passive: true });
  // the wheel is heard before the view moves, so a reader who scrolls up is not pulled back by the next token
  chat.addEventListener('wheel', e => {
    if (e.deltaY < 0 && chat.scrollHeight > chat.clientHeight + 40 && !e.target.closest('.think>div,details>pre')) follow = false;
  }, { passive: true });
  const sizes = new ResizeObserver(() => { if (follow) stick(); }); // after a new message, and when messages get their real height on screen
  sizes.observe(chat);
  sizes.observe(log);
  $('jump').onclick = toLatest;
  addEventListener('keydown', e => { // to search or select all of it
    const key = e.ctrlKey || e.metaKey ? e.key.toLowerCase() : '';
    if (key === 'f' || e.key === 'F3' || key === 'a' && !/^(INPUT|TEXTAREA)$/.test(e.target.tagName)) fillAll();
  });
  document.addEventListener('click', e => {
    const b = e.target.closest?.('[data-copy],[data-code]');
    if (!b) return;
    const code = b.closest('.code');
    if ('copy' in b.dataset) guard(copy)(code.querySelector('code').textContent);
    else b.setAttribute('aria-pressed', String(code.classList.toggle(b.dataset.code)));
  });
  let last = null;
  on('session', () => {
    if (last !== sid()) { // another chat opens at its end
      [last, follow, failure] = [sid(), true, ''];
      $('prompts').replaceChildren();
      $('lanes').replaceChildren();
    }
    joined = state.running;
    renderChat();
    renderPlan();
    setRunning(state.running);
    for (const p of state.sess?.pending || []) addPrompt(p);
  });
  on('jump', jumpTo);
  on('prefs', key => { if (['reasoning', 'nums', 'wrap'].includes(key) && !live) renderChat(); });
  on('server', () => { if (!path.length) draw(0, 0); });
}
