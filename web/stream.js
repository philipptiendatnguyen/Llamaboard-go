// A Markdown text that is still being written.
import { blocks, render, codeShell } from './md.js';
import { Highlighter } from './code.js';

const element = html => {
  const t = document.createElement('template');
  t.innerHTML = html; // render() and codeShell() escape everything
  return t.content.firstElementChild;
};

// A code block gets its new lines appended; the lines already there are never touched again.
function growing(first) {
  const node = element(codeShell(first.lang));
  const hl = new Highlighter(first.lang);
  const tail = document.createElement('span'); // the line being written
  tail.className = 'ln';
  node.querySelector('code').append(tail);
  let done = 0;
  const grow = b => {
    if (b.type !== 'code' || b.lang !== first.lang || b.lines.length < done) return false;
    const n = b.open ? Math.max(done, b.lines.length - 1) : b.lines.length;
    let html = '';
    for (; done < n; done++) html += hl.line(b.lines[done]);
    if (html) tail.insertAdjacentHTML('beforebegin', html);
    tail.hidden = !b.open;
    tail.textContent = b.lines[n] || '';
    return true;
  };
  grow(first);
  return { node, grow };
}

const keyOf = b => b.type === 'code' ? `${b.lang} ${b.open} ${b.lines.length} ${b.lines.at(-1)}` : `${b.type} ${b.lines.join('\n')}`;

// LiveText shows a growing text in a box. Only its last two blocks can still change, so the rest stays as it is.
export class LiveText {
  constructor(box) {
    this.box = box;
    this.base = 0; // everything before this offset is final
    this.parts = [];
  }

  set(src) {
    const list = blocks(src.slice(this.base));
    list.forEach((b, i) => {
      const old = this.parts[i], key = keyOf(b);
      if (old?.key === key) return;
      if (old?.grow?.(b)) { old.key = key; return; }
      const next = b.type === 'code' ? growing(b) : { node: element(render(b)) };
      if (old) old.node.replaceWith(next.node); else this.box.append(next.node);
      this.parts[i] = { ...next, key };
    });
    for (const p of this.parts.splice(list.length)) p.node.remove();
    if (list.length > 2) {
      this.parts.splice(0, list.length - 2);
      this.base += list.at(-2).start;
    }
  }
}
