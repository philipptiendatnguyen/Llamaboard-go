# Etude-CC: local LLM workbench and agent studio for llama.cpp
Build `go build -ldflags="-s -w" -trimpath` (Go 1.27+, no dependencies); test `go test`; smoke `./smoke.ps1` or `sh smoke.sh`.
Run `etude --project DIR [--upstream http://127.0.0.1:9931]`, then open the printed URL (token in the `#fragment`).
LAN/phone: `--addr 0.0.0.0:7777 --token <16+ chars>`; plain HTTP, so trusted networks or a VPN only.
Config `~/.obsidian-cc/settings.json` (presets, deny/allow globs, hooks, MCP); transcripts in `~/.obsidian-cc/projects/`; see [API.md](API.md).
Start llama-server with `--metrics` (counters), `--jinja` (native tool calls), `--embeddings`/`--reranking` (lab).
`shell` and `auto` mode are not sandboxed, and `deny_cmds` globs can be evaded: keep `ask` mode for untrusted repos.
