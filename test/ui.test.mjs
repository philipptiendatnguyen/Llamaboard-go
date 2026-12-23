// Tests for the parts of the page that need no browser. Run with: node --test
import test from 'node:test';
import assert from 'node:assert/strict';
import { md, blocks, splitThink, plain } from '../web/md.js';
import { Highlighter, esc } from '../web/code.js';
import * as stats from '../web/stats.js';
import { rowsOf, deeds, deed, holds } from '../web/work.js';

// ---- a document just big enough for LiveText: nodes are strings, a code block has a list of lines ----
class Node {
  constructor(html = '') { this.html = html; this.kids = []; this.className = ''; this.hidden = false; this.text = ''; }
  get outer() {
    if (this.className) return this.hidden || !this.text ? '' : `<span class="${this.className}">${esc(this.text)}\n</span>`;
    const inner = this.kids.map(k => k.outer ?? k).join('');
    return this.html ? this.html.replace('</code>', () => inner + '</code>') : inner;
  }
  set innerHTML(html) { this.content = { firstElementChild: new Node(html) }; }
  set textContent(t) { this.text = t; }
  querySelector() { return { append: n => { n.parent = this; this.kids.push(n); } }; }
  append(n) { n.parent = this; this.kids.push(n); }
  insertAdjacentHTML(_, html) { this.parent.kids.splice(this.parent.kids.indexOf(this), 0, html); }
  replaceWith(n) { n.parent = this.parent; this.parent.kids[this.parent.kids.indexOf(this)] = n; }
  remove() { this.parent.kids.splice(this.parent.kids.indexOf(this), 1); }
}
globalThis.document = { createElement: () => new Node() };
const { LiveText } = await import('../web/stream.js');

const SAMPLE = `# Title

A paragraph with **bold**, *em* and \`code\`.
Second line, 3 * 4 * 5.

1. first
2. second
   - nested a
   - nested b
     deeper text

   \`\`\`js
   const a = "x"; // note

- not an item
   \`\`\`
3. third

- [ ] open
- [x] done

| a | b |
|---|--:|
| 1 | \`x\` |

> quote
> - inside

\`\`\`python
def f():
    """doc
    more"""
    return 1  # one
\`\`\`
---
Last \`\`\`not a fence\`\`\` line https://example.com/a?b=1.

\`\`\`
open block
`;

const words = html => html.replace(/<[^>]*>/g, '').replace(/\s+/g, ' ').trim();

test('a stream shows the same as the finished text, whatever the chunks', () => {
  for (const step of [1, 3, 7, 50, 5000]) {
    const box = new Node(), live = new LiveText(box);
    for (let i = step; i < SAMPLE.length + step; i += step) {
      const sofar = SAMPLE.slice(0, i);
      live.set(sofar);
      assert.equal(words(box.outer), words(md(sofar)), `step ${step}, after ${JSON.stringify(sofar.slice(-20))}`);
    }
    assert.equal(box.outer.replace(/<span class="ln">\n<\/span>/g, ''), md(SAMPLE).replace(/<span class="ln">\n<\/span>/g, ''), `step ${step}`);
    assert.ok(live.parts.length <= 2 && live.base > SAMPLE.length - 120, `${live.parts.length} parts, ${live.base} of ${SAMPLE.length} done; ` + 'finished blocks must be left alone');
  }
});

test('markdown', () => {
  const has = (src, ...parts) => { const h = md(src); for (const p of parts) assert.ok(h.includes(p), `${p}\nnot in ${h}`); };
  has('1. a\n2. b\n   - c\n     - d\n3. e', '<ol start="1"><li>a</li><li>b<ul><li>c<ul><li>d</li></ul></li></ul></li><li>e</li></ol>');
  has('1. a\n\n2. b', '<ol start="1"><li>a</li></ol><ol start="2"><li>b</li></ol>');
  has('- [x] y\n- [ ] n', '<input type="checkbox" disabled checked> y', '<input type="checkbox" disabled> n');
  has('| a | b |\n|:-:|--:|\n| x \\| y | `|` |', '<th class="mid">a</th>', '<td class="mid">x | y</td>');
  has('a\n---\nb', '<p>a</p><hr><p>b</p>');
  has('see https://a.example/x_(1).', '<a href="https://a.example/x_(1" target="_blank"');
  has('[`k`](https://a.example)', '><code>k</code></a>');
  has('***x*** 2 * 3 * 4', '<strong>', '2 * 3 * 4');
  assert.equal(md('snake_case_name and __init__'), '<p>snake_case_name and __init__</p>');
  assert.equal(plain('**a** [b](https://c.example)\n\n```js\nx\n```'), 'a b\n\nx');
  assert.equal(blocks('x\n\n\ny').length, 2);
});

