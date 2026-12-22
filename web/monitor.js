// The Monitor panel: speed and delay over the last minute, the last reply, this computer, the server and the totals.
import { $, el, text, state, api, raw, guard, sure, on, download, seg, segBox, table, pairs } from './core.js';
import { Ring, tokens, count, bytes, rate, money, duration } from './stats.js';
import { pref } from './prefs.js';
import { current } from './picker.js';
import { shown } from './layout.js';

// ---- charts: one value every half second, a minute of them, drawn twice a second at most ----

const TICK = 500, SIZE = 60000 / TICK;
let live = null, colors = {};

function chart(title, unit, format) {
  const ring = new Ring(SIZE), canvas = el('canvas', { role: 'img', 'aria-label': `${title} over the last minute` }), value = el('b', {}, '—'), when = el('span', { class: 'muted' });
  let at = -1; // the point under the pointer
  canvas.onpointermove = e => { at = Math.max(0, Math.min(SIZE - 1, Math.round(e.offsetX / canvas.clientWidth * (SIZE - 1)))); draw(); };
  canvas.onpointerleave = () => { at = -1; draw(); };
  const node = el('div', { class: 'chart' }, el('div', { class: 'row' }, el('span', { class: 'grow' }, title), when, el('span', {}, value, ' ' + unit)), canvas);
  function draw() {
    const w = canvas.clientWidth, h = canvas.clientHeight, dpr = devicePixelRatio || 1, g = canvas.getContext('2d');
    if (!w) return;
    if (canvas.width !== Math.round(w * dpr)) { canvas.width = Math.round(w * dpr); canvas.height = Math.round(h * dpr); }
    g.setTransform(dpr, 0, 0, dpr, 0, 0);
    g.clearRect(0, 0, w, h);
    const top = ceiling(ring.max()), x = i => 5 + i / (SIZE - 1) * (w - 10), y = v => h - 5 - v / top * (h - 19);
    g.strokeStyle = colors.line;
    g.lineWidth = 1;
    for (const v of [0, top]) { g.beginPath(); g.moveTo(0, Math.round(y(v)) + .5); g.lineTo(w, Math.round(y(v)) + .5); g.stroke(); }
    g.fillStyle = colors.muted;
    g.font = colors.font;
    g.fillText(String(top), 0, y(top) - 3);
    let begun = -1, last = -1;
    const close = end => { // the wash under one unbroken stretch
      g.lineTo(x(end), y(0));
      g.lineTo(x(begun), y(0));
      g.globalAlpha = .1;
      g.fillStyle = colors.accent;
      g.fill();
      g.globalAlpha = 1;
      begun = -1;
    };
    g.strokeStyle = colors.accent;
    g.lineWidth = 2;
    g.lineJoin = g.lineCap = 'round';
    for (let i = 0; i <= SIZE; i++) {
      const v = i < SIZE ? ring.get(i) : NaN;
      if (Number.isNaN(v)) {
        if (begun >= 0) { g.stroke(); close(i - 1); }
        continue;
      }
      if (begun < 0) { begun = i; g.beginPath(); g.moveTo(x(i), y(v)); } else g.lineTo(x(i), y(v));
      last = i;
    }
    const show = at >= 0 && !Number.isNaN(ring.get(at)) ? at : last;
    if (show >= 0) {
      if (at >= 0) { g.strokeStyle = colors.muted; g.lineWidth = 1; g.beginPath(); g.moveTo(x(show), 14); g.lineTo(x(show), h - 5); g.stroke(); }
      g.beginPath();
      g.arc(x(show), y(ring.get(show)), 4, 0, 7);
      g.fillStyle = colors.accent;
      g.strokeStyle = colors.rail;
      g.lineWidth = 2;
      g.fill();
      g.stroke();
    }
    text(value, show < 0 || at < 0 && last < SIZE - 1 ? '—' : format(ring.get(show)));
    text(when, at >= 0 && show >= 0 ? `${Math.round((SIZE - 1 - show) * TICK / 1000)} s ago` : '');
  }
  return { ring, node, draw };
}

// ceiling is the next round number, so the scale does not jump with every value.
function ceiling(v) {
  if (!(v > 0)) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  return [1, 2, 5, 10].find(m => m * p >= v) * p;
}

