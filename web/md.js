// Minimal Markdown renderer. All text is HTML-escaped before any markup is added.
export const esc = s => String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);

function inline(s) {
  const code = [];
  s = s.replace(/\u0000/g, '').replace(/`([^`\n]+)`/g, (_, c) => `\u0000${code.push(c) - 1}\u0000`);
  s = esc(s)
    // only http(s) and mailto become links; images are shown as links so nothing loads remotely
    .replace(/!?\[([^\]\n]*)\]\(((?:https?:\/\/|mailto:)[^\s)]+)\)/g, '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>')
    .replace(/\*\*([^*\n]+)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[^*\w])\*([^*\n]+)\*/g, '$1<em>$2</em>')
    .replace(/~~([^~\n]+)~~/g, '<del>$1</del>');
  return s.replace(/\u0000(\d+)\u0000/g, (_, i) => `<code>${esc(code[i])}</code>`);
}

export function md(src) {
  const lines = String(src ?? '').replace(/\r\n?/g, '\n').split('\n');
  const out = [];
  const block = /^(\s{0,3}(```|~~~)|#{1,4}\s|\s*>|\s*([-*+]|\d+\.)\s|\s*\|)/;
  for (let i = 0; i < lines.length;) {
    const l = lines[i];
    let m;
    if ((m = l.match(/^\s{0,3}(```|~~~)\s*([\w+.-]*)/))) {
      const body = [];
      for (i++; i < lines.length && !lines[i].trimStart().startsWith(m[1]); i++) body.push(lines[i]);
      i++;
      out.push(`<div class="code"><button type="button" data-copy>Copy</button><pre><code data-lang="${esc(m[2])}">${esc(body.join('\n'))}</code></pre></div>`);
    } else if ((m = l.match(/^(#{1,4})\s+(.*)/))) {
      out.push(`<h${m[1].length}>${inline(m[2])}</h${m[1].length}>`); i++;
    } else if (/^\s*>/.test(l)) {
      const q = [];
      for (; i < lines.length && /^\s*>/.test(lines[i]); i++) q.push(lines[i].replace(/^\s*>\s?/, ''));
      out.push(`<blockquote>${q.map(inline).join('<br>')}</blockquote>`);
    } else if ((m = l.match(/^\s*([-*+]|\d+\.)\s+/))) {
      const tag = /\d/.test(m[1]) ? 'ol' : 'ul';
      const items = [];
      for (; i < lines.length && (m = lines[i].match(/^\s*(?:[-*+]|\d+\.)\s+(.*)/)); i++) items.push(`<li>${inline(m[1])}</li>`);
      out.push(`<${tag}>${items.join('')}</${tag}>`);
    } else if (/^\s*\|.*\|\s*$/.test(l)) {
      const rows = [];
      for (; i < lines.length && /^\s*\|/.test(lines[i]); i++) {
        if (/^[\s|:-]+$/.test(lines[i])) continue;
        const cells = lines[i].trim().replace(/^\||\|$/g, '').split('|');
        const t = rows.length ? 'td' : 'th';
        rows.push(`<tr>${cells.map(c => `<${t}>${inline(c.trim())}</${t}>`).join('')}</tr>`);
      }
      out.push(`<table>${rows.join('')}</table>`);
    } else if (!l.trim()) {
      i++;
    } else {
      const p = [l];
      for (i++; i < lines.length && lines[i].trim() && !block.test(lines[i]); i++) p.push(lines[i]);
      out.push(`<p>${p.map(inline).join('<br>')}</p>`);
    }
  }
  return out.join('');
}

// splitThink separates <think> blocks (closed or still streaming) from the answer.
export function splitThink(content) {
  let think = '';
  let text = String(content ?? '').replace(/<think>([\s\S]*?)(<\/think>|$)/g, (_, t) => { think += t; return ''; });
  const close = text.indexOf('</think>'); // templates that open the tag in the prompt
  if (close >= 0) { think += text.slice(0, close); text = text.slice(close + 8); }
  return { think: think.trim(), text: text.trimStart() };
}

// stableCut is how much of a still-streaming text can no longer change: everything
// up to the last blank line that is not inside an open code fence.
export function stableCut(src) {
  let cut = 0, pos = 0, fence = '';
  for (const line of src.split('\n')) {
    const end = pos + line.length + 1;
    const mark = line.match(/^\s{0,3}(```|~~~)/)?.[1];
    if (fence) { if (line.trimStart().startsWith(fence)) fence = ''; }
    else if (mark) fence = mark;
    else if (!line.trim() && end <= src.length) cut = end;
    pos = end;
  }
  return cut;
}