test('nothing in a reply becomes markup', () => {
  const evil = ['<img src=x onerror=alert(1)>', '<script>alert(1)</script>', '[x](javascript:alert(1))', '![x](data:text/html,<script>1</script>)',
    '[a](https://x.example/"onmouseover="alert(1))', '```"><script>alert(1)</script>\n</code></pre><script>\n```', '`<b>`', '| <i>x</i> | </table><script> |',
    '> <svg onload=alert(1)>', '- <a href="javascript:1">x</a>', '# <style>*{}</style>', '<think><img src=x onerror=1></think>', 'https://x.example/<script>',
    '\u00000\u0000 `<b>` \u00001\u0000', '[<img src=x>](https://x.example)', '```html\n<!-- <script> -->\n<a href="x" onclick=\'y\'>\n```', '```css\na{b:url("</style><script>")}\n```'];
  const known = /^<(\/?(p|h[1-6]|ul|ol|li|blockquote|table|tr|td|th|div|header|span|pre|code|strong|em|del|a|button|br|hr|input)\b[^<>]*)>$/;
  for (const e of [...evil, evil.join('\n'), evil.join('\n\n')]) {
    const html = md(e);
    for (const tag of html.match(/<[^>]*>/g) || []) {
      assert.match(tag, known, `${tag} from ${e}`);
      assert.doesNotMatch(tag, /\s(on\w+|style|src|srcdoc)\s*=/i, `${tag} from ${e}`);
      const href = tag.match(/href="([^"]*)"/);
      if (href) assert.match(href[1], /^(https?:\/\/|mailto:)/);
    }
    assert.doesNotMatch(html.replace(/<[^>]*>/g, ''), /[<>]/, e);
  }
});

test('hostile input stays fast', () => {
  const t0 = performance.now();
  for (const s of ['`'.repeat(50000), '**a '.repeat(20000), '> '.repeat(5000) + 'x', '- '.repeat(5000) + 'x', '['.repeat(50000), '| '.repeat(30000) + '|', 'https://'.repeat(5000), '"'.repeat(60000)]) {
    md(s);
    md('```js\n' + s + '\n```');
  }
  const ms = performance.now() - t0;
  assert.ok(ms < 4000, `${ms} ms`);
});

