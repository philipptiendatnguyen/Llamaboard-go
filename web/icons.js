// Monochrome 16px stroke icons, inline so nothing is fetched.
const PATHS = {
  copy: 'M5 2.5h7.5v7.5M3 6h6.5v7.5H3z',
  edit: 'M10.5 3.5l2 2L6.2 11.8 3.5 12.5l.7-2.7z',
  regen: 'M13 8a5 5 0 1 1-1.6-3.67M11.4 2.5v2.1h2.1',
  cont: 'M3 8h9.5M9 4.5 12.5 8 9 11.5',
  fork: 'M5.25 4a1.25 1.25 0 1 1-2.5 0a1.25 1.25 0 1 1 2.5 0M5.25 12a1.25 1.25 0 1 1-2.5 0a1.25 1.25 0 1 1 2.5 0M13.25 5a1.25 1.25 0 1 1-2.5 0a1.25 1.25 0 1 1 2.5 0M4 5.25v5.5M12 6.25c0 3.5-8 2.5-8 4.5',
  export: 'M3 9.5v3a1 1 0 0 0 1 1h8a1 1 0 0 0 1-1v-3M8 10V2.5M5.5 5 8 2.5 10.5 5',
  trash: 'M2.5 4.5h11M6.5 4.5V3a.5.5 0 0 1 .5-.5h2a.5.5 0 0 1 .5.5v1.5M4 4.5l.7 8.2a1 1 0 0 0 1 .8h4.6a1 1 0 0 0 1-.8L12 4.5M6.5 7v4M9.5 7v4',
  chip: 'M4.5 4.5h7v7h-7zM6.5 2.5v2M9.5 2.5v2M6.5 11.5v2M9.5 11.5v2M2.5 6.5h2M2.5 9.5h2M11.5 6.5h2M11.5 9.5h2',
  prev: 'M9.5 4 5.5 8l4 4',
  next: 'M6.5 4l4 4-4 4',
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
