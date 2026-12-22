# Llamaboard-go architecture and API

```
main.go        flags, auth/Host/Origin guard, CSP, REST routes, go:embed
desktop.go     native window, bridge to the page; shell.go: native features the page can ask for
endpoints.go   model servers, their keys and what they can do; llama.go: requests, SSE reader, telemetry
effort.go      Low … Max: what each tier changes in a request
handoff.go     shared memory: builds every request from the transcript
run.go         one answer in the making: request, stream, tools, Ultracode
agent.go       JSONL sessions, approvals, event bus, summary, subagents
meter.go       live numbers of a reply; usage.go: totals; sysmon*.go: load of this computer
inspect.go     the last requests, without secrets; lab.go: comparison and benchmark
notes.go       project notes; prefs.go: settings made in the app; backup.go: export, backup, diagnostics, updates
tools.go       tool registry, permissions, redaction, shell, web_fetch, search
diff.go        path sandbox (os.Root), Myers diff, patch, snapshots/rewind, git
ext.go         hooks, skills, MCP client (stdio + Streamable HTTP), QR
launch.go      finds or starts llama-server; discover.go: servers, models and binaries on this computer
web/           the page: plain ES modules, no build step (app.js starts it, core.js has the shared helpers)
*_test.go, test/ui.test.mjs, smoke.ps1, smoke.sh
```

State in `~/.obsidian-cc/`: `token`, `settings.json` (yours), `prefs.json`, `endpoints.json`, `usage.json`,
`projects/<project>/<chat>.jsonl` with `MEMORY.md`, `blobs/` (file history) and `archive/`, and `removed/` for what a
reset moved aside. Files are replaced in one step, chats are only ever added to. Lines a version does not know are kept.

## Guard (every request)
`Host` must be loopback (or a local IP when LAN-bound). `Origin`, if sent, must equal `Host`.
`/api/*` and `/llm/*` need `Authorization: Bearer <token>`. No CORS headers, no cookies.

## `/llm/*`
Pass-through to the active server (its key is injected, yours is stripped):
`/v1/chat/completions /v1/responses /v1/embeddings /v1/audio/speech /v1/messages /v1/models
/props /slots /metrics /health /models /models/load /models/unload /tokenize /detokenize
/apply-template /infill /rerank /tools`

## `/api/*`
JSON in and out. Errors are `{error}` with 400, 404 or 409 (busy).

