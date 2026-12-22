// The laboratory: one prompt to several models side by side, and a small speed benchmark. Neither writes to a chat.
import { $, el, text, api, toast, guard, on, download, table } from './core.js';
import { LiveText } from './stream.js';
import { tokens, count, duration, rate, money, shortModel, fileName } from './stats.js';
import { pref, PRESETS, samplingParams } from './prefs.js';
import { choice, current, endpoints, everyModel, serverView, look, infoOf, endpointOf, TIERS } from './picker.js';
import { importChat } from './sessions.js';
import { pages } from './settings.js';

const refs = () => {
  const { ep, model } = current(), all = everyModel();
  return all.some(r => r.endpoint === ep.id && r.model === model) || !model ? all : [{ endpoint: ep.id, model, server: ep.name }, ...all];
};
const key = r => r.endpoint + '\n' + r.model;

// modelSelect lists the models of every server that has answered so far, and asks the others.
function modelSelect(chosen) {
  const s = el('select', { 'aria-label': 'Model' });
  const fill = () => {
    const keep = s.value || chosen;
    s.replaceChildren(...refs().map(r => el('option', { value: key(r), title: r.model, selected: key(r) === keep }, `${fileName(r.model)} · ${r.server}`)));
  };
  fill();
  for (const e of endpoints()) if (serverView(e.id)?.id !== e.id) look(e.id).then(fill, () => {});
  return s;
}
const picked = s => { const [endpoint, model] = s.value.split('\n'); return { endpoint, model }; };

// ---- compare ----

const compare = { prompt: '', lanes: null, id: '', cards: [], asked: '' }; // outlives the window, so a run can go on while it is closed

function laneSetup(lane) {
  const model = modelSelect(key(lane)), effort = el('select', { 'aria-label': 'Effort' }, Object.entries(TIERS).map(([id, name]) => el('option', { value: id, selected: id === lane.effort }, name + ' effort')));
  const preset = el('select', { 'aria-label': 'Sampling' }, [['*', 'My sampling'], ['', 'Server sampling'], ...Object.keys(PRESETS).map(n => [n, n])].map(([id, name]) => el('option', { value: id, selected: id === lane.preset }, name)));
  const save = () => Object.assign(lane, picked(model), { effort: effort.value, preset: preset.value });
  for (const s of [model, effort, preset]) s.onchange = save;
  save();
  return el('div', { class: 'col lane-setup' }, model, el('div', { class: 'row' }, effort, preset), compare.lanes.length > 2 && el('button', { type: 'button', onclick: () => { compare.lanes.splice(compare.lanes.indexOf(lane), 1); openLab('Compare'); } }, 'Take out'));
}

const firstLane = () => ({ endpoint: current().ep.id, model: current().model, effort: choice().effort || 'medium', preset: '*' });

function compareView() {
  if (!compare.lanes) {
    const first = firstLane(), other = everyModel().find(r => key(r) !== key(first));
    compare.lanes = [first, other ? { ...first, endpoint: other.endpoint, model: other.model } : { ...first, preset: 'Creative' }];
  }
  const prompt = el('textarea', { rows: 3, value: compare.prompt, placeholder: 'One prompt for all of them', 'aria-label': 'Prompt', oninput: () => { compare.prompt = prompt.value; } });
  const cards = el('div', { class: 'rivals', id: 'rivals' }, compare.cards.map(c => c.node));
  const run = guard(async e => {
    e.preventDefault();
    const lanes = compare.lanes.map(l => ({ endpoint: l.endpoint, model: l.model, effort: l.effort, system: pref('system', ''), params: l.preset === '*' ? samplingParams() : PRESETS[l.preset] || {} }));
    const { id } = await api('/api/compare', { prompt: prompt.value, lanes });
    Object.assign(compare, { id, asked: prompt.value, cards: lanes.map((l, i) => card(id, i, l)) });
    cards.replaceChildren(...compare.cards.map(c => c.node));
    for (const ev of early.splice(0)) if (ev.id === id) onLane(ev);
  });
  const share = new Set(compare.lanes.map(l => l.endpoint)).size < compare.lanes.length && infoOf(endpointOf(compare.lanes[0].endpoint)).max_loaded === 1 && new Set(compare.lanes.map(l => l.model)).size > 1;
  return [el('form', { onsubmit: run }, prompt, el('div', { class: 'rivals' }, compare.lanes.map(laneSetup)), share && el('p', { class: 'muted' }, 'This server keeps one model in memory at a time, so the answers come one after the other.'),
    el('div', { class: 'row end' }, compare.lanes.length < 4 && el('button', { type: 'button', onclick: () => { compare.lanes.push(firstLane()); openLab('Compare'); } }, 'Add another'), el('button', { class: 'primary' }, 'Run'))), cards];
}

