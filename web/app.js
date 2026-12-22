// Start, live events and keys. Everything else lives in the modules it wires together.
import { $, state, sid, inWindow, raw, toast, guard, on, tell } from './core.js';
import { applyLook, adoptOldSettings } from './prefs.js';
import { initLayout, toggleRail, toggleDock, openDock, offerDock, shown } from './layout.js';
import { initPicker, openPicker, refreshInfo } from './picker.js';
import { initChat, onDelta, onStream, onMsg, onPhase, onProgress, onTool, onStatus, stopRun, addPrompt, resolvePrompt, onAgent, renderPlan } from './chat.js';
import { initComposer } from './composer.js';
import { initCard } from './card.js';
import { initBudget } from './budget.js';
import { initSessions, hold, openSession, reloadSession, refreshSessions, newSession } from './sessions.js';
import { initMemory } from './memory.js';
import { initMonitor } from './monitor.js';
import { initInspect, clearRequests } from './inspect.js';
import { initEngine } from './engine.js';
import { initIDE, onDiff, onTerm, clearTerm, hunkKey } from './ide.js';
import { initCommands, openPalette, showKeys } from './commands.js';
import { initSettings, openSettings } from './settings.js';
import { initLab } from './lab.js';
import { bridge, onLaunch, initDesktop } from './desktop.js';

// ---- live events ----

let windowHidden = false;

function onTelemetry(t) {
  const was = state.tele;
  state.tele = t;
  tell('telemetry', t);
  if (['endpoint', 'model', 'kind', 'online', 'n_ctx'].some(k => t[k] !== was[k])) refreshInfo().catch(() => {});
}

// apply brings one event onto the page. s names its chat and is empty for what concerns the whole app.
async function apply({ s, type, data }) {
  switch (type) {
    case 'telemetry': return onTelemetry(data);
    case 'launch': return onLaunch(data);
    case 'window': windowHidden = data.hidden; return rest();
    case 'update': case 'lane': case 'bench': return tell(type, data);
    case 'title': return refreshSessions();
    case 'status':
      state.busy[data.running ? 'add' : 'delete'](s);
      refreshSessions(); // the order and the mark of the running ones
      if (!data.running) rest();
  }
  if (s !== sid()) {
    if (type === 'approval' || type === 'ask') toast(`“${state.sessions.find(x => x.id === s)?.title || 'Another chat'}” is waiting for your answer`);
    return;
  }
  switch (type) {
    case 'delta': return onDelta(data);
    case 'stream': onStream(data); return tell('stream', data);
    case 'msg': return onMsg(data);
    case 'phase': return onPhase(data);
    case 'progress': return onProgress(data);
    case 'status': return onStatus(data);
    case 'approval': case 'ask': return addPrompt(data);
    case 'resolved': return resolvePrompt(data.id);
    case 'todo': state.sess.todos = data || []; return renderPlan();
    case 'tool': if (data.name === 'shell') offerDock('term'); return onTool(data);
    case 'term': return onTerm(data.text);
    case 'diff': return onDiff();
    case 'agent': return onAgent(data);
  }
}
const handle = ev => { if (!hold(ev)) apply(ev).catch(toast); };

// ---- a page nobody can see does nothing ----

let stream = null, wake = () => {};

function rest() {
  const asleep = document.hidden || windowHidden;
  if (asleep && !state.running && !state.busy.size) stream?.abort(); // the server stops measuring once nobody listens
  if (asleep === state.asleep) return;
  state.asleep = asleep;
  document.documentElement.toggleAttribute('data-asleep', asleep);
  if (!asleep) wake();
  tell(asleep ? 'asleep' : 'wake');
}

// listen reads the events in a browser. EventSource cannot send an Authorization header, so this uses fetch.
async function listen(ready) {
  for (let wait = 500, first = true; ; wait = Math.min(wait * 2, 10000)) {
    stream = new AbortController();
    try {
      const reader = (await raw('/api/events', { signal: stream.signal })).body.pipeThrough(new TextDecoderStream()).getReader();
      wait = 500;
      if (first) ready(); else refreshInfo().then(refreshSessions).then(reloadSession).catch(() => {});
      first = false;
      let rest = '';
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        const blocks = (rest + value).split('\n\n');
        rest = blocks.pop();
        for (const b of blocks) if (b.startsWith('data: ')) handle(JSON.parse(b.slice(6)));
      }
    } catch { /* the loop tries again */ }
    if (state.asleep && stream.signal.aborted) {
      await new Promise(done => { wake = done; });
      wait = 250;
      continue;
    }
    onTelemetry({ online: false, state: 'reconnecting', retry_in: Math.ceil(wait / 1000), error: 'The app itself does not answer' });
    await new Promise(done => setTimeout(done, wait));
  }
}

// ---- keys ----

function keys(e) {
  const mod = e.ctrlKey || e.metaKey, key = e.key.toLowerCase(), dialog = document.querySelector('dialog[open]');
  const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement?.tagName);
  let run = null;
  if (mod && !e.altKey) {
    run = { k: openPalette, ',': () => openSettings(), n: newSession, '/': () => $('input').focus(), j: () => shown('wire') ? toggleDock() : openDock('wire'),
      b: () => toggleRail(e.shiftKey ? 'right' : 'left'), '`': toggleDock, m: e.shiftKey && openPicker }[e.code === 'Backquote' ? '`' : key];
    if (dialog && key !== 'k' && key !== ',') run = null;
  } else if (dialog) return;
  else if (e.altKey && key === 'n') run = newSession;
  else if (key === 'escape') run = state.running ? stopRun : () => $('layout').classList.remove('show-left', 'show-right');
  else if (!typing && !e.altKey) run = { '?': showKeys, '/': () => tell('input', '/') }[key] || (hunkKey(key) ? () => {} : null);
  if (!run) return;
  e.preventDefault();
  run();
}

// ---- start ----

async function boot() {
  for (const init of [initLayout, initPicker, initChat, initComposer, initCard, initBudget, initSessions, initMemory, initMonitor, initInspect, initEngine, initIDE, initCommands, initSettings, initLab]) init();
  $('dock-clear').onclick = () => shown('wire') ? clearRequests() : clearTerm();
  addEventListener('keydown', keys);
  document.addEventListener('visibilitychange', rest);
  on('event', ev => apply(ev).catch(toast));
  await refreshInfo();
  adoptOldSettings();
  applyLook();
  if (inWindow) await bridge(handle); else await new Promise(ready => { listen(ready); });
  await refreshSessions();
  const last = localStorage.getItem('session');
  if (state.sessions.some(s => s.id === last)) await openSession(last); else tell('session');
  initDesktop();
  if (!inWindow && 'serviceWorker' in navigator && isSecureContext) navigator.serviceWorker.register('sw.js').catch(() => {});
}
guard(boot)();
