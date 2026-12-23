// Pure formatting and arithmetic for everything that shows a number.
export function parseModel(path) {
  const parts = String(path || 'Assistant').split(/[\\/]/).pop().replace(/\.gguf$/i, '').split('-');
  const base = [], variant = [], rest = [], quant = [];
  let size = '';
  for (const p of parts) {
    if (/^(i?q\d\w*|bf16|f16|f32)$/i.test(p)) quant.push(p);
    else if (!size && /^(\d+x)?\d+(\.\d+)?[bm]$/i.test(p)) size = p;
    else if (/^(instruct|chat|base|it|thinking)$/i.test(p)) variant.push(p);
    else (size || variant.length ? rest : base).push(p);
  }
  return [base.join('-'), size, variant.join(' '), rest.join('-'), quant.join(' ')].filter(Boolean);
}

export const fileName = path => String(path || '').split(/[\\/]/).pop().replace(/\.gguf$/i, '');

// shortModel is what fits on a button: the family and the size.
export function shortModel(path) {
  const name = fileName(path);
  const [base, second] = parseModel(name);
  return second && /^(\d+x)?\d+(\.\d+)?[bm]$/i.test(second) ? `${base} ${second}` : base || name;
}

export function duration(ms) {
  if (ms < 1000) return Math.round(ms) + ' ms';
  if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
  const s = Math.round(ms / 1000);
  return s < 3600 ? `${Math.floor(s / 60)}m ${s % 60}s` : `${Math.floor(s / 3600)}h ${Math.floor(s % 3600 / 60)}m`;
}

// tokens sums up one reply. cache is null where the server does not say what it kept.
export function tokens(st) {
  const prompt = st.prompt_n + st.cache_n;
  return { total: prompt + st.gen_n, prompt, gen: st.gen_n, cache: !prompt || st.source && !st.cache_n ? null : Math.round(100 * st.cache_n / prompt) };
}

// count writes a number in full up to 9,999 and shortens it above.
export function count(n) {
  if (n === null || n === undefined) return '—';
  if (n < 10000) return Math.round(n).toLocaleString('en-US');
  const [v, unit] = n < 999500 ? [n / 1e3, 'K'] : n < 999.5e6 ? [n / 1e6, 'M'] : [n / 1e9, 'B'];
  return (v < 99.95 ? v.toFixed(1).replace(/\.0$/, '') : Math.round(v)) + unit;
}

// capLabel says in a few words what holds one effort tier to a limit. It names a number only when the server gets it.
export function capLabel(e, b) {
  if (!e || !b?.known) return e ? 'Once loaded' : '';
  if (e.think) return `${b.room.exact ? '' : '~'}${count(e.think)} · ${Math.round(100 * e.think / b.room.n_ctx)}%`;
  if (e.control === 'off' && b.think.known && !b.think.thinks) return e.directive ? 'Prompt-guided' : 'Does not reason';
  return { level: 'No server cap', prompt: 'Prompt-guided', default: 'Server default', off: 'Reasoning off', unknown: 'Once loaded' }[e.control];
}

// budgetRows spells the same tier out: free room, limit, answer. tps is the speed last measured, for the time it can take.
export function budgetRows(e, b, tps) {
  const about = b.room.exact ? '' : '~', off = e.control === 'off';
  return [['Free', b.known ? `${about}${count(b.room.free)} of ${count(b.room.n_ctx)}` : 'Not known'],
    ['Thinking cap', e.think ? `${about}${count(e.think)} tokens (${Math.round(100 * e.think / b.room.n_ctx)}% of context)` : capLabel(e, b)],
    [e.think || off ? 'Answer reserve' : 'Thinking and answer', b.known ? about + count(e.answer) : 'Not known'],
    e.think > 0 && ['If fully used', tps ? `about ${duration(1000 * e.think / tps)} of thinking` : 'slower']];
}

export const bytes = n => n === null || n === undefined ? '—' : n < 1024 ** 2 ? `${Math.round(n / 1024)} KB` : n < 1024 ** 3 ? `${Math.round(n / 1024 ** 2)} MB` : `${(n / 1024 ** 3).toFixed(1)} GB`;

