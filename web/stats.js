// Pure formatting for the per-reply footer.
export function parseModel(path) {
  const parts = String(path || 'Assistant').split(/[\\/]/).pop().replace(/\.gguf$/i, '').split('-');
  const base = [], variant = [], rest = [], quant = [];
  let size = '';
  for (const p of parts) {
    if (/^(i?q\d\w*|bf16|f16|f32)$/i.test(p)) quant.push(p);
    else if (!size && /^(\d+x)?\d+(\.\d+)?[bm]$/i.test(p)) size = p;
    else if (/^(instruct|chat|base|it|thinking)$/i.test(p)) variant.push(p);
    else (size || variant.length ? rest : base).push(p);
  }
  return [base.join('-'), size, variant.join(' '), rest.join('-'), quant.join(' ')].filter(Boolean);
}

export function duration(ms) {
  if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
  const s = Math.round(ms / 1000);
  return `${Math.floor(s / 60)}m ${s % 60}s`;
}

export function tokens(st) {
  const prompt = st.prompt_n + st.cache_n;
  return { total: prompt + st.gen_n, prompt, gen: st.gen_n, cache: prompt ? Math.round(100 * st.cache_n / prompt) : 0 };
}
