// The page for a phone: watch the sessions, steer one, stop it and answer its questions.
import { $, el } from './core.js'; // takes the token out of the address as well
import { md, splitThink } from './md.js';

const LAST = 40; // messages of a session that are shown
let open = null, sessions = [], busy = {}, rights = {}, live = null, words = '', paint = 0;

async function call(path, body) {
  const res = await fetch(path, { method: body ? 'POST' : 'GET', body: body && JSON.stringify(body), headers: { Authorization: 'Bearer ' + (localStorage.getItem('token') || '') } });
  if (res.status === 401) throw new Error('This phone is not paired any more. Scan the code in the app again.');
  if (!res.ok) throw new Error((await res.json().catch(() => ({}))).error || res.statusText);
  return res;
}
const get = async (path, body) => (await call(path, body)).json();
const say = (text, bad) => { $('state').textContent = text; $('state').className = bad ? 'err' : ''; };
const safely = fn => async (...a) => { try { await fn(...a); } catch (e) { say(e.message, true); } };

function title() {
  const running = open && busy[open.id];
  $('title').textContent = open ? open.title : 'Sessions';
  $('back').hidden = $('say').hidden = !open;
  $('stop').hidden = !running;
}

async function list() {
  [sessions, busy, rights] = await Promise.all([get('/api/sessions'), get('/api/running'), get('/api/remote')]);
  if (open) return title();
  title();
  const sorted = sessions.toSorted((a, b) => (b.id in busy) - (a.id in busy) || b.updated - a.updated);
  $('main').replaceChildren(...sorted.map(s => el('button', { class: 'item', type: 'button', onclick: safely(() => show(s.id)) },
    busy[s.id] && el('span', { class: 'dot' + (busy[s.id].pending ? ' wait' : ''), role: 'img', 'aria-label': busy[s.id].pending ? 'needs you' : 'running' }), el('span', {}, s.title),
    el('small', {}, busy[s.id]?.pending ? 'needs you' : busy[s.id] ? 'running' : new Date(1000 * s.updated).toLocaleDateString()))));
  if (!sessions.length) $('main').append(el('p', { class: 'muted' }, 'No sessions in this project yet.'));
}

function bubble(m) {
  if (m.role === 'tool' || m.role === 'summary') return null;
  const text = m.role === 'assistant' ? splitThink(m.content).text : m.content;
  const tools = (m.calls || []).map(c => c.function.name).join(', ');
  if (m.auto || !text && !tools) return null;
  const node = el('div', { class: 'msg ' + m.role });
  if (text && m.role === 'user') node.append(text);
  else if (text) node.innerHTML = md(text); // escapes everything before it adds markup
  if (tools) node.append(el('p', { class: 'muted' }, 'Used ' + tools));
  return node;
}

async function show(id) {
  const s = await get('/api/sessions/' + id);
  open = s;
  const path = [], byID = new Map(s.msgs.map(m => [m.id, m]));
  for (let m = byID.get(s.head); m; m = byID.get(m.parent)) path.unshift(m);
  live = null; words = '';
  $('main').replaceChildren(...path.slice(-LAST).map(bubble).filter(Boolean));
  $('asks').replaceChildren(...(s.pending || []).map(ask));
  busy = await get('/api/running');
  title();
  $('main').scrollTop = $('main').scrollHeight;
}

function ask(q) {
  const node = el('div', { class: 'ask' });
  node.dataset.id = q.id;
  const reply = (path, body) => safely(async () => { await call(path, { id: q.id, ...body }); node.remove(); });
  if (q.kind === 'ask') {
    const input = el('textarea', { rows: 1, 'aria-label': 'Answer' });
    node.append(el('p', {}, q.question), el('div', { class: 'row' }, (q.options || []).map(o => el('button', { type: 'button', onclick: reply('/api/answer', { text: o }) }, o))),
      el('div', { class: 'row' }, input, el('button', { class: 'primary', type: 'button', onclick: () => reply('/api/answer', { text: input.value })() }, 'Answer')));
    return node;
  }
  node.append(el('p', {}, (q.agent ? q.agent + ' wants to use ' : 'Allow ') + q.tool + (q.agent ? '' : '?')));
  if (q.why) node.append(el('p', { class: 'muted' }, q.why));
  node.append(el('pre', {}, q.diff || q.args || ''));
  node.append(rights.approve ? el('div', { class: 'row' }, el('button', { type: 'button', onclick: reply('/api/approve', { allow: false }) }, 'Deny'),
    el('button', { class: 'primary', type: 'button', onclick: reply('/api/approve', { allow: true }) }, 'Allow once')) : el('p', { class: 'muted' }, 'Approving from the phone is switched off in the app.'));
  return node;
}

function onEvent({ s, type, data }) {
  if (type === 'status') {
    if (data.running) busy[s] = { pending: 0 }; else delete busy[s];
    if (open?.id === s && data.error) say(data.error, true);
  }
  if (!open || type === 'title') {
    if (['status', 'approval', 'ask', 'resolved', 'title'].includes(type)) list().catch(() => {});
    return;
  }
  if (s !== open.id) return;
  const main = $('main'), low = main.scrollHeight - main.scrollTop - main.clientHeight < 80;
  if (type === 'delta' && data.text) {
    words += data.text;
    if (!paint) paint = setTimeout(() => {
      paint = 0;
      if (!words) return;
      if (!live) main.append(live = el('div', { class: 'msg assistant' }));
      live.textContent = splitThink(words).text;
      if (low) main.scrollTop = main.scrollHeight;
    }, 120);
    return;
  }
  if (type === 'msg') {
    if (data.role === 'assistant') { live?.remove(); live = null; words = ''; }
    const node = bubble(data);
    if (node) main.append(node);
    while (main.children.length > 2 * LAST) main.firstChild.remove();
  } else if (type === 'approval' || type === 'ask') $('asks').append(ask(data));
  else if (type === 'resolved') $('asks').querySelector(`[data-id="${CSS.escape(data.id)}"]`)?.remove();
  else if (type === 'status') title();
  if (low) main.scrollTop = main.scrollHeight;
}

async function listen() {
  for (let wait = 500; ; wait = Math.min(2 * wait, 15000)) {
    try {
      const reader = (await call('/api/events')).body.pipeThrough(new TextDecoderStream()).getReader();
      say('');
      wait = 500;
      await (open ? show(open.id) : list());
      for (let rest = ''; ;) {
        const { value, done } = await reader.read();
        if (done) break;
        const blocks = (rest + value).split('\n\n');
        rest = blocks.pop();
        for (const b of blocks) if (b.startsWith('data: ')) onEvent(JSON.parse(b.slice(6)));
      }
      say('Connecting again…');
    } catch (e) { say(e instanceof TypeError ? 'The computer does not answer. Trying again…' : e.message, true); }
    await new Promise(done => setTimeout(done, wait));
  }
}

$('back').onclick = safely(async () => { open = null; $('asks').replaceChildren(); await list(); });
$('stop').onclick = safely(() => call(`/api/sessions/${open.id}/cancel`, {}));
$('say').onsubmit = safely(async e => {
  e.preventDefault();
  const text = $('text').value.trim();
  if (!text) return;
  await call('/api/steer', { s: open.id, text });
  $('text').value = '';
});
listen();