// gist is the one argument that says what a tool call is about.
export function gist(json) {
  let a;
  try { a = JSON.parse(json); } catch { return json; }
  const key = ['path', 'command', 'pattern', 'url', 'query', 'question', 'note', 'description', 'title', 'args', 'name', 'prompt', 'text', 'op', 'id'].find(k => a?.[k] && typeof a[k] === 'string');
  return key ? a[key] : Array.isArray(a?.todos) ? `${a.todos.length} steps` : json;
}

// clock is a running time that does not jump about: 0:07, 12:30, 1:02:03.
export function clock(ms) {
  const s = Math.max(0, Math.floor(ms / 1000)), two = v => String(v).padStart(2, '0');
  return (s >= 3600 ? Math.floor(s / 3600) + ':' + two(Math.floor(s % 3600 / 60)) : Math.floor(s / 60)) + ':' + two(s % 60);
}

export const delay = ms => (ms < 1 ? '< 1' : Math.round(ms)) + ' ms';

export const rate = v => !v ? '—' : v >= 100 ? String(Math.round(v)) : v.toFixed(1);

export const money = v => !v ? '$0' : v < 0.01 ? '$' + v.toPrecision(2) : '$' + v.toFixed(2);

// totals adds up a session: every reply counts, also those on other branches.
export function totals(msgs) {
  const t = { turns: 0, prompt: 0, cached: 0, gen: 0, total: 0, ms: 0, cost: 0, last: null, speeds: [] };
  for (const m of msgs) {
    if (m.role === 'user' && !m.auto) t.turns++;
    const st = m.role === 'assistant' && m.stats;
    if (!st) continue;
    t.prompt += st.prompt_n + st.cache_n;
    t.cached += st.cache_n;
    t.gen += st.gen_n;
    t.ms += st.elapsed_ms;
    t.cost += st.cost || 0;
    t.last = st;
    if (st.gen_tps > 0) t.speeds.push(st.gen_tps);
  }
  t.total = t.prompt + t.gen;
  return t;
}

// spark draws the last values as one line into a box of 100 by 20.
export function spark(values) {
  const v = values.slice(-40), top = Math.max(...v);
  return v.length < 2 ? '' : v.map((y, i) => `${i ? 'L' : 'M'}${(100 * i / (v.length - 1)).toFixed(1)} ${(19 - 18 * y / top).toFixed(1)}`).join('');
}

// context says how full a model's window is and whether that is a problem yet.
export function context(used, max) {
  if (!max) return { pct: null, level: '', left: null };
  const pct = 100 * used / max;
  return { pct, level: pct >= 95 ? 'err' : pct >= 80 ? 'warn' : '', left: Math.max(0, max - used) };
}

// savedShare is how much shorter a prompt got, in percent of what it would have been.
export const savedShare = (saved, sent) => saved > 0 ? 100 * saved / (saved + sent) : 0;

// Ring keeps the last n samples without allocating once it exists.
export class Ring {
  constructor(n) { this.data = new Float32Array(n).fill(NaN); this.at = 0; }
  push(v) { this.data[this.at] = v; this.at = (this.at + 1) % this.data.length; }
  get(i) { return this.data[(this.at + i) % this.data.length]; } // 0 is the oldest
  get length() { return this.data.length; }
  max() { let m = 0; for (let i = 0; i < this.data.length; i++) if (this.data[i] > m) m = this.data[i]; return m; }
}

// fuzzy scores how well a query matches a text, or returns 0. Letters have to appear in order; runs and word
// starts count more.
export function fuzzy(query, text) {
  const q = query.toLowerCase().replace(/\s+/g, ''), t = text.toLowerCase();
  if (!q) return 1;
  const whole = t.indexOf(query.toLowerCase().trim());
  if (whole >= 0) return 1000 - Math.min(whole, 500) + (whole === 0 || /\W/.test(t[whole - 1]) ? 100 : 0);
  let score = 0, run = 0, at = -1;
  for (const c of q) {
    const next = t.indexOf(c, at + 1);
    if (next < 0) return 0;
    run = next === at + 1 ? run + 1 : 0;
    score += 1 + run * 3 + (next === 0 || /[\s_./\\-]/.test(t[next - 1]) ? 4 : 0);
    at = next;
  }
  return score >= q.length * 2 ? score : 0; // letters scattered over a long text are no match
}

export function rank(query, items, text) {
  if (!query.trim()) return items;
  return items.map(item => [fuzzy(query, text(item)), item]).filter(x => x[0]).sort((a, b) => b[0] - a[0]).map(x => x[1]);
}
