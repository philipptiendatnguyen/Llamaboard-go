// The live numbers above the message box, how much history is sent, and the connection in the header.
import { $, el, text, state, sid, api, on, later, seg } from './core.js';
import { totals, tokens, context, count, duration, delay, rate, money, savedShare } from './stats.js';
import { pref, setPref } from './prefs.js';
import { choice, setChoice, contextMax, current } from './picker.js';

export const DEPTHS = [['off', 'off', 'Every turn is sent word for word'], ['lite', 'lite', 'Repeats are left out. Older turns are shortened once they no longer fit'],
  ['full', 'full', 'Recent turns word for word, older ones as a structured summary'], ['ultra', 'ultra', 'The last exchange and a short note about everything before it']];
export const depth = () => choice().memory || 'lite';

let sum = totals([]), used = 0, live = null;

// recount adds the chat up again. The window is as full as the last reply on this branch left it.
function recount() {
  const msgs = state.sess?.msgs || [], byId = new Map(msgs.map(m => [m.id, m]));
  let m = byId.get(state.sess?.head);
  while (m && !(m.role === 'assistant' && m.stats)) m = m.role === 'summary' ? null : byId.get(m.parent);
  [sum, used, live] = [totals(msgs), m ? tokens(m.stats).total : 0, null];
  if (!used && msgs.length && !state.running) foresee(); // nothing here was counted yet, as after a summary
  draw();
}

function draw() {
  const l = live || { prompt_n: 0, cache_n: 0, gen_n: 0, elapsed_ms: 0 }, last = sum.last, { ep } = current();
  const prompt = l.prompt_n + l.cache_n, now = prompt + l.gen_n, priced = ep.rate_in || ep.rate_out;
  const cost = sum.cost + (prompt * (ep.rate_in || 0) + l.gen_n * (ep.rate_out || 0)) / 1e6;
  text($('c-cost'), cost || priced || ep.local ? money(cost) : '—');
  text($('c-cost2'), priced ? `$${ep.rate_in || 0} / $${ep.rate_out || 0} per 1M` : ep.local ? 'Local' : 'No price set');
  $('c-cost2').title = priced ? `1M tokens cost $${ep.rate_in || 0} read and $${ep.rate_out || 0} written` : '';
  text($('c-tok'), count(sum.total + now));
  text($('c-tok2'), `${count(sum.prompt + prompt)} in, ${count(sum.gen + l.gen_n)} out`);
  const max = contextMax(), c = context(now || used, max);
  text($('c-ctx'), c.pct === null ? count(now || used) : c.pct && c.pct < 10 ? c.pct.toFixed(1) + '%' : Math.round(c.pct) + '%');
  text($('c-ctx2'), max ? `${count(c.left)} of ${count(max)} left` : 'Window unknown');
  $('c-ctx').className = c.level;
  $('c-bar').className = 'bar ' + c.level;
  $('c-bar').firstChild.style.transform = `scaleX(${Math.min(1, (c.pct || 0) / 100).toFixed(3)})`;
  const ms = sum.ms + l.elapsed_ms;
  text($('c-time'), ms ? duration(ms) : '—');
  text($('c-time2'), sum.turns ? `${sum.turns} turn${sum.turns === 1 ? '' : 's'}${ms ? `, ⌀ ${duration(ms / sum.turns)}` : ''}` : 'No turns yet');
  text($('c-tps'), rate(live ? l.tps : last?.gen_tps));
  const peak = live ? l.peak : last?.peak_tps;
  text($('c-tps2'), peak ? `tok/s, peak ${rate(peak)}` : 'tok/s');
  const first = live ? l.ttft_ms : last?.ttft_ms, cached = live || last ? tokens(live || last).cache : null;
  text($('c-ttft'), first ? duration(first) : '—');
  text($('c-ttft2'), cached === null ? '' : `${cached}% cached`);
}

// ---- how much history is sent ----

function showSaved(saved, sent, exact) {
  const share = savedShare(saved, sent);
  text($('saved'), depth() === 'off' ? '' : share >= 0.5 ? `${exact ? '' : '≈ '}${share.toFixed(share < 10 ? 1 : 0)}% of the prompt saved` : 'Nothing to save yet');
  $('saved').title = share ? `${count(sent)} tokens instead of ${count(saved + sent)}` : '';
}

function savedByLast() {
  const l = sum.last;
  showSaved(l?.saved_n || 0, l ? l.prompt_n + l.cache_n : 0, !l?.saved_est);
}

// foresee asks the app what the next message would carry and save.
const foresee = later(async () => {
  if (!sid() || !state.sess.msgs.length) return savedByLast();
  const id = sid(), d = depth();
  try {
    const r = await api(`/api/sessions/${id}/memory${pref('chat') ? '' : '?agent=1'}`);
    if (id !== sid() || d !== depth()) return;
    const { saved, sent } = r.modes[d];
    showSaved(saved, sent, r.exact);
    if (!used) { used = sent; draw(); }
  } catch { /* the next reply brings the real number */ }
}, 200);

const showDepth = () => seg($('depth'), DEPTHS, depth(), async memory => { await setChoice({ memory }); foresee(); });

// ---- the connection ----

const SAY = { connected: 'Connected', loading: 'Loading the model', reconnecting: 'Reconnecting', offline: 'Offline' };
const DOT = { connected: 'on', loading: 'busy', reconnecting: 'bad', offline: 'bad' };

function showConnection() {
  const t = state.tele, up = t.state === 'connected', starting = !up && t.launch && !['ready', 'setup'].includes(state.launch?.phase);
  const [dot, label, more] = $('conn').children;
  dot.className = 'dot ' + (DOT[t.state] || '');
  text(label, starting ? t.launch : SAY[t.state] || 'Connecting…');
  text(more, up && t.ping_ms != null ? delay(t.ping_ms) : t.state === 'reconnecting' && t.retry_in ? `in ${t.retry_in} s` : '');
  $('conn').title = t.error || (up ? `${t.model || 'No model loaded'}${t.slots_busy ? ', working' : ''}` : 'Open the server settings');
  $('chip-server').firstChild.className = 'dot ' + (current().ep.active ? DOT[t.state] || '' : '');
}

export function initCard() {
  $('conn').append(el('span', { 'aria-hidden': 'true', class: 'muted' })); // changes every second, so it is not read out
  const fold = () => {
    const open = pref('card', true);
    $('card').classList.toggle('open', open);
    $('fold').setAttribute('aria-expanded', String(open));
    $('fold').title = open ? 'Hide the numbers' : 'Show the numbers';
  };
  $('fold').onclick = () => setPref('card', !pref('card', true));
  on('prefs', key => { if (key === 'card') fold(); });
  let shown = null;
  on('session', () => {
    recount();
    showDepth();
    if (shown !== sid()) { shown = sid(); savedByLast(); }
  });
  on('stats', () => { recount(); savedByLast(); });
  on('status', is => { if (!is) recount(); });
  on('stream', l => { live = l; draw(); });
  on('choice', () => { showDepth(); draw(); });
  on('server', () => { fold(); showDepth(); draw(); showConnection(); });
  on('models', draw);
  on('telemetry', showConnection);
  on('launch', showConnection);
}
