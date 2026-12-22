// Small syntax highlighter. It works line by line, so a growing code block never has to be read again.
export const esc = s => String(s ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c]);

const set = s => new Set(s.split(' '));
const COMMON = 'break case catch class const continue default do else enum false finally for if import in interface new null return static struct switch this throw true try void while';
const WORDS = {
  js: set(COMMON + ' as async await debugger delete export extends from function get implements instanceof let of set super type typeof undefined var yield'),
  go: set('break case chan const continue default defer else error fallthrough false for func go goto if import interface iota map nil package range return select struct switch true type var string int int64 bool byte rune any'),
  py: set('and as assert async await break class continue def del elif else except False finally for from global if import in is lambda None nonlocal not or pass raise return self True try while with yield match case'),
  rs: set('as async await break const continue crate dyn else enum extern false fn for if impl in let loop match mod move mut pub ref return Self self static struct super trait true type unsafe use where while'),
  c: set(COMMON + ' abstract auto base bool boolean byte char data def delete double extends final float fun func guard implements include init inline instanceof int internal is let long namespace nil object open operator override package private protected public readonly sealed short signed sizeof string super synchronized template throws trait typedef typename union unsigned using val var virtual volatile when where'),
  sh: set('case do done elif else esac export fi for function if in local return select set shift source then trap unset until while param begin process end foreach switch try catch throw'),
  sql: set('add all alter and as asc begin between by case check column commit constraint create cross default delete desc distinct drop else end exists foreign from full group having if in index inner insert into is join key left like limit not null offset on or order outer primary references returning right rollback select set table then transaction union unique update using values view when where with'),
  rb: set('alias and begin break case class def defined do else elsif end ensure false for if in module next nil not or redo require rescue retry return self super then true undef unless until when while yield attr_accessor puts local function repeat'),
};
const STR = `"(?:\\\\.|[^"\\\\])*"?|'(?:\\\\.|[^'\\\\])*'?`;
const NUM = '\\b(?:0[xob][\\da-f_]+|\\d[\\d_]*(?:\\.\\d+)?(?:e[+-]?\\d+)?)\\w*';
const rule = (s, words, flags = 'g') => ({ re: new RegExp(s, flags + 'i'), words });
// Groups: 1 comment to the end of the line, 2 start of something that may span lines, 3 string, 4 number, 5 word, 6 always a keyword.
const slash = (words, open = '\\/\\*|`') => rule(`(\\/\\/.*)|(${open})|(${STR})|(${NUM})|([a-z_$][\\w$]*)`, words);
const hash = (words, open, more = '(?!)') => rule(`((?<![\\w$&])#.*)|(${open})|(${STR})|(${NUM}|\\$\\{?\\w+\\}?)|([a-z_][\\w]*)|(${more})`, words);
const LANGS = {
  js: slash(WORDS.js), go: slash(WORDS.go), c: slash(WORDS.c, '\\/\\*'),
  rs: rule(`(\\/\\/.*)|(\\/\\*)|("(?:\\\\.|[^"\\\\])*"?|'(?:\\\\.|[^'\\\\])')|(${NUM})|([a-z_]\\w*)`, WORDS.rs),
  py: hash(WORDS.py, `"""|'''`), rb: hash(WORDS.rb, '(?!)'), sh: hash(WORDS.sh, '<#'),
  sql: rule(`(--.*)|(\\/\\*)|(${STR})|(${NUM})|([a-z_]\\w*)`, WORDS.sql),
  json: rule(`(\\/\\/.*)|(\\/\\*)|("(?:\\\\.|[^"\\\\])*"(?!\\s*:))|(-?${NUM})|(true|false|null)|("(?:\\\\.|[^"\\\\])*"(?=\\s*:))`, set('true false null')),
  yaml: rule(`((?<!\\S)[#;].*)|((?!))|(${STR})|(${NUM})|(true|false|null|yes|no)\\b|(^\\s*(?:- )?[\\w."/-]+(?=\\s*[:=])|^\\s*\\[.*\\]\\s*$)`, set('true false null yes no')),
  html: rule(`((?!))|(<!--)|((?<==)\\s*(?:"[^"]*"?|'[^']*'?))|((?!))|((?!))|(<\\/?[\\w:-]+|\\/?>)`, set('')),
  css: rule(`((?!))|(\\/\\*)|(${STR})|(#[\\da-f]{3,8}\\b|-?\\b\\d[\\d.]*(?:%|[a-z]+)?)|((?!))|(@[\\w-]+|--?[\\w-]+(?=\\s*:)|[a-z-]+(?=\\s*:\\s)|!important)`, set('')),
  diff: null,
};
const ALIAS = { javascript: 'js', jsx: 'js', mjs: 'js', cjs: 'js', ts: 'js', tsx: 'js', typescript: 'js', golang: 'go', python: 'py', python3: 'py', rust: 'rs', ruby: 'rb', lua: 'rb',
  cpp: 'c', 'c++': 'c', cc: 'c', h: 'c', hpp: 'c', cs: 'c', csharp: 'c', java: 'c', kotlin: 'c', kt: 'c', swift: 'c', dart: 'c', scala: 'c', php: 'c', objc: 'c', glsl: 'c', proto: 'c',
  bash: 'sh', shell: 'sh', zsh: 'sh', console: 'sh', powershell: 'sh', ps1: 'sh', pwsh: 'sh', dockerfile: 'sh', makefile: 'sh', make: 'sh', jsonc: 'json', json5: 'json', jsonl: 'json',
  yml: 'yaml', toml: 'yaml', ini: 'yaml', conf: 'yaml', env: 'yaml', xml: 'html', svg: 'html', vue: 'html', svelte: 'html', scss: 'css', less: 'css', patch: 'diff' };