// card is one answer. It draws at most once a frame, however fast the tokens come.
function card(id, lane, l) {
  const body = el('div', { class: 'md' }), words = new LiveText(body), numbers = el('p', { class: 'muted' }, 'Waiting…'), note = el('p', { class: 'muted ell' });
  const stop = el('button', { type: 'button', onclick: guard(() => api(`/api/lab/${id}/stop`, { lane })) }, 'Stop');
  const node = el('div', {}, el('div', { class: 'row' }, el('strong', { class: 'grow ell', title: l.model }, fileName(l.model) || 'Default model'), stop), numbers, note, body);
  const c = { node, id, model: l.model, content: '', reasoning: '', stats: null, over: false, frame: 0 };
  const paint = () => { c.frame = 0; words.set(c.content || (c.reasoning && '*' + c.reasoning.slice(-300).replace(/[*_`\n]/g, ' ') + '*')); };
  c.on = ev => {
    if (ev.state === 'start') { note.textContent = note.title = `${TIERS[l.effort]} effort. ${ev.note}`; c.model = ev.model || c.model; }
    if (ev.state === 'delta') { c.content += ev.text; c.reasoning += ev.reasoning; c.frame ||= requestAnimationFrame(paint); }
    if (ev.state === 'live') { c.live = ev.live; compareNumbers(); }
    if (['done', 'stopped', 'error'].includes(ev.state)) {
      cancelAnimationFrame(c.frame);
      Object.assign(c, { over: true, content: ev.text || '', reasoning: ev.reasoning || '', stats: ev.stats });
      paint();
      stop.remove();
      if (ev.state === 'error') node.append(el('p', { class: 'err' }, ev.error));
      if (c.content) node.append(el('div', { class: 'row end' }, el('button', { type: 'button', onclick: guard(() => keep(c)) }, 'Go on in a chat')));
      compareNumbers();
    }
  };
  c.say = value => text(numbers, value);
  return c;
}

// compareNumbers shows each answer's figures, and how far they are from the first one.
function compareNumbers() {
  const of = c => c.stats ? { tps: c.stats.gen_tps, n: tokens(c.stats).gen, first: c.stats.ttft_ms, ms: c.stats.elapsed_ms, cost: c.stats.cost } : c.live && { tps: c.live.tps, n: c.live.gen_n, first: c.live.ttft_ms, ms: c.live.elapsed_ms };
  const base = compare.cards[0] && of(compare.cards[0]), delta = (a, b) => b && a ? ` (${a >= b ? '+' : '−'}${Math.abs(Math.round(100 * (a / b - 1)))}%)` : '';
  compare.cards.forEach((c, i) => {
    const s = of(c);
    if (s) c.say(`${rate(s.tps)} tok/s${i ? delta(s.tps, base?.tps) : ''} · ${count(s.n)} tokens${i ? delta(s.n, base?.n) : ''} · first after ${s.first ? duration(s.first) : '—'} · ${duration(s.ms)}${s.cost ? ' · ' + money(s.cost) : ''}`);
  });
}

async function keep(c) {
  const at = Math.floor(Date.now() / 1000), user = { id: 'a1', parent: '', role: 'user', content: compare.asked, ts: at };
  $('modal').close();
  await importChat({ title: compare.asked.slice(0, 60), msgs: [user, { id: 'a2', parent: 'a1', role: 'assistant', content: c.content, reasoning: c.reasoning, model: c.model, stats: c.stats, ts: at }], head: 'a2' });
}

const early = []; // events of a run whose number has not arrived yet
function onLane(ev) {
  if (ev.id === compare.id) compare.cards[ev.lane]?.on(ev);
  else if (early.push(ev) > 500) early.shift();
}

// ---- benchmark ----

const bench = { id: '', suite: null, report: null, markdown: '', step: '', error: '', draw: () => {} };

function benchView() {
  const model = modelSelect(key({ endpoint: current().ep.id, model: current().model })), warm = el('input', { type: 'number', min: 1, max: 5, value: 2 }), limit = el('input', { type: 'number', min: 16, max: 2048, value: 128 });
  const suite = el('div', { class: 'suite' }), out = el('div');
  const drawSuite = () => suite.replaceChildren(...bench.suite.map((p, i) => el('div', { class: 'row' }, el('input', { value: p.name, maxLength: 40, 'aria-label': 'Name of the prompt', onchange: e => { p.name = e.target.value; } }),
    el('textarea', { class: 'grow', rows: 1, value: p.text, 'aria-label': 'Prompt', onchange: e => { p.text = e.target.value; } }), el('button', { type: 'button', disabled: bench.suite.length < 2, onclick: () => { bench.suite.splice(i, 1); drawSuite(); } }, 'Take out'))),
  el('div', { class: 'row' }, el('button', { type: 'button', disabled: bench.suite.length > 19, onclick: () => { bench.suite.push({ name: 'My prompt', text: '' }); drawSuite(); } }, 'Add a prompt')));
  if (bench.suite) drawSuite(); else api('/api/bench').then(s => { bench.suite ||= s; drawSuite(); }).catch(toast);

  bench.draw = () => {
    const r = bench.report, busy = !!bench.id;
    go.hidden = busy;
    stop.hidden = !busy;
    out.replaceChildren(...[bench.step && el('p', { class: 'muted', role: 'status' }, bench.step), bench.error && el('p', { class: 'err' }, bench.error),
      r?.rows.length > 0 && !busy && el('div', { class: 'tiles' }, [['First token, cold', duration(r.cold_ttft_ms)], ['First token, warm', duration(r.warm_ttft_ms)], ['Average speed', rate(r.avg_tps) + ' tok/s'], ['Held 95% of the time', rate(r.p95_tps) + ' tok/s'], ['Tokens in total', count(r.tokens)]].map(([name, value]) => el('div', {}, el('span', { class: 'muted' }, name), el('b', {}, value)))),
      r?.rows.length > 0 && table(['Prompt', 'Cache', 'First token', 'tok/s', 'Prompt tok/s', 'Read', 'Cached', 'Written'], r.rows.map(x => [x.prompt, x.cold ? 'cold' : 'warm', duration(x.ttft_ms), rate(x.gen_tps), rate(x.prompt_tps), count(x.prompt_n + x.cache_n), count(x.cache_n), count(x.gen_n)])),
      bench.markdown && !busy && el('div', { class: 'row end' }, el('button', { type: 'button', onclick: guard(() => download('benchmark.md', bench.markdown)) }, 'Markdown'), el('button', { type: 'button', onclick: guard(() => download('benchmark.json', JSON.stringify(r, null, 1))) }, 'JSON'))].filter(Boolean));
  };
  const go = el('button', { class: 'primary' }, 'Run'), stop = el('button', { type: 'button', onclick: guard(() => api(`/api/lab/${bench.id}/stop`, {})) }, 'Stop');
  const run = guard(async e => {
    e.preventDefault();
    Object.assign(bench, { report: null, markdown: '', error: '', step: 'Starting…' });
    const { id } = await api('/api/bench', { ...picked(model), prompts: bench.suite.filter(p => p.text.trim()), warm: Number(warm.value), max_tokens: Number(limit.value) });
    bench.id = bench.over === id ? '' : id;
    bench.draw();
  });
  bench.draw();
  return [el('form', { onsubmit: run }, el('div', { class: 'grid' }, el('label', {}, 'Model', model), el('label', { title: 'Repeats of each prompt after its first, cold run' }, 'Warm runs of each prompt', warm), el('label', {}, 'Tokens to write, at most', limit)), el('h3', {}, 'Prompts'), suite,
    el('p', { class: 'muted' }, 'Temperature 0, seed 1, normal effort, so that two reports can be compared.'), el('div', { class: 'row end' }, stop, go)), out];
}

function onBench(ev) {
  if (ev.done) {
    Object.assign(bench, { id: '', over: ev.id, report: ev.report, markdown: ev.report.rows.length ? ev.markdown : '', error: ev.error || '', step: ev.report.stopped ? 'Stopped early.' : '' });
    if (!$('modal').open) toast(`Benchmark of ${shortModel(ev.report.model)} finished`);
  } else Object.assign(bench, { id: ev.id, report: ev.report, step: `Run ${ev.step} of ${ev.steps}: ${ev.prompt}, ${ev.cold ? 'cold' : 'warm'}` });
  bench.draw();
}

// ---- the window ----

export function openLab(name, prompt) {
  if (prompt?.trim()) compare.prompt = prompt.trim();
  pages({ Compare: compareView, Benchmark: benchView }, name, 'Compare and measure');
}

export function initLab() {
  on('lane', onLane);
  on('bench', onBench);
}
