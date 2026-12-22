// Settings, sampling presets and the prompt library. They live in prefs.json next to the chats, so the window and
// a browser share them.
import { state, api, raw, toast, tell, inWindow } from './core.js';
import { codeLook } from './md.js';

let dirty = {}, timer = 0;

export const pref = (key, or) => state.info.prefs?.[key] ?? or;

export function setPref(key, value) {
  dirty[key] = value ?? null;
  mergePrefs();
  clearTimeout(timer);
  timer = setTimeout(flushPrefs, 400);
  if (LOOK.includes(key) || key in codeLook) applyLook();
  tell('prefs', key);
}

// mergePrefs keeps changes that are not saved yet when the settings are read again.
export function mergePrefs() { Object.assign(state.info.prefs ||= {}, dirty); }

async function flushPrefs(leaving) {
  clearTimeout(timer);
  const body = dirty;
  if (!Object.keys(body).length) return;
  dirty = {};
  try {
    await raw('/api/prefs', { method: 'POST', keepalive: leaving === true, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  } catch (e) {
    dirty = { ...body, ...dirty }; // goes out with the next change
    toast('Settings not saved: ' + e.message, true);
  }
}
addEventListener('pagehide', () => flushPrefs(true));

// ---- appearance ----

const LOOK = ['theme', 'accent', 'contrast', 'density', 'font', 'size'];
export function applyLook() {
  Object.assign(codeLook, { nums: !!pref('nums'), wrap: !!pref('wrap') });
  window.setLook(Object.fromEntries(LOOK.map(k => [k, pref(k)]).filter(x => x[1] !== undefined)));
}
addEventListener('look', e => {
  if (inWindow) api('/api/window', { dark: e.detail !== 'light' }).catch(() => {});
  tell('look');
});

// ---- sampling ----

export const FIELDS = [['temperature', 0.05, 'Higher is more varied'], ['top_p', 0.01, 'Keep the likeliest tokens up to this share'], ['top_k', 1, 'Keep this many tokens'],
  ['min_p', 0.01, 'Drop tokens far below the best one'], ['repeat_penalty', 0.01, 'Above 1 discourages repeats'], ['max_tokens', 1, 'Longest reply'], ['seed', 1, 'The same seed repeats a reply']];
export const LLAMA_ONLY = ['top_k', 'min_p', 'repeat_penalty', 'grammar'];

export const PRESETS = {
  Precise: { temperature: 0.2, top_p: 0.9, top_k: 20, min_p: 0.05, repeat_penalty: 1.05 },
  Balanced: { temperature: 0.7, top_p: 0.95, top_k: 40, min_p: 0.05, repeat_penalty: 1 },
  Creative: { temperature: 1.1, top_p: 0.98, top_k: 100, min_p: 0.02, repeat_penalty: 1.05 },
  Code: { temperature: 0.1, top_p: 0.95, top_k: 40, min_p: 0.05, repeat_penalty: 1 }, // code repeats itself for good reason
};
const PRESET_KEYS = Object.keys(PRESETS.Precise);

export function setPreset(name) {
  const next = { ...pref('sampling', {}) };
  for (const k of PRESET_KEYS) if (name in PRESETS) next[k] = PRESETS[name][k]; else delete next[k];
  setPref('sampling', next);
}

// presetName tells which preset the values belong to: empty for the server's defaults, null for the user's own.
export function presetName(values = pref('sampling', {})) {
  const same = p => PRESET_KEYS.every(k => String(values[k] ?? '') === String(p[k] ?? ''));
  if (same({})) return '';
  return Object.keys(PRESETS).find(n => same(PRESETS[n])) ?? null;
}

export function samplingParams(values = pref('sampling', {})) {
  const p = {};
  for (const [k] of FIELDS) if ((values[k] ?? '') !== '' && Number.isFinite(Number(values[k]))) p[k] = Number(values[k]);
  const stop = (values.stopseq || '').split('\n').filter(Boolean);
  if (stop.length) p.stop = stop;
  if (values.grammar?.trim()) p.grammar = values.grammar;
  if (values.schema?.trim()) {
    try { p.json_schema = JSON.parse(values.schema); } catch { toast('The JSON schema is not valid JSON, so it was not sent', true); }
  }
  return p;
}

// ---- prompt library ----

export const prompts = () => [...pref('prompts', [])].sort((a, b) => !!b.pin - !!a.pin || a.name.localeCompare(b.name));

export function savePrompt(p) {
  const id = p.id || Math.random().toString(36).slice(2, 10);
  setPref('prompts', [...pref('prompts', []).filter(x => x.id !== id), { ...p, id }]);
}

export const removePrompt = id => setPref('prompts', pref('prompts', []).filter(x => x.id !== id));

// ---- what v1.0.x kept in the page's own storage ----

export function adoptOldSettings() {
  if (localStorage.getItem('adopted')) return;
  const old = key => { try { return JSON.parse(localStorage.getItem(key)); } catch { return null; } };
  const { system, model, ...sampling } = old('engine') || {};
  if (Object.keys(sampling).length && !pref('sampling')) setPref('sampling', sampling);
  if (system && !pref('system')) setPref('system', system);
  if (model && !pref('choice')) setPref('choice', { model });
  for (const [name, text] of Object.entries(old('prompts') || {})) if (!prompts().some(p => p.name === name)) savePrompt({ name, text });
  const history = old('history');
  if (history?.length && !pref('history')) setPref('history', history);
  localStorage.setItem('adopted', '1');
}