const speed = chart('Speed', 'tok/s', v => v ? rate(v) : '0'), delay = chart('Delay to the server', 'ms', v => v < 1 ? '< 1' : String(Math.round(v)));

function readColors() {
  const s = getComputedStyle(document.documentElement), get = name => s.getPropertyValue(name).trim();
  colors = { accent: get('--accent'), muted: get('--muted'), line: get('--track'), rail: get('--rail'), font: '11px ' + get('--sans') };
}

let lastTick = 0;
function tick() {
  const now = performance.now(), missed = Math.min(SIZE, Math.round((now - lastTick) / TICK) - 1);
  lastTick = now;
  for (let i = 0; i < missed; i++) { speed.ring.push(NaN); delay.ring.push(NaN); } // the page was asleep
  speed.ring.push(state.running && live ? live.tps : 0);
  delay.ring.push(state.tele.online ? state.tele.ping_ms ?? NaN : NaN);
  if (shown('monitor')) { speed.draw(); delay.draw(); }
}

// ---- the last reply ----

const reply = el('div');
function drawReply() {
  const m = state.sess?.msgs.findLast(x => x.role === 'assistant' && x.stats), s = m?.stats;
  if (!s) return reply.replaceChildren(el('p', { class: 'muted' }, 'No reply yet.'));
  const t = tokens(s);
  reply.replaceChildren(pairs([['Prompt tokens', count(t.prompt) + (t.cache === null ? '' : `, ${t.cache}% cached`)], ['Written tokens', count(t.gen)], ['Together', count(t.total)],
    s.chars > 0 && s.gen_n > 0 && ['Characters a token', (s.chars / s.gen_n).toFixed(1)], s.reason_n > 0 && ['Reasoning', `${count(s.reason_n)} tokens, ${duration(s.reason_ms)}`],
    ['Speed', `${rate(s.gen_tps)} tok/s, peak ${rate(s.peak_tps)}`], s.prompt_tps > 0 && ['Prompt speed', `${rate(s.prompt_tps)} tok/s`], ['First token', duration(s.ttft_ms)], ['Time', duration(s.elapsed_ms)],
    s.source && ['Measured', s.source === 'estimate' ? 'here, tokens estimated' : 'here, the server sends no timings']]));
}

// ---- this computer ----

const meters = el('div');
let asked = 0, timer = 0;

function meter(label, share, value) {
  const bar = el('div', { class: 'bar' + (share >= 95 ? ' err' : share >= 80 ? ' warn' : '') }, el('i'));
  bar.firstChild.style.transform = `scaleX(${Math.min(1, (share || 0) / 100)})`;
  return el('div', { class: 'meter' }, el('span', {}, label), bar, el('span', {}, value));
}
const percent = v => v === null || v === undefined ? 'n/a' : Math.round(v) + '%';
const pair = (used, total) => used === null ? 'n/a' : total ? `${bytes(used)} of ${bytes(total)}` : bytes(used);

// look measures the computer only while someone can see it.
async function look() {
  clearTimeout(timer);
  if (!shown('monitor') || state.asleep) return;
  const mine = ++asked;
  try {
    const s = await api('/api/system');
    if (mine !== asked) return;
    meters.replaceChildren(meter('CPU', s.cpu, percent(s.cpu)), meter('Memory', s.ram ? 100 * s.ram_used / s.ram : 0, s.ram ? pair(s.ram_used, s.ram) : 'n/a'),
      ...s.gpus.flatMap((g, i) => {
        const name = s.gpus.length > 1 ? `GPU ${i + 1}` : 'GPU';
        return [meter(name, g.util, percent(g.util) + (g.temp === null ? '' : `, ${Math.round(g.temp)} °C`)), g.used !== null && meter(g.shared ? 'Shared' : 'VRAM', g.total ? 100 * g.used / g.total : 0, pair(g.used, g.total)), el('p', { class: 'muted' }, g.name)];
      }).filter(Boolean), s.gpus.length ? '' : el('p', { class: 'muted' }, 'This system reports nothing about its graphics card.'),
      pairs([['This app', s.app ? bytes(s.app) : 'n/a']]));
    if (s.cpu === null) { timer = setTimeout(look, 900); return; } // the load is a difference between two looks
  } catch { /* the connection pill says it */ }
  timer = setTimeout(look, Math.max(1000, pref('sys_ms', 2000)));
}

