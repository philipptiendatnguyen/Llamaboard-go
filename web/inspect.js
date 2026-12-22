// The Requests panel: the last calls to model servers as they crossed the wire. Keys never reach this page.
import { $, el, state, api, guard, on, copy, pairs } from './core.js';
import { duration, bytes } from './stats.js';
import { shown } from './layout.js';

let open = 0, timer = 0, drawn = '';

const status = x => x.error ? 'err' : x.done ? 'ok' : 'warn';
const label = x => x.error ? (x.status || 'failed') : x.done ? x.status : 'running';

// load reads the list. While a request runs it comes back every second, and only if the panel can be seen.
const load = guard(async () => {
  clearTimeout(timer);
  if (!shown('wire') || state.asleep) return;
  const list = (await api('/api/inspect')).reverse();
  if (!list.some(x => x.id === open)) open = list[0]?.id || 0;
  $('wire-list').replaceChildren(...list.length ? list.map(x => el('li', { class: x.id === open ? 'on' : '', tabIndex: 0, onclick: () => { open = x.id; drawn = ''; load(); }, onkeydown: e => { if (e.key === 'Enter') e.target.click(); } },
    el('div', { class: 'row' }, el('span', { class: status(x) }, label(x)), el('span', { class: 'grow ell', title: x.model }, x.model || x.endpoint), el('span', { class: 'muted' }, duration(x.ms))),
    el('div', { class: 'muted ell' }, `${new Date(x.ts * 1000).toLocaleTimeString()} · ${x.endpoint}`))) : [el('li', { class: 'muted' }, 'No requests yet')]);
  const now = list.find(x => x.id === open), key = now ? [now.id, now.chunks, now.done, now.error].join() : '';
  if (key !== drawn) { drawn = key; await detail(); }
  if (list.some(x => !x.done)) timer = setTimeout(load, 1000);
});

async function detail() {
  if (!open) return $('wire-body').replaceChildren(el('p', { class: 'muted' }, 'Send a message to see the request, the answer’s headers and every raw chunk.'));
  const x = await api('/api/inspect/' + open), box = $('wire-body'), at = box.scrollTop;
  const part = (title, content, isOpen) => content && el('details', { open: isOpen }, el('summary', {}, title), el('pre', {}, content));
  const kept = [...box.querySelectorAll('details')].map(d => d.open);
  box.replaceChildren(...[el('div', { class: 'row wrap' }, el('strong', { class: 'grow ell mono', title: x.url }, 'POST ' + x.url), el('button', { onclick: guard(() => copy(x.curl)) }, 'Copy as curl'), el('button', { onclick: guard(() => copy(x.request)) }, 'Copy request'),
    el('button', { onclick: guard(() => copy(x.raw)) }, 'Copy answer')),
  x.error && el('p', { class: 'err' }, x.error),
  pairs([['Status', x.status ? String(x.status) : 'no answer'], ['Attempts', String(x.attempts)], ['Time', duration(x.ms)], ['Chunks', `${x.chunks}, ${bytes(x.bytes)}`]]),
  part('Request', x.request, true), part('Answer headers', Object.entries(x.headers || {}).sort().map(([k, v]) => `${k}: ${v}`).join('\n'), false), part('Raw chunks', x.raw, true)].filter(Boolean));
  if (kept.length) box.querySelectorAll('details').forEach((d, i) => { if (kept[i] !== undefined) d.open = kept[i]; });
  box.scrollTop = at;
}

export const clearRequests = guard(async () => { await api('/api/inspect', undefined, 'DELETE'); [open, drawn] = [0, '']; await load(); });

export function initInspect() {
  on('tab', name => { if (name === 'wire') { drawn = ''; load(); } });
  on('status', load);
  on('wake', load);
}
