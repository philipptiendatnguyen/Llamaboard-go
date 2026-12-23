// The repositories of a chat: what has changed in each, committing it and publishing it.
import { $, el, state, sid, api, toast, guard, modal, sure, on, later } from './core.js';
import { codeBlock } from './md.js';
import { shown } from './layout.js';

export const loadRepos = () => api('/api/repos?' + new URLSearchParams({ s: sid() }));

const sum = r => el('span', { class: 'diffsum' }, el('span', { class: 'ok' }, `+${r.add}`), ' ', el('span', { class: 'err' }, `−${r.del}`));

export const repoLine = (r, run) => el('button', { type: 'button', class: 'line', title: r.root, onclick: guard(run) }, el('span', { class: 'ell grow' }, r.name), el('span', { class: 'muted ell' }, r.branch || 'no branch'), r.files > 0 && sum(r));

async function showDiff(r) {
  const d = await api('/api/git/diff?' + new URLSearchParams({ s: sid(), root: r.root })), view = el('div', { class: 'md' }), fresh = d.new.trim();
  view.innerHTML = d.diff.trim() ? codeBlock('diff', d.diff) : '';
  modal(el('h3', {}, `Uncommitted in ${r.name}`), view, fresh && el('h3', {}, 'New files'), fresh && el('pre', {}, fresh), !d.diff.trim() && !fresh && el('p', { class: 'muted' }, 'Nothing has changed since the last commit.'));
}

function commit(r) {
  const message = el('textarea', { rows: 4, 'aria-label': 'Commit message', placeholder: 'What changed, and why' }), branch = el('input', { class: 'mono', value: r.branch || '', required: true });
  modal(el('h3', {}, `Commit in ${r.name}`), el('form', { onsubmit: guard(async e => {
    e.preventDefault();
    if (!message.value.trim()) return message.focus();
    const to = branch.value.trim(), at = { s: sid(), root: r.root };
    if (to !== r.branch) await api('/api/git/branch', { ...at, branch: to });
    await api('/api/git/commit', { ...at, message: message.value });
    $('modal').close();
    toast('Committed');
    load();
  }) }, message, el('label', {}, 'Branch. Another name creates it', branch), el('p', { class: 'muted' }, r.staged ? `The ${r.staged} staged file${r.staged === 1 ? '' : 's'} of ${r.files}.` : `All ${r.files} changed file${r.files === 1 ? '' : 's'}.`),
  el('div', { class: 'row end' }, el('button', { class: 'primary' }, 'Commit'))));
  message.focus();
}

async function publish(r) {
  const what = r.track ? `${r.ahead} commit${r.ahead === 1 ? '' : 's'}` : 'the branch, which is new there';
  if (!await sure(`Publish ${r.branch}?`, `It sends ${what} to ${r.remote}. Whoever can see that repository can see them.${r.files ? ' Changes you have not committed stay here.' : ''}`, 'Publish')) return;
  toast('Publishing…');
  await api('/api/git/push', { s: sid(), root: r.root });
  toast(`${r.branch} is on ${r.remote}`);
  load();
}

const btn = (label, run, props) => el('button', { type: 'button', onclick: guard(run), ...props }, label);

function card(r) {
  if (!r.repo) return el('div', { class: 'line' }, el('span', { class: 'ell grow', title: r.root }, r.name), el('span', { class: 'muted' }, 'Not a git repository'));
  const away = [r.ahead && `${r.ahead} to publish`, r.behind && `${r.behind} behind`].filter(Boolean).join(', '), there = /^https?:/.test(r.remote || '') ? 'the remote' : r.remote;
  return el('div', { class: 'repo' }, el('div', { class: 'row' }, el('strong', { class: 'ell', title: r.root }, r.name), el('span', { class: 'muted ell grow' }, [r.branch || 'no branch', away].filter(Boolean).join(' · ')), sum(r)),
    el('div', { class: 'row wrap' }, btn('Show', () => showDiff(r), { disabled: !r.files }), btn('Commit changes', () => commit(r), { disabled: !r.files || state.running, title: state.running ? 'The model is still working' : '' }),
      btn(`Publish to ${there || 'a remote'}`, () => publish(r), { disabled: !r.remote || !r.branch || r.track && !r.ahead, title: !r.remote ? 'This repository has no remote named origin' : r.track && !r.ahead ? 'Everything is published' : '' })));
}

const load = later(guard(async () => {
  if (!shown('repos')) return;
  const id = sid(), list = await loadRepos();
  if (id === sid()) $('repos').replaceChildren(...list.map(card));
}), 200);

export function initRepos() {
  on('tab', name => { if (name === 'diff') load(); });
  for (const name of ['session', 'diff', 'status', 'wake']) on(name, load);
}