const CLOSE = { '/*': '*/', '`': '`', '"""': '"""', "'''": "'''", '<!--': '-->', '<#': '#>' };
const LONG = 2000; // characters; longer lines are data, not code to read

const span = (kind, text) => `<span class="${kind}">${esc(text)}</span>`;

// Highlighter turns the lines of one code block into HTML. Everything it returns is escaped.
export class Highlighter {
  constructor(lang) {
    const name = String(lang || '').toLowerCase();
    this.lang = Object.hasOwn(LANGS, name) ? name : Object.hasOwn(ALIAS, name) ? ALIAS[name] : '';
    this.end = ''; // what closes the comment or string an earlier line left open
    this.kind = '';
  }

  line(text) { return `<span class="ln">${text.length > LONG ? esc(text) : this.lang === 'diff' ? this.diff(text) : this.lang ? this.code(text) : esc(text)}\n</span>`; }

  diff(text) {
    const kind = /^(\+\+\+|---|@@|diff |index )/.test(text) ? 'k' : { '+': 'add', '-': 'del' }[text[0]];
    return kind ? span(kind, text) : esc(text);
  }

  // open handles the rest of a line that starts inside a comment or string; it returns where code goes on.
  open(text, from, search) {
    const at = text.indexOf(this.end, search);
    const stop = at < 0 ? text.length : at + this.end.length;
    this.out += span(this.kind, text.slice(from, stop));
    if (at >= 0) this.end = '';
    return stop;
  }

  code(text) {
    const { re, words } = LANGS[this.lang];
    this.out = '';
    let i = this.end ? this.open(text, 0, 0) : 0;
    if (this.end) return this.out;
    re.lastIndex = i;
    for (let m; (m = re.exec(text));) {
      this.out += esc(text.slice(i, m.index));
      i = re.lastIndex;
      if (m[2]) {
        this.end = CLOSE[m[2]];
        this.kind = this.end === '`' || /["']/.test(this.end) ? 's' : 'c';
        i = this.open(text, m.index, i);
        if (this.end) return this.out;
        re.lastIndex = i;
      } else {
        const kind = m[1] ? 'c' : m[3] ? 's' : m[4] ? 'n' : m[6] ? 'k' : words.has(m[5]) || this.lang === 'sql' && words.has(m[5].toLowerCase()) ? 'k' : '';
        this.out += kind ? span(kind, m[0]) : esc(m[0]);
      }
    }
    return this.out + esc(text.slice(i));
  }
}
