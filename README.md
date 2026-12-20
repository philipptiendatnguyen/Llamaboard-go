# Llamaboard-go

Desktop workbench and coding agent for [llama.cpp](https://github.com/ggml-org/llama.cpp).

## Run
Download the file for your system from the Releases page and start it. A window opens, the app attaches to a
running `llama-server` (saved URL, ports 9931, 8080, 1234) or starts one itself on `127.0.0.1` with every
`.gguf` it finds, and stops that server again when you quit.

- Models: `LLAMA_CACHE`, `HF_HOME`, the llama.cpp and Hugging Face caches, `~/models`, `./models`,
  `models/` next to the app, and any folder you pick.
- `llama-server`: your saved choice, `PATH`, the app's folder, `C:\llama`, WindowsApps, `~/.local/bin`, Homebrew.
- Windows needs the WebView2 Runtime; Linux needs GTK 4 and WebKitGTK 6.0; macOS builds are not notarised
  (`xattr -dr com.apple.quarantine Llamaboard-go.app`).
- On macOS a force-killed app can leave its `llama-server` running; Windows and Linux stop it with the app.

## Server mode
`llamaboard-go --headless --project DIR [--upstream URL]` serves the same interface over HTTP and prints the URL
(token in the `#fragment`). It does not start `llama-server`. LAN: `--addr 0.0.0.0:7777 --token <16+ chars>`;
plain HTTP, so trusted networks or a VPN only.

Config `~/.obsidian-cc/settings.json` (presets, deny/allow globs, hooks, MCP); transcripts in
`~/.obsidian-cc/projects/`; see [API.md](API.md).
`shell` and `auto` mode are not sandboxed, and `deny_cmds` globs can be evaded: keep `ask` mode for untrusted repos.

## Build
Go 1.27+. `go test ./...`, then:

- Windows: `go build -tags production -trimpath -ldflags="-s -w -H windowsgui"`
- Linux (`libgtk-4-dev libwebkitgtk-6.0-dev`) and macOS: `go build -tags production -trimpath -ldflags="-s -w"`

Smoke test against a running `llama-server`: `./smoke.ps1` or `sh smoke.sh`.
