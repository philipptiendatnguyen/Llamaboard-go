// The rows of the conversation: prose, and between it the tool calls folded into one line that says what was done.
import { splitThink } from './md.js';
import { gist } from './stats.js';

export const words = m => m.role === 'assistant' ? splitThink(m.text_calls ? '' : m.content) : { think: '', text: m.content };

// place adds a message to the rows. A row is one message, or the steps that lie between two of them.
export function place(rows, m, at) {
  const last = rows.at(-1);
  if (m.role === 'tool') {
    let row = last;
    if (!row?.steps) rows.push(row = { key: m.id, at, steps: [] });
    const step = row.steps.find(s => s.call && !s.result && s.call.id === m.call_id);
    if (step) step.result = m; else row.steps.push({ call: { id: m.call_id, function: { name: m.name || 'tool', arguments: '{}' } }, result: m });
    return;
  }
  const calls = m.role === 'assistant' && m.calls || [], said = words(m), talks = !calls.length || !!said.text.trim();
  if (talks) rows.push({ key: m.id, at, m });
  if (!calls.length) return;
  let row = !talks && last?.steps ? last : null;
  if (!row) rows.push(row = { key: m.id + ':', at, steps: [], follows: talks });
  if (!talks && (m.reasoning || said.think)) row.steps.push({ m });
  row.steps.push(...calls.map(call => ({ call })));
}

export function rowsOf(path) {
  const rows = [];
  path.forEach((m, i) => place(rows, m, i));
  return rows;
}

export const holds = (row, id) => row.m?.id === id || !!row.steps?.some(s => s.result?.id === id || s.m?.id === id);

// ---- wording ----

const KIND = { read: 'read', ls: 'search', glob: 'search', grep: 'search', write: 'edit', edit: 'edit', multi_edit: 'edit', patch: 'edit', replace_all: 'edit', move: 'move', delete: 'delete',
  shell: 'run', git: 'run', pr: 'run', proc: 'run', web_fetch: 'web', web_search: 'web', browser: 'browser', todo: 'plan', plan: 'plan', ask_user: 'ask', remember: 'memory', recall: 'memory',
  tool_search: 'tools', skill: 'skill', task: 'agent', agents: 'agent', board: 'board' };
const n = (count, one, many) => count === 1 ? one : `${count} ${many}`;
const DID = { read: c => `read ${n(c, 'a file', 'files')}`, search: () => 'searched code', made: c => `created ${n(c, 'a file', 'files')}`, edit: c => `edited ${n(c, 'a file', 'files')}`, move: c => `moved ${n(c, 'a file', 'files')}`,
  delete: c => `deleted ${n(c, 'a file', 'files')}`, run: c => `ran ${n(c, 'a command', 'commands')}`, web: () => 'read on the web', browser: () => 'looked at the browser', plan: () => 'updated the plan', ask: () => 'asked you',
  memory: () => 'used the notes', tools: () => 'looked up tools', skill: c => `used ${n(c, 'a skill', 'skills')}`, agent: () => 'worked with agents', board: () => 'used the board', other: c => `used ${n(c, 'a tool', 'tools')}` };
const FILES = ['read', 'made', 'edit', 'move', 'delete'];

export function diffCount(diff) {
  let add = 0, del = 0;
  for (const l of (diff || '').split('\n')) {
    if (l[0] === '+' && !l.startsWith('+++ b/')) add++;
    else if (l[0] === '-' && !l.startsWith('--- a/')) del++;
  }
  return { add, del };
}

const failed = r => !!r && /^error:/.test(r.content);

// deeds sums the steps up: "Created a file, ran 2 commands", with the lines added and removed.
export function deeds(steps) {
  const sets = {}, sum = { add: 0, del: 0, failed: 0 };
  steps.forEach(({ call, result }, i) => {
    if (!call || !result) return; // what still waits or runs is not done
    let kind = KIND[call.function.name] || 'other';
    if (failed(result)) { sum.failed++; if (FILES.includes(kind)) return; }
    if (kind === 'edit' && /^ok: .* created/.test(result?.content)) kind = 'made';
    (sets[kind] ||= new Set()).add(FILES.includes(kind) ? gist(call.function.arguments) : i);
    const d = diffCount(result?.diff);
    sum.add += d.add;
    sum.del += d.del;
  });
  const text = Object.entries(sets).map(([kind, set]) => DID[kind](set.size)).join(', ') || (sum.failed ? 'tried something' : steps.some(s => s.call) ? 'not finished yet' : 'thought about it');
  return { ...sum, text: text[0].toUpperCase() + text.slice(1) };
}

const VERB = { read: 'Read', ls: 'Listed', glob: 'Looked for', grep: 'Searched for', write: 'Wrote', edit: 'Edited', multi_edit: 'Edited', patch: 'Patched', replace_all: 'Replaced in', move: 'Moved', delete: 'Deleted', shell: 'Ran', git: 'git', pr: 'Pull request',
  proc: 'Process', web_fetch: 'Opened', web_search: 'Searched the web for', browser: 'Browser', todo: 'Plan', plan: 'Wrote the plan', ask_user: 'Asked', remember: 'Noted', recall: 'Recalled', tool_search: 'Looked up tools', skill: 'Skill', task: 'Agent', agents: 'Agents', board: 'Board' };

// deed names one step: the verb and what it was about.
export function deed({ call, result }) {
  const { name, arguments: args } = call.function, mcp = name.match(/^mcp__(.+?)__(.+)$/);
  return { verb: mcp ? `${mcp[1]}: ${mcp[2]}` : VERB[name] || name, about: name === 'plan' ? '' : gist(args), failed: failed(result), ...diffCount(result?.diff) };
}
