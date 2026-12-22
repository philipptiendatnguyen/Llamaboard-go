// What the next reply may use, worked out by the app for this chat and for what is in the message box right now.
import { state, sid, api, on, tell, later } from './core.js';
import { pref } from './prefs.js';
import { choice } from './picker.js';
import { draft } from './composer.js';

let turn = 0;
async function ask() {
  const mine = ++turn, longest = Number(pref('sampling', {}).max_tokens);
  try {
    const b = await api('/api/effort', { s: sid(), choice: choice(), agent: !pref('chat'), system: pref('system', ''), params: longest > 0 ? { max_tokens: longest } : {}, ...draft() });
    if (mine !== turn) return; // a newer question is on its way
    state.budget = b;
  } catch {
    if (mine !== turn) return;
    state.budget = null;
  }
  tell('budget');
}

export function initBudget() {
  const soon = later(() => { if (!state.asleep && !state.running) ask(); }, 400);
  for (const name of ['choice', 'session', 'server', 'typed', 'stats', 'wake']) on(name, soon);
  on('status', running => { if (!running) soon(); });
  on('prefs', key => { if (['chat', 'system', 'sampling', 'think_cap'].includes(key)) setTimeout(soon, 300); }); // they are saved first
  on('budget?', ask);
}
