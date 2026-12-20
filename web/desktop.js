// Native window glue: event bridge, launch status, setup panel, folder dialogs.
import { $, api, guard, refreshState } from './app.js';
import { loadTree } from './ide.js';

export const inWindow = location.protocol === 'wails:' || location.hostname === 'wails.localhost';

export async function bridge(handle) {
  const { Events } = await import('/wails/runtime.js');
  Events.On('llamaboard', e => JSON.parse(Array.isArray(e.data) ? e.data[0] : e.data).forEach(handle));
}

export function onLaunch(st) {
  $('t-launch').textContent = st.phase === 'ready' ? '' : st.message;
  $('t-launch').title = st.message;
  $('setup').hidden = st.phase !== 'setup';
  $('setup-msg').textContent = st.message;
  if (st.phase === 'ready') refreshState().catch(() => {});
}

const connect = body => api('/api/launch', body);

export const initDesktop = guard(async () => {
  const { desktop, status } = await api('/api/launch');
  const pick = async kind => (await api('/api/pick', { kind })).path;
  $('pick-bin').hidden = $('pick-dir').hidden = $('open-folder').hidden = !desktop;
  $('pick-bin').onclick = guard(async () => { const p = await pick('file'); if (p) await connect({ binary: p }); });
  $('pick-dir').onclick = guard(async () => { const p = await pick('dir'); if (p) await connect({ dir: p }); });
  $('setup-form').onsubmit = guard(async e => { e.preventDefault(); await connect({ url: $('setup-url').value.trim() }); });
  $('setup-retry').onclick = guard(() => connect({}));
  $('get-llama').onclick = guard(async () => {
    const url = 'https://github.com/ggml-org/llama.cpp/releases';
    if (desktop) await api('/api/open', { url }); else window.open(url, '_blank', 'noopener');
  });
  $('open-folder').onclick = guard(async () => {
    if (!await pick('project')) return;
    localStorage.removeItem('session');
    location.reload();
  });
  if (status.phase) onLaunch(status);
});

// Links never open a webview popup: https goes to the system browser, anything else is refused.
if (inWindow) document.addEventListener('click', e => {
  const a = e.target.closest?.('a[href]');
  if (!a || a.protocol === 'blob:' || a.origin === location.origin) return;
  e.preventDefault();
  guard(() => api('/api/open', { url: a.href }))();
}, true);
