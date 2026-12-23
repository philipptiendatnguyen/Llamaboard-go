// The frame around everything: side rails, tabs, the panel at the bottom, splitters and swipes.
import { $, tell } from './core.js';
import { openPop, menuItem } from './picker.js';

const layout = $('layout'), narrow = matchMedia('(max-width:800px)');
const nav = group => document.querySelector(`.tabs[data-group="${group}"]`);
const chosen = group => nav(group)?.querySelector('[aria-selected=true]').dataset.tab || group;

// The rails open the way they were left.
const remember = () => localStorage.setItem('rails', JSON.stringify({ left: !layout.classList.contains('no-left'), right: !layout.classList.contains('no-right'), tab: chosen('right') }));

export function showTab(group, name) {
  for (const b of nav(group).querySelectorAll('[data-tab]')) {
    b.setAttribute('aria-selected', String(b.dataset.tab === name));
    b.tabIndex = b.dataset.tab === name ? 0 : -1;
  }
  for (const p of nav(group).parentElement.querySelectorAll(':scope>[data-pane]')) p.hidden = p.dataset.pane !== name;
  if (group === 'right') remember();
  tell('tab', name);
}

export function toggleRail(side, force) {
  let open;
  if (narrow.matches) {
    open = layout.classList.toggle('show-' + side, force);
    if (open) layout.classList.remove(side === 'left' ? 'show-right' : 'show-left');
  } else {
    open = !layout.classList.toggle('no-' + side, force === undefined ? undefined : !force);
    remember();
  }
  if (open) tell('tab', chosen(side));
}

export function openRight(name) { toggleRail('right', true); showTab('right', name); }

export function openDock(name) { $('dock').hidden = false; showTab('dock', name); }

let closed = false; // the user closed the panel, so it does not open by itself again
export const offerDock = name => { if (!closed && $('dock').hidden) openDock(name); };

export function toggleDock() {
  closed = $('dock').hidden = !$('dock').hidden;
  if (closed) return $('input').focus();
  tell('tab', chosen('dock'));
  if (chosen('dock') === 'term') $('termcmd').focus();
}

// shown tells whether a panel can be seen, so hidden ones ask for nothing. It runs with every event, so it must not
// ask the browser for a position: that would lay out the whole page again.
export const shown = id => {
  const n = $(id), side = n.closest('aside')?.id;
  return !n.closest('[hidden]') && (!side || layout.classList.contains(narrow.matches ? 'show-' + side : 'no-' + side) === narrow.matches);
};

function splitters() {
  const root = document.documentElement.style, widths = JSON.parse(localStorage.getItem('widths') || '{}');
  for (const [k, v] of Object.entries(widths)) root.setProperty(k, v + 'px');
  for (const split of document.querySelectorAll('.split')) {
    const side = split.dataset.split, prop = side === 'left' ? '--lw' : '--rw';
    const set = px => {
      widths[prop] = Math.round(Math.max(180, Math.min(innerWidth * 0.5, px)));
      root.setProperty(prop, widths[prop] + 'px');
    };
    const save = () => localStorage.setItem('widths', JSON.stringify(widths));
    split.onpointerdown = e => {
      split.setPointerCapture(e.pointerId);
      split.onpointermove = m => set(side === 'left' ? m.clientX : innerWidth - m.clientX);
      split.onpointerup = split.onpointercancel = () => { split.onpointermove = null; save(); };
    };
    split.onkeydown = e => {
      const d = { ArrowLeft: -16, ArrowRight: 16 }[e.key];
      if (!d) return;
      set($(side).offsetWidth + (side === 'left' ? d : -d));
      save();
    };
  }
}

function swipes() {
  let x = null, y = 0;
  addEventListener('touchstart', e => { x = e.target.closest('pre,table,canvas,.tabs,.seg,input') ? null : e.touches[0].clientX; y = e.touches[0].clientY; }, { passive: true });
  addEventListener('touchend', e => {
    if (x === null || !narrow.matches) return;
    const dx = e.changedTouches[0].clientX - x, open = side => layout.classList.contains('show-' + side);
    if (Math.abs(dx) < 70 || Math.abs(e.changedTouches[0].clientY - y) > Math.abs(dx) / 2) return;
    const [here, there] = dx > 0 ? ['left', 'right'] : ['right', 'left'];
    toggleRail(open(there) ? there : here, !open(there));
  }, { passive: true });
}

export function initLayout() {
  $('more-tabs').onclick = () => openPop($('more-tabs'), 'More panels', [...nav('right').querySelectorAll('.extra')].map(b => menuItem(b.textContent, () => showTab('right', b.dataset.tab))), 180);
  $('btn-dock').onclick = toggleDock;
  $('tg-left').onclick = () => toggleRail('left');
  $('tg-right').onclick = () => toggleRail('right');
  $('dock-close').onclick = toggleDock;
  for (const n of document.querySelectorAll('.tabs')) {
    n.addEventListener('click', e => { if (e.target.dataset.tab) showTab(n.dataset.group, e.target.dataset.tab); });
    n.addEventListener('keydown', e => {
      const step = { ArrowRight: 1, ArrowLeft: -1 }[e.key], all = [...n.querySelectorAll('[data-tab]')], i = all.indexOf(e.target);
      if (!step || i < 0) return;
      const next = all[(i + step + all.length) % all.length];
      next.focus();
      next.click();
    });
    for (const b of n.querySelectorAll('[data-tab]')) b.tabIndex = b.ariaSelected === 'true' ? 0 : -1;
  }
  // on a phone a tap beside an open rail closes it
  $('center').addEventListener('pointerdown', () => layout.classList.remove('show-left', 'show-right'));
  splitters();
  swipes();
  const was = JSON.parse(localStorage.getItem('rails') || '{}');
  for (const side of ['left', 'right']) layout.classList.toggle('no-' + side, was[side] === false);
  if (was.tab && nav('right').querySelector(`[data-tab="${was.tab}"]`)) showTab('right', was.tab);
}