| Method, path | Body / query | Returns |
|---|---|---|
| GET state | | version, project, endpoints, server info, prefs, mode |
| POST upstream | `{url,key}`, or `{name}` of a preset | state |
| GET events | | SSE, see below |
| **Chats** | | |
| GET/POST sessions | `{title,folder,root,mode,system,tags}` and a choice | list / session |
| GET/PATCH/DELETE sessions/{id} | `{title,folder,mode,system,pinned,tags,choice}` | DELETE archives |
| POST sessions/{id}/send | `{content,attachments,parent,regenerate,continue,params,agent,system,choice}` | starts the reply; it arrives as events |
| POST sessions/{id}/cancel, head, fork, compact | `{id}` | |
| POST sessions/{id}/edit, delete | `{id,content}` / `{id}` | edit adds a sibling reply; delete hides a message and its replies |
| GET sessions/{id}/memory | `?agent=1` | what the next request would hold, per depth, with token counts |
| PUT sessions/{id}/facts | `[{id,kind:fact\|constraint\|decision,text,msg}]` | |
| GET sessions/{id}/context | `?agent=1` | context use by part |
| GET sessions/{id}/checkpoints | | |
| POST sessions/{id}/rewind | `{msg,dry}` | diff preview, or atomic restore |
| GET sessions/{id}/export | `?format=md\|txt\|json&metrics=0` | file |
| POST import | exported JSON | session |
| GET search | `?q=` | `[{id,title,msg,role,text}]` |
| GET archive, POST archive/{id}/restore, DELETE archive/{id} | | DELETE removes for good |
| POST approve / answer / bus | `{id,allow,always}` / `{id,text}` / `{to,text}` | |
| POST count | `{s,text}` | `{n,exact}` |
| POST effort | a message that is not sent yet, with `s` (empty for a new chat) and `choice` | `{room:{n_ctx,used,exact,margin,free},efforts:[{tier,control,think,answer,level,cap,note}],…}`; `control` is what limits the reasoning: `cap level prompt default off unknown` |
| **Servers and models** | | |
| GET/POST endpoints, DELETE endpoints/{id} | `{id,name,url,kind,key,n_ctx,vision,rate_in,rate_out}` | keys come back masked |
| GET endpoints/{id}/models | | `{online,error,ping_ms,info}` |
| POST endpoints/{id}/use, load | `{model}` / `{model,on}` | |
| GET/POST launch, POST launch/stop | `{url,binary,dir}` | the app's own llama-server |
| **Numbers** | | |
| GET system | | `{cpu,cores,ram,ram_used,app,gpus}`; `null` where unknown |
| GET usage, POST usage/reset, GET usage/export | `{all}` / `?format=csv\|json` | totals per server and model |
| POST compare | `{prompt,lanes:[2 to 4 choices]}` | `{id}`; results arrive as `lane` |
| GET/POST bench | `{endpoint,model,effort,prompts,warm,max_tokens}` | the suite / `{id}`; results arrive as `bench` |
| POST lab/{id}/stop | `{lane}` | |
| GET/DELETE inspect, GET inspect/{id} | | the last 16 requests; one with body, raw stream and curl |
| **Project** | | |
| GET tree, file, diff, git | `?s=&path=` | |
| POST diff/hunk | `{s,path,hash,action:accept\|reject}` | |
| POST git/worktree | `{s,op:create\|switch\|remove,path,branch}` | |
| POST term, term/kill | `{s,cmd}` / `{id}` | output arrives as `term` events |
| GET/POST notes | `{op:add\|edit\|delete\|reset,id,text,pin}` | project notes and pinned facts |
| GET/PUT memory | `?s=` / `{text}` | the notes as one file |
| GET skills, hooks, mcp, remote | | |
| **App** | | |
| GET/POST prefs | `{name:value}`, `null` removes | |
| GET/POST backup | `{app,schema,version,ts,prefs,endpoints}` | settings without keys |
| GET diagnostics | | text without chats, keys, names or addresses |
| GET data, POST data/reset | `{settings,chats}` | folder the files are in |
| POST update | | `{current,latest,url,newer}`; asks GitHub |
| POST pick, open, save, window, data/open | | native window only |

A choice is `{endpoint,model,effort:low|medium|high|extra|max,ultra,memory:off|lite|full|ultra}`. It is stored with the chat.

Events are `{s,type,data}`, where `s` is the chat, or empty for the whole app: `status msg delta stream progress phase
title todo diff term tool approval ask resolved agent lane bench telemetry launch update window`. `stream` carries the live
numbers at most ten times a second.

## Chat files
One JSON object per line. A message holds `id parent role content reasoning calls model endpoint effort mode auto ts` and
`stats {prompt_n cache_n gen_n gen_tps peak_tps ttft_ms elapsed_ms reason_n reason_ms control think_cap saved_n cost source}`. `source` is
empty for numbers of the server, `client` for numbers measured here and `estimate` for estimated ones. Other lines hold
the title and settings of the chat, the plan, pinned facts, file snapshots and which branch is shown.

## settings.json (user-level only: a cloned repo must not be able to add hooks or MCP servers)
```json
{"upstream":"http://127.0.0.1:9931","api_key":"","presets":[{"name":"gpu","url":"http://host:8080","key":""}],
 "allow_paths":[],"deny_paths":["**/.env","**/*.pem"],"allow_cmds":["git status","go test*"],"deny_cmds":["*rm -rf /*"],
 "hooks":{"PreToolUse":[{"matcher":"shell","command":"my-check"}]},
 "mcp":{"files":{"command":"mcp-server","args":[]},"web":{"url":"http://127.0.0.1:3000/mcp"}}}
```
