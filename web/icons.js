// Monochrome 16px stroke icons, inline so nothing is fetched.
const PATHS = {
  copy: 'M5 2.5h7.5v7.5M3 6h6.5v7.5H3z',
  edit: 'M10.5 3.5l2 2L6.2 11.8 3.5 12.5l.7-2.7z',
  regen: 'M13 8a5 5 0 1 1-1.6-3.67M11.4 2.5v2.1h2.1',
  cont: 'M3 8h9.5M9 4.5 12.5 8 9 11.5',
  fork: 'M5.25 4a1.25 1.25 0 1 1-2.5 0a1.25 1.25 0 1 1 2.5 0M5.25 12a1.25 1.25 0 1 1-2.5 0a1.25 1.25 0 1 1 2.5 0M13.25 5a1.25 1.25 0 1 1-2.5 0a1.25 1.25 0 1 1 2.5 0M4 5.25v5.5M12 6.25c0 3.5-8 2.5-8 4.5',
  prev: 'M9.5 4 5.5 8l4 4',
  next: 'M6.5 4l4 4-4 4',
  more: 'M3.5 8h.01M8 8h.01M12.5 8h.01',
  close: 'M4.5 4.5l7 7M11.5 4.5l-7 7',
  check: 'M3.5 8.5l3 3 6-7',
  warn: 'M8 2.8l5.8 10.2H2.2zM8 6.8v2.7M8 11.4h.01',
  pin: 'M6 2.5h4l-.6 4 2.1 2.2h-7l2.1-2.2zM8 8.7v4.8',
  flag: 'M4 13.5v-11h7.5l-2 3 2 3H4',
  undo: 'M3 6.5h6.5a3.5 3.5 0 0 1 0 7H6M5.5 4 3 6.5 5.5 9',
  chat: 'M2.5 3.5h11v7.5H7l-3 2.5V11H2.5z',
  stop: 'M4.5 4.5h7v7h-7z',
  folder: 'M2 4.5v8h12v-7H7.5L6 3.5H2z',
};

export function icon(name) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', '0 0 16 16');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS('http://www.w3.org/2000/svg', 'path');
  path.setAttribute('d', PATHS[name]);
  svg.append(path);
  return svg;
}
