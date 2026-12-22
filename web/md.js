// Minimal Markdown renderer. All text is HTML-escaped before any markup is added.
import { esc, Highlighter } from './code.js';
export { esc };

export const codeLook = { nums: false, wrap: false }; // how code blocks start out; set from the settings

const HUGE = 10000; // characters in one line; the patterns below would take too long on more

function inline(s) {
  if (s.length > HUGE) return esc(s);
  const kept = []; // finished pieces that later rules must not touch
  const keep = html => `\u0000${kept.push(html) - 1}\u0000`;
  const link = (url, text) => keep(`<a href="${url}" target="_blank" rel="noopener noreferrer">${text}</a>`);
  s = s.replace(/\u0000/g, '').replace(/(`{1,2})(?!`)(.+?)\1(?!`)/g, (_, t, c) => keep(`<code>${esc(c)}</code>`));
  s = esc(s)
    // only http(s) and mailto become links; images are shown as links so nothing loads remotely
    .replace(/!?\[([^\]\n]*)\]\(((?:https?:\/\/|mailto:)[^\s)\u0000]+)\)/g, (_, text, url) => link(url, text || url))
    .replace(/\bhttps?:\/\/(?:(?!&(?:quot|#39|lt|gt);)[^\s\u0000])*(?:(?!&(?:quot|#39|lt|gt);)[^\s\u0000.,;:!?)\]*])/g, url => link(url, url))
    .replace(/\*\*(?=\S)([^\n]+?)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[^*\w])\*(?=\S)([^*\n]+)\*/g, '$1<em>$2</em>')
    .replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
  for (let i = 0; i < 3 && s.includes('\u0000'); i++) s = s.replace(/\u0000(\d+)\u0000/g, (_, n) => kept[n] ?? ''); // code can sit inside a link text
  return s;
}

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^\s`]*)[^`]*$/;
const HEAD = /^ {0,3}(#{1,6})\s+(.*)/;
const RULE = /^ {0,3}([-*_])(\s*\1){2,}\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])(\s+|$)/;
const DEEPER = /^(\s{2,}|\t)/;
const BREAKS = /^\s{0,3}(`{3}|~{3}|#{1,6}\s|>|[-*+]\s|1[.)]\s|\|)/; // ends a paragraph without a blank line

// fenced follows a code fence through lines: it returns the marker while one is open.
function fenced(line, open) {
  const mark = line.trim().match(/^(`{3,}|~{3,})(.*)$/);
  if (!open) return mark && !mark[2].includes('`') ? mark[1] : '';
  return mark && !mark[2] && mark[1][0] === open[0] && mark[1].length >= open.length ? '' : open;
}

function joins(cur, line) {
  switch (cur.type) {
    case 'list': return cur.gap ? DEEPER.test(line) : DEEPER.test(line) || ITEM.test(line) && !RULE.test(line);
    case 'quote': return /^ {0,3}>/.test(line);
    case 'table': return /^\s*\|/.test(line);
    case 'p': return !BREAKS.test(line) && !RULE.test(line);
  }
  return false;
}

// blocks cuts a text into its top-level blocks. What follows can change at most the last two of them, which is
// what lets a stream leave the others alone.
export function blocks(src) {
  const out = [];
  let cur = null, pos = 0;
  for (const line of src.split('\n')) {
    const start = pos;
    pos += line.length + 1;
    if (cur?.open) { // inside a code fence, at the top level or in a list item
      cur.open = fenced(line, cur.open);
      if (cur.open || cur.type === 'list') cur.lines.push(line);
      continue;
    }
    if (!line.trim()) {
      if (cur?.type === 'list') cur.gap = true; else cur = null;
      continue;
    }
    if (cur && joins(cur, line)) {
      if (cur.gap) { cur.lines.push(''); cur.gap = false; }
      if (cur.type === 'list') cur.open = fenced(line.replace(ITEM, ''), '');
      cur.lines.push(line);
      continue;
    }
    let m;
    cur = { type: 'p', start, lines: [line], open: '' };
    if ((m = line.match(FENCE))) Object.assign(cur, { type: 'code', open: m[1], lang: m[2], lines: [] });
    else if ((m = line.match(HEAD))) Object.assign(cur, { type: 'head', level: m[1].length, lines: [m[2].replace(/\s#+\s*$/, '')] });
    else if (RULE.test(line)) cur.type = 'rule';
    else if (/^ {0,3}>/.test(line)) cur.type = 'quote';
    else if (ITEM.test(line)) { cur.type = 'list'; cur.open = fenced(line.replace(ITEM, ''), ''); }
    else if (/^\s*\|.*\|\s*$/.test(line)) cur.type = 'table';
    out.push(cur);
  }
  return out;
}

export function codeShell(lang) {
  const button = (what, label, on) => `<button type="button" data-code="${what}" aria-pressed="${on}">${label}</button>`;
  return `<div class="code${codeLook.nums ? ' nums' : ''}${codeLook.wrap ? ' wrap' : ''}"><header><span>${esc(lang || 'text')}</span>${button('nums', 'Lines', codeLook.nums)}${button('wrap', 'Wrap', codeLook.wrap)}<button type="button" data-copy>Copy</button></header><pre><code data-lang="${esc(lang)}"></code></pre></div>`;
}

const DEEP = 8; // nesting beyond this is shown as plain text
const lead = l => l.length - l.trimStart().length;

function list(lines, depth) {
  const [, base, mark] = lines[0].match(ITEM);
  const items = [];
  let open = '';
  for (const l of lines) {
    const m = !open && l.match(ITEM);
    if (m && m[1].length < base.length + 2) {
      const pad = m[1].length + m[2].length + Math.min(4, Math.max(1, m[3].length));
      items.push({ first: l.slice(pad), pad, rest: [] });
      open = fenced(l.slice(pad), '');
    } else {
      items.at(-1).rest.push(l);
      open = fenced(l.replace(ITEM, ''), open);
    }
  }
  const html = items.map(({ first, pad, rest }) => {
    const cut = rest.reduce((n, l) => l.trim() ? Math.min(n, lead(l)) : n, pad); // the same for all lines, so deeper lists stay deeper
    const [head, ...more] = blocks([first, ...rest.map(l => l.slice(cut))].join('\n'));
    if (head?.type !== 'p') return `<li>${(head ? [head, ...more] : []).map(b => render(b, depth + 1)).join('')}</li>`;
    const box = head.lines[0].match(/^\[([ xX])\]\s+/);
    if (box) head.lines[0] = head.lines[0].slice(box[0].length);
    return `<li>${box ? `<input type="checkbox" disabled${box[1] === ' ' ? '' : ' checked'}> ` : ''}${head.lines.map(inline).join('<br>')}${more.map(b => render(b, depth + 1)).join('')}</li>`;
  }).join('');
  return /\d/.test(mark) ? `<ol start="${parseInt(mark, 10)}">${html}</ol>` : `<ul>${html}</ul>`;
}

function table(lines) {
  const cells = l => l.trim().replace(/^\||\|$/g, '').split(/(?<!\\)\|/).map(c => c.trim().replace(/\\\|/g, '|'));
  const isRule = l => /^[\s|:-]+$/.test(l) && l.includes('-');
  const rule = lines.find(isRule);
  const align = rule ? cells(rule).map(c => /^:.*:$/.test(c) ? ' class="mid"' : /:$/.test(c) ? ' class="end"' : '') : [];
  const rows = lines.filter(l => !isRule(l)).map((l, i) => `<tr>${cells(l).map((c, j) => `<${i ? 'td' : 'th'}${align[j] || ''}>${inline(c)}</${i ? 'td' : 'th'}>`).join('')}</tr>`);
  return `<div class="table"><table>${rows.join('')}</table></div>`;
}

// render returns exactly one element for a block.
export function render(b, depth = 0) {
  if (depth <= DEEP) {
    switch (b.type) {
      case 'code': {
        const hl = new Highlighter(b.lang);
        return codeShell(b.lang).replace('</code>', () => b.lines.map(l => hl.line(l)).join('') + '</code>');
      }
      case 'head': return `<h${b.level}>${inline(b.lines[0])}</h${b.level}>`;
      case 'rule': return '<hr>';
      case 'table': return table(b.lines);
      case 'quote': return `<blockquote>${blocks(b.lines.map(l => l.replace(/^ {0,3}>\s?/, '')).join('\n')).map(x => render(x, depth + 1)).join('')}</blockquote>`;
      case 'list': return list(b.lines, depth);
    }
  }
  return `<p>${b.lines.map(inline).join('<br>')}</p>`;
}

const lf = src => String(src ?? '').replace(/\r\n?/g, '\n');

export const codeBlock = (lang, src) => render({ type: 'code', lang, lines: lf(src).replace(/\n$/, '').split('\n') });

export const md = src => blocks(lf(src)).map(b => render(b)).join('');

// plain is the text without its markup, for the clipboard and for reading aloud.
export function plain(src) {
  return blocks(lf(src)).map(b => b.type === 'code' ? b.lines.join('\n') : b.type === 'rule' ? '' : b.lines.map(l => l
    .replace(/^\s*>\s?/, '').replace(/!?\[([^\]]*)\]\([^)]*\)/g, '$1').replace(/(\*\*|~~|`)/g, '')).join('\n')).join('\n\n');
}

// splitThink separates reasoning written into the text from the answer. A block that never closed is all reasoning.
export function splitThink(content) {
  const s = String(content ?? '');
  const open = s.match(/^\s*<think>/);
  if (open) {
    const end = s.indexOf('</think>', open[0].length);
    return end < 0 ? { think: s.slice(open[0].length).trim(), text: '' } : { think: s.slice(open[0].length, end).trim(), text: s.slice(end + 8).replace(/^[\r\n]+/, '') };
  }
  const lone = s.includes('</think>') && s.match(/^\s*<\/think>\s*$/m); // chat templates that open the tag in the prompt
  if (lone) return { think: s.slice(0, lone.index).trim(), text: s.slice(lone.index + lone[0].length).replace(/^[\r\n]+/, '') };
  return { think: '', text: s };
}
