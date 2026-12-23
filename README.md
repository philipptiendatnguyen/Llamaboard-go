# Llamaboard-go

Desktop workbench and coding agent for local and cloud models: [llama.cpp](https://github.com/ggml-org/llama.cpp),
Ollama, LM Studio and vLLM on your computer, or Anthropic, OpenAI, Google Gemini, DeepSeek, OpenRouter, xAI, Mistral,
Moonshot and any compatible server with your own API key. One file, no bundled browser, no account.

## Run
Download the file for your system from the Releases page and start it. A window opens, the app attaches to a
running `llama-server` (saved URL, ports 9931, 8080, 1234) or starts one itself on `127.0.0.1` with every
`.gguf` it finds, and stops that server again when you quit.

- Models: `LLAMA_CACHE`, `HF_HOME`, the llama.cpp and Hugging Face caches, `~/models`, `./models`, `models/` next to the
  app, and any folder you pick.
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
- **Servers and keys.** Settings, Servers holds as many providers as you like, with a connection test, prices and what each
  model can do. Pinned models answer to `Alt 1` to `Alt 9`. Keys go into the Windows Credential Manager, the macOS Keychain
  or the Secret Service. Where there is none, set `LLAMABOARD_PASSPHRASE` or type a passphrase: the keys are then kept in
  a file encrypted with AES-256-GCM.
- **Numbers.** Speed, time to first token, context, time and cost appear while a reply is written. What a server does not
  report stays empty, and estimates carry a `~`. The Monitor panel adds charts and the load of this computer.
- **Laboratory.** One prompt to several models side by side, and a small benchmark.
- **Requests** shows what was sent and the raw stream, without keys, ready to copy as `curl`.

`Ctrl K` finds chats, models, presets and settings. `?` lists all keys, `/` in the message box all commands, and `@` the
files of the project. `Ctrl Enter` hands over a message while the model works.

## The agent
- **Tools.** Files, search, shell and background processes, git and pull requests (with `gh` or `glab` if installed), web
  pages, web search (SearXNG, Brave or Tavily, off until you choose one), notes, a task board and MCP servers. A small model
  first gets the names only and looks up the rest. A model without tool calls writes them as text, which is
  repaired and checked. If its first answer only talks about your files, it is told once to do the work. Long output is
  cut, and the model or you can page through the rest.
- **Modes.** Plan only reads and writes a plan you can change. Manual asks before every edit, command and request. Accept
  edits asks for the rest. Auto asks only for what looks risky. In every mode some things are refused, such as deleting
  a system folder, reading a key store or writing into `.git`, and `git push`, destructive commands and changes to hooks
  need a yes of their own. The rules read the text of a command. They are no sandbox: a script that a command starts can
  do what you can do.
- **Go back.** Files are saved before each change. The arrow at a message shows what would be undone, then puts files
  and chat back. What a shell command changed outside the project is not covered.
- **Instructions.** `LLAMABOARD.md`, `AGENTS.md` and `CLAUDE.md` are read from the top of the repository down to the project.
- **Skills** in `.llamaboard/skills/` are commands (`/name`); `.claude/skills/` and `.claude/commands/` work too. Built in:
  `/review`, `/audit`, `/plan`, `/init`.
- **Hooks** in `.llamaboard/hooks.json` (or `.claude/settings.json`) run your linter or your checks at fixed points. Those
  of a project run only after you have allowed them. If they change, every tool call asks you until you allow them again.
- **Agents** take over parts of the work with a context of their own, side by side and each in its own git worktree if it
  writes. They never may do more than the chat they work for. You review and merge what they did in the Environment panel.
- **Scheduled tasks** run a prompt at set times while the app is open. A missed time is left out.

## From outside
All of this is off until you turn it on in Settings, Remote.

- **Remote Control** serves a small page to your phone: watch, steer, and approve if you allow that. The code in the
  address is new each time. It is plain HTTP inside your network, so use a tunnel with HTTPS anywhere else. The system
  firewall may ask once.
- **Channels** report to Telegram, Discord, a webhook or an MCP server and take your replies. A Discord bot hears only
  direct messages and mentions without the Message Content intent.
- **Local API** for scripts, at `127.0.0.1` with a token: HTTP, SSE and JSON-RPC, see [API.md](API.md).
- **Browser.** The model can read the page, console and requests of a Chrome you start with
  `--remote-debugging-port=9222 --user-data-dir=<a new folder>`.

## Command line
```
git diff | llamaboard-go -p "Review this" --model qwen --permission-mode plan
```
`-p` answers one prompt and what is piped in, then exits. `--dir`, `--model name` or `server:name`, `--effort`,
`--permission-mode`, `--max-steps`, `--json`, `--output file`. Nobody is there to ask, so what would need an approval is
refused. If no server is running, it starts one for this answer, unless you name one with `--upstream`. Exit codes: 0
done, 1 error, 2 wrong command line, 3 step limit, 130 cancelled. On Windows, PowerShell only waits for the answer when
it goes into a pipe: add `| Out-Host`, or use `--output`.

On Windows the app itself takes about 43 MB of memory at the start and 51 MB after 100 turns in one chat; Task Manager
counts only 11 to 20 MB of that as its own. The first start of a new version takes about 40 MB more, the next one no
longer. Linux and macOS are not measured. The web view of the system runs in its own processes and comes on top of that:
about 85 to 140 MB in all in Task Manager. A model the app starts itself keeps no second copy of its weights there and
leaves the memory after 10 minutes without work (Settings, Performance). A server that was already running keeps its own
settings.

## Server mode
`llamaboard-go --headless --project DIR [--upstream URL]` serves the same interface over HTTP and prints the URL
(token in the `#fragment`). It does not start `llama-server`. LAN: `--addr 0.0.0.0:7777 --token <16+ chars>`;
plain HTTP, so trusted networks or a VPN only.

## Files
Everything is in `~/.obsidian-cc/`: `settings.json` is yours to write (deny/allow globs, hooks, MCP, fixed servers), the
app keeps its own settings in `prefs.json`, servers in `endpoints.json`, totals in `usage.json`, and chats and notes in
`projects/`. Data of earlier versions is read as it is, and keys found in it move to the key store. API keys never appear in
settings, logs, exports or backups; write `env:NAME` to read one from an environment variable. The formats and the HTTP
interface are in [API.md](API.md).

Commands are not sandboxed. The rules stop accidents and the usual attacks, but a program that a command starts can do
whatever you can: keep Manual mode for repositories you do not trust.

## Build
Go 1.27+. `go test ./...` and `node --test test/ui.test.mjs` (Node 20+), then:

- Windows: `go build -tags production -trimpath -ldflags="-s -w -H windowsgui"`
- Linux (`libgtk-4-dev libwebkitgtk-6.0-dev`) and macOS: `go build -tags production -trimpath -ldflags="-s -w"`

Smoke test against a running `llama-server`: `./smoke.ps1` or `sh smoke.sh`.
