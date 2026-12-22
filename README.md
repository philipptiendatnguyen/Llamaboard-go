# Llamaboard-go

Desktop workbench and coding agent for [llama.cpp](https://github.com/ggml-org/llama.cpp). It also talks to Ollama
and to any OpenAI-compatible server. One file, no bundled browser, no account.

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

## Use
- **One chat, any model.** Switch the model in the middle of a chat. The next one gets the recent turns, the older ones
  shortened to fit its context, your pinned facts and decisions, the plan, the files that were touched, what still fails,
  and a note which model wrote before.
- **Shared memory.** The bar above the message box sets how much history goes out: `off` sends everything word for word,
  `lite` leaves out repeats and shortens old turns once they no longer fit, `full` keeps the recent turns and turns the
  rest into a summary, `ultra` sends the last exchange and a short capsule. The bar shows the tokens this saves. The
  Memory panel shows exactly what a model gets, and lets you edit it.
- **Effort.** Low, Medium, High, Extra and Max let the model think with up to 15, 35, 60, 80 and 100 % of the context
  that is free for it, after the prompt, the history and room for a complete answer. The list shows the limit in tokens
  for the next message, and it shrinks as the chat grows. It is a ceiling: a model that is done stops earlier. Where a
  server takes no such limit, the list says so instead of showing a number.
- **Ultracode** is for big tasks: the model writes a plan, works through it with the tools, checks the result and
  reports. Esc stops it, and the step limit of the effort holds.
- **Numbers.** Speed, time to first token, context, time and cost appear while a reply is written. What a server does not
  report stays empty, and estimates carry a `~`. The Monitor panel adds charts and the load of this computer.
- **Laboratory.** One prompt to several models side by side, and a small benchmark.
- **Requests** shows what was sent and the raw stream, without keys, ready to copy as `curl`.

`Ctrl K` finds chats, models, presets and settings. `?` lists all keys, `/` in the message box all commands.

On Windows the app itself stays below 50 MB of memory, also in a chat of 100 turns (Linux and macOS are not measured).
The web view of the system runs in its own processes and comes on top of that: about 90 to 140 MB in all on a small
computer. A model the app starts itself keeps no second copy of its weights there and leaves the memory after 10 minutes
without work (Settings, Performance). A server that was already running keeps its own settings.

## Server mode
`llamaboard-go --headless --project DIR [--upstream URL]` serves the same interface over HTTP and prints the URL
(token in the `#fragment`). It does not start `llama-server`. LAN: `--addr 0.0.0.0:7777 --token <16+ chars>`;
plain HTTP, so trusted networks or a VPN only.

## Files
Everything is in `~/.obsidian-cc/`: `settings.json` is yours to write (deny/allow globs, hooks, MCP, fixed servers), the
app keeps its own settings in `prefs.json`, servers in `endpoints.json`, totals in `usage.json`, and chats and notes in
`projects/`. Data of 1.0.x is read as it is. API keys never appear in logs, exports or backups; write `env:NAME` to keep
one out of the files altogether. The formats and the HTTP interface are in [API.md](API.md).

`shell` and `auto` mode are not sandboxed, and `deny_cmds` globs can be evaded: keep `ask` mode for untrusted repos.

## Build
Go 1.27+. `go test ./...` and `node --test test/ui.test.mjs` (Node 20+), then:

- Windows: `go build -tags production -trimpath -ldflags="-s -w -H windowsgui"`
- Linux (`libgtk-4-dev libwebkitgtk-6.0-dev`) and macOS: `go build -tags production -trimpath -ldflags="-s -w"`

Smoke test against a running `llama-server`: `./smoke.ps1` or `sh smoke.sh`.