// ---- the server ----

const server = el('div');
function drawServer() {
  if (!shown('monitor')) return;
  const t = state.tele, info = state.info.server || {}, { ep } = current();
  server.replaceChildren(pairs([['Name', ep.name || '—'], ['Kind', t.kind || info.kind || '—'], ['Model', t.model || '—'], t.n_ctx > 0 && ['Window', count(t.n_ctx) + ' tokens'],
    t.slots > 0 && ['Busy slots', `${t.slots_busy} of ${t.slots}`], t.deferred > 0 && ['Waiting requests', String(t.deferred)], t.cache_pct !== null && t.cache_pct !== undefined && ['Prompt cache', percent(t.cache_pct) + ' hit'],
    t.spec_pct !== null && t.spec_pct !== undefined && ['Drafts accepted', percent(t.spec_pct)], t.prompt_total > 0 && ['Read so far', count(t.prompt_total) + ' tokens'], t.gen_total > 0 && ['Written so far', count(t.gen_total) + ' tokens'],
    t.error && ['Problem', t.error]]));
}

// ---- totals ----

const usage = el('div'), span = segBox('Period');
let period = 'run';
const loadUsage = guard(async () => {
  if (!shown('monitor')) return;
  const u = await api('/api/usage'), rows = u[period], sum = { model: 'Together', requests: 0, prompt: 0, cached: 0, gen: 0, gen_sec: 0, cost: 0 };
  for (const r of rows) for (const k of ['requests', 'prompt', 'cached', 'gen', 'gen_sec', 'cost']) sum[k] += r[k] || 0;
  const line = r => [r.model ? r.model.split(/[\\/]/).pop() : '—', count(r.requests), count(r.prompt + r.cached), count(r.gen), rate(r.gen_sec ? r.gen / r.gen_sec : 0), r.cost ? money(r.cost) : '$0'];
  seg(span, [['run', 'Since the start'], ['all', 'All time']], period, id => { period = id; loadUsage(); });
  usage.replaceChildren(rows.length ? table(['Model', 'Replies', 'In', 'Out', 'tok/s', 'Cost'], [...rows.map(line), ...rows.length > 1 ? [Object.assign(line(sum), { on: true })] : []]) : el('p', { class: 'muted' }, 'Nothing yet.'),
    period === 'all' && rows.length > 0 ? el('p', { class: 'muted' }, 'Since ' + new Date(u.since * 1000).toLocaleDateString()) : '');
});

const save = format => guard(async () => download(`usage.${format}`, await (await raw('/api/usage/export?format=' + format)).text()));
const reset = guard(async () => {
  if (period === 'all' && !await sure('Reset the totals?', 'The counts of all models start at zero again. Chats keep their numbers.', 'Reset')) return;
  await api('/api/usage/reset', { all: period === 'all' });
  await loadUsage();
});

export function initMonitor() {
  $('monitor').append(speed.node, delay.node, el('h3', {}, 'Last reply'), reply, el('h3', {}, 'This computer'), meters, el('h3', {}, 'Server'), server, el('h3', {}, 'Usage'), span, usage,
    el('div', { class: 'row end' }, el('button', { type: 'button', onclick: reset }, 'Reset'), el('button', { type: 'button', onclick: save('csv') }, 'CSV'), el('button', { type: 'button', onclick: save('json') }, 'JSON')));
  readColors();
  lastTick = performance.now();
  let beat = setInterval(tick, TICK);
  const open = () => { if (shown('monitor')) { speed.draw(); delay.draw(); drawReply(); drawServer(); look(); loadUsage(); } };
  on('tab', name => { if (name === 'monitor') open(); });
  on('asleep', () => { clearInterval(beat); clearTimeout(timer); });
  on('wake', () => { clearInterval(beat); beat = setInterval(tick, TICK); open(); });
  on('look', () => { readColors(); if (shown('monitor')) { speed.draw(); delay.draw(); } });
  on('stream', l => { live = l; });
  on('status', is => { live = null; if (!is && shown('monitor')) loadUsage(); });
  on('stats', () => { if (shown('monitor')) drawReply(); });
  on('session', drawReply);
  on('telemetry', drawServer);
  on('prefs', key => { if (key === 'sys_ms') look(); });
  open();
}
