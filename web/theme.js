// Runs before the first paint, so a light theme never flashes dark. The settings live in prefs.json; this keeps a copy.
(() => {
  const light = matchMedia('(prefers-color-scheme: light)');
  let look = {};
  try { look = JSON.parse(localStorage.getItem('look')) || {}; } catch { /* first start */ }
  const apply = () => {
    const root = document.documentElement;
    const theme = look.theme === 'system' ? (light.matches ? 'light' : 'dark') : look.theme === 'light' ? 'light' : 'dark';
    Object.assign(root.dataset, { theme, accent: look.accent || 'blue', contrast: look.contrast || 'normal', density: look.density || 'comfortable', font: look.font || 'system' });
    root.style.setProperty('--chat', (Number(look.size) || 14) + 'px');
    document.querySelector('meta[name=theme-color]').content = theme === 'light' ? '#ffffff' : '#000000';
    window.dispatchEvent(new CustomEvent('look', { detail: theme }));
  };
  window.setLook = next => {
    look = next;
    localStorage.setItem('look', JSON.stringify(next));
    apply();
  };
  light.addEventListener('change', apply);
  apply();
})();