test('highlighter keeps the text and its state', () => {
  const run = (lang, ...lines) => { const h = new Highlighter(lang); return lines.map(l => h.line(l)); };
  const text = html => html.join('').replace(/<[^>]*>/g, '').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&quot;/g, '"').replace(/&#39;/g, "'").replace(/&amp;/g, '&');
  for (const lang of ['js', 'go', 'py', 'rust', 'c++', 'bash', 'sql', 'json', 'yaml', 'html', 'css', 'diff', 'nonsense', 'constructor', '']) {
    const lines = SAMPLE.split('\n').concat('a /* b', 'c */ d "e', `x = '''y`, "z''' 0x1F", '<!-- <p a="b">', '--> <b c=\'d\'>', '$HOME ${x} # c', '`t', '${u}` v');
    assert.equal(text(run(lang, ...lines)), lines.join('\n') + '\n', lang);
  }
  assert.match(run('js', '/* a', 'b */ return 1')[1], /class="c">b \*\/<\/span> <span class="k">return<\/span> <span class="n">1</);
  assert.match(run('py', 's = """a', 'b""" # c')[1], /class="s">b&quot;&quot;&quot;<\/span> <span class="c"># c</);
  assert.match(run('json', '{"a": "b", "c": true}')[0], /class="k">&quot;a&quot;<\/span>: <span class="s">&quot;b&quot;/);
  assert.match(run('diff', '+x')[0], /class="add"/);
});

test('reasoning in the text', () => {
  assert.deepEqual(splitThink('\n<think>\na\n</think>\n\nb'), { think: 'a', text: 'b' });
  assert.deepEqual(splitThink('<think>a'), { think: 'a', text: '' });
  assert.deepEqual(splitThink('a\n</think>\nb'), { think: 'a', text: 'b' });
  assert.deepEqual(splitThink('The <think> tag and `</think>` too'), { think: '', text: 'The <think> tag and `</think>` too' });
});

test('numbers', () => {
  const st = (p, c, g, ms, cost) => ({ role: 'assistant', stats: { prompt_n: p, cache_n: c, gen_n: g, elapsed_ms: ms, cost } });
  const t = stats.totals([{ role: 'user' }, st(100, 50, 10, 2000, .5), { role: 'user', auto: true }, st(0, 150, 40, 4000), { role: 'tool' }, { role: 'user' }]);
  assert.deepEqual([t.turns, t.prompt, t.cached, t.gen, t.total, t.ms, t.cost], [2, 300, 200, 50, 350, 6000, .5]);
  assert.deepEqual([0, 9999, 12345, 999499, 999500, 27.4e6].map(stats.count), ['0', '9,999', '12.3K', '999K', '1M', '27.4M']);
  assert.deepEqual([79, 80, 95, 0].map(n => stats.context(n, 100).level), ['', 'warn', 'err', '']);
  assert.equal(stats.context(10, 0).pct, null);
  assert.equal(stats.savedShare(30, 70), 30);
  assert.deepEqual([900, 59999, 61000, 7500000].map(stats.duration), ['900 ms', '60.0s', '1m 1s', '2h 5m']);
  assert.deepEqual([0, .00123, 21.217].map(stats.money), ['$0', '$0.0012', '$21.22']);
  assert.equal(stats.shortModel('C:\\m\\Qwen2.5-Coder-3B-Instruct-heretic.i1-Q4_K_M.gguf'), 'Qwen2.5-Coder 3B');
  assert.equal(stats.shortModel('gpt-x'), 'gpt-x');
  assert.deepEqual([stats.tokens({ prompt_n: 30, cache_n: 70, gen_n: 1 }).cache, stats.tokens({ prompt_n: 30, cache_n: 0, gen_n: 1 }).cache, stats.tokens({ prompt_n: 30, cache_n: 0, gen_n: 1, source: 'client' }).cache], [70, 0, null]); // a server without timings says nothing about its cache
  assert.deepEqual([0, .4, 1.6].map(stats.delay), ['< 1 ms', '< 1 ms', '2 ms']);
  assert.deepEqual(['{"path":"a.go","content":"x"}', '{"todos":[1,2]}', '{"x":1}', '{"pa', 'null'].map(stats.gist), ['a.go', '2 steps', '{"x":1}', '{"pa', 'null']);
  const r = new stats.Ring(3);
  [1, 2, 3, 4].forEach(v => r.push(v));
  assert.deepEqual([r.get(0), r.get(1), r.get(2), r.max()], [2, 3, 4, 4]);
});

test('tool calls fold into one row between the prose', () => {
  const call = (id, name, args) => ({ id, function: { name, arguments: JSON.stringify(args) } }), tool = (id, call_id, content, diff) => ({ id, role: 'tool', call_id, name: 'x', content, diff });
  const path = [{ id: 'u', role: 'user', content: 'fix it' }, { id: 'a', role: 'assistant', content: 'I look first.', calls: [call('1', 'grep', { pattern: 'x' }), call('2', 'read', { path: 'a.go' })] },
    tool('t1', '1', 'a.go:1'), tool('t2', '2', 'text'), { id: 'b', role: 'assistant', content: '', reasoning: 'hm', calls: [call('3', 'write', { path: 'b.go' }), call('4', 'shell', { command: 'go test' })] },
    tool('t3', '3', 'ok: b.go created', '--- a/b.go\n+++ b/b.go\n@@ -0,0 +1,2 @@\n+++x\n+y\n-z\n'), tool('t4', '4', 'error: exit 1'), { id: 'c', role: 'assistant', content: 'Done.' }, { id: 'v', role: 'user', content: 'thanks' }];
  const rows = rowsOf(path);
  assert.deepEqual(rows.map(r => r.key), ['u', 'a', 'a:', 'c', 'v']);
  assert.deepEqual(rows[2].steps.map(s => s.result?.id || s.m?.id), ['t1', 't2', 'b', 't3', 't4']);
  assert.deepEqual(deeds(rows[2].steps), { add: 2, del: 1, failed: 1, text: 'Searched code, read a file, created a file, ran a command' });
  assert.deepEqual(deed(rows[2].steps[4]), { verb: 'Ran', about: 'go test', failed: true, add: 0, del: 0 });
  assert.equal(deed({ call: call('5', 'mcp__docs__find_page', { query: 'q' }) }).verb, 'docs: find_page');
  assert.ok(holds(rows[2], 't3') && holds(rows[2], 'b') && !holds(rows[2], 'c'));
  assert.deepEqual(rowsOf([tool('t', '9', 'lost')])[0].steps.length, 1); // its call is not on this branch
  assert.deepEqual([0, 67e3, 3723e3].map(stats.clock), ['0:00', '1:07', '1:02:03']);
});

test('the line of speeds', () => {
  assert.equal(stats.spark([5]), '');
  assert.equal(stats.spark([5, 10, 0]), 'M0.0 10.0L50.0 1.0L100.0 19.0');
});

test('fuzzy search', () => {
  const list = ['Fix the parser', 'Parser benchmark', 'Photos of a cat', 'src/main_window.go'];
  assert.deepEqual(stats.rank('parser', list, x => x), ['Parser benchmark', 'Fix the parser']);
  assert.deepEqual(stats.rank('mwin', list, x => x), ['src/main_window.go']);
  assert.deepEqual(stats.rank('zzz', list, x => x), []);
  assert.deepEqual(stats.rank('', list, x => x), list);
});
