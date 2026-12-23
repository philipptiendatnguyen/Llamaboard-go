// Caches the static shell only. API and model traffic is never intercepted or stored.
const CACHE = 'llamaboard-1.3.0';
const SHELL = ['./', 'index.html', 'style.css', 'access.js', 'app.js', 'board.js', 'budget.js', 'card.js', 'chat.js', 'code.js', 'commands.js', 'composer.js', 'connect.js', 'core.js', 'desktop.js', 'engine.js', 'env.js', 'icons.js', 'ide.js', 'inspect.js', 'lab.js',
  'layout.js', 'md.js', 'memory.js', 'monitor.js', 'picker.js', 'prefs.js', 'repos.js', 'sessions.js', 'settings.js', 'stats.js', 'stream.js', 'theme.js', 'voice.js', 'work.js', 'manifest.json', 'icon.svg'];

self.addEventListener('install', e => e.waitUntil(caches.open(CACHE).then(c => c.addAll(SHELL)).then(() => self.skipWaiting())));
self.addEventListener('activate', e => e.waitUntil(caches.keys().then(ks => Promise.all(ks.filter(k => k !== CACHE).map(k => caches.delete(k)))).then(() => clients.claim())));
self.addEventListener('fetch', e => {
  const u = new URL(e.request.url);
  if (e.request.method !== 'GET' || u.origin !== location.origin || u.pathname.startsWith('/api/') || u.pathname.startsWith('/llm/')) return;
  e.respondWith(fetch(e.request).then(r => {
    if (r.ok) { const copy = r.clone(); caches.open(CACHE).then(c => c.put(e.request, copy)); }
    return r;
  }).catch(() => caches.match(e.request, { ignoreSearch: true })));
});
