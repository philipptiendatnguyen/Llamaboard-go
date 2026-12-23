# Llamaboard-go architecture and API

```
main.go        flags, auth/Host/Origin guard, CSP, REST routes, go:embed
desktop.go     native window, bridge to the page; shell.go: native features the page can ask for
endpoints.go   model servers and what they can do; providers.go: presets and native APIs; vault.go: keys
llama.go       requests, SSE reader, telemetry
effort.go      Low … Max: what each tier changes in a request
handoff.go     shared memory: builds every request from the transcript
run.go         one answer in the making: request, stream, tools, Ultracode
agent.go       JSONL sessions, approvals, event bus, summary; agents.go: helpers and their worktrees; board.go
meter.go       live numbers of a reply; usage.go: totals; sysmon*.go: load of this computer
inspect.go     the last requests, without secrets; lab.go: comparison and benchmark
notes.go       project notes; prefs.go: settings made in the app; backup.go: export, backup, diagnostics, updates
tools.go       tool registry, looking tools up; act.go: carrying them out; toolcall.go, dialect.go: calls written as text
policy.go      permission modes, risky commands; output.go: long output; procs.go: processes; web.go: pages, search
files.go       path sandbox (os.Root) and file tools; diff.go: Myers diff, patch; checkpoint.go: snapshots, going back
repo.go        git, pull requests, several repositories
instructions.go, hooks.go, skills.go, mcp.go   what a project and the user add; doctor.go: checks
doors.go       local API, JSON-RPC, remote control (qr.go); channels.go: Telegram, Discord, webhook, MCP; browser.go
schedule.go    tasks at set times; cli.go: -p
launch.go      finds or starts llama-server; discover.go: servers, models and binaries on this computer
web/           the page: plain ES modules, no build step (app.js starts it, core.js has the shared helpers)
*_test.go, test/ui.test.mjs, smoke.ps1, smoke.sh
```

State in `~/.obsidian-cc/`: `token`, `settings.json` (yours), `prefs.json`, `endpoints.json`, `usage.json`, `vault.json` (only
without a key store of the system), `schedules.json`,
`projects/<project>/<chat>.jsonl` with `MEMORY.md`, `blobs/` (file history) and `archive/`, and `removed/` for what a
reset moved aside. Files are replaced in one step, chats are only ever added to. Lines a version does not know are kept.

## Guard (every request)
`Host` must be loopback (or a local IP when LAN-bound). `Origin`, if sent, must equal `Host`.
`/api/*` and `/llm/*` need `Authorization: Bearer <token>`. No CORS headers, no cookies.

## Local API
Off until it is turned on in Settings, Remote. It listens at `127.0.0.1` on its own port, with a token of its own, and
offers the part of the routes below that a script needs. Permissions, hooks and checkpoints apply as in the window.

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:7778/api/sessions
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:7778/api/rpc -d '{"jsonrpc":"2.0","id":1,"method":"sessions.send","params":{"id":"SESSION","content":"Run the tests","agent":true,"wait":true}}'
```

`wait` holds the answer back until the run is over; without it, follow `GET /api/events` (SSE). A run that needs an
approval sends `approval`; answer with `approve`. The methods of `POST /api/rpc`, single or up to 100 in a batch:
`state` `running` `search` `sessions.list` `sessions.create` `sessions.get` `sessions.update` `sessions.archive`
`sessions.send` `sessions.cancel` `sessions.fork` `sessions.compact` `sessions.context` `sessions.checkpoints`
`sessions.rewind` `steer` `agents.list` `agents.do` `tools.list` `tools.call` `approve` `answer` `endpoints.list`
`endpoints.models` `endpoints.use` `board.list` `board.do` `diff` `skills.list` `usage`.
`tools.call` takes `{s,name,args}` and runs one tool in a session.

## `/llm/*`
Pass-through to the active server (its key is injected, yours is stripped):
`/v1/chat/completions /v1/responses /v1/embeddings /v1/audio/speech /v1/audio/transcriptions /v1/messages /v1/models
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
| GET running | | `{id:{since,pending}}` |
| POST sessions/{id}/send | `{content,attachments,parent,regenerate,continue,params,agent,system,choice,max_steps,wait}` | starts the reply; it arrives as events |
| POST steer | `{s,text}` | goes to the running reply before its next step, or starts one |
| PUT sessions/{id}/plan, POST sessions/{id}/dirs | `{text}` / `{path,remove}` | the plan / more folders of the chat |
| POST sessions/{id}/cancel, head, fork, compact | `{id}` | |
| POST sessions/{id}/edit, delete | `{id,content}` / `{id}` | edit adds a sibling reply; delete hides a message and its replies |
| GET sessions/{id}/memory | `?agent=1` | what the next request would hold, per depth, with token counts |
| PUT sessions/{id}/facts | `[{id,kind:fact\|constraint\|decision,text,msg}]` | |
| GET sessions/{id}/context | `?agent=1` | tokens by part, room for thinking and answer, tools held back |
| GET sessions/{id}/checkpoints | | |
| POST sessions/{id}/rewind | `{msg,dry}` | diff preview, or atomic restore |
| GET sessions/{id}/agents | | helpers with state, tokens and changes |
| POST sessions/{id}/agents/{agent}/{op} | op `stop send discard diff merge`, `{text}` | |
| GET sessions/{id}/export | `?format=md\|txt\|json&metrics=0` | file |
| POST import | exported JSON | session |
| GET search | `?q=` | `[{id,title,msg,role,text}]` |
| GET archive, POST archive/{id}/restore, DELETE archive/{id} | | DELETE removes for good |
| POST approve / answer / bus | `{id,allow,always}` / `{id,text}` / `{to,text}` | |
| POST count | `{s,text}` | `{n,exact}` |
| POST effort | a message that is not sent yet, with `s` (empty for a new chat) and `choice` | `{room:{n_ctx,used,exact,margin,free},efforts:[{tier,control,think,answer,level,cap,note}],…}`; `control` is what limits the reasoning: `cap level prompt default off unknown` |
| **Servers and models** | | |
| GET/POST endpoints, DELETE endpoints/{id} | `{id,name,url,kind,key,auth,default,n_ctx,vision,rate_in,rate_out,models:{name:{n_ctx,max_out,tools,vision,reasoning,prompt_cache,rate_in,rate_out,rate_cache}}}` | keys come back masked |
| GET providers, providers/local | | presets / servers that answer on this computer |
| POST providers/test | an endpoint that is not saved yet | `{ping_ms,info}` |
| GET vault, POST vault/unlock | `{passphrase}` | `{kind,name,locked}` |
| GET secrets, PUT secrets/{name} | `{value}`; `search telegram discord webhook` | whether they are set, never what they are |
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
| GET tree, file, files, diff, git | `?s=&path=`, files: `&q=` | |
| GET repos, git/diff | `?s=&root=` | repositories of the chat's folders with `+` and `-` |
| POST git/commit, git/branch, git/push | `{s,root,message,branch}` | |
| POST diff/hunk | `{s,path,hash,action:accept\|reject}` | |
| POST git/worktree | `{s,op:create\|switch\|remove,path,branch}` | |
| POST term, term/kill | `{s,cmd}` / `{id}` | output arrives as `term` events |
| GET procs, procs/{id}, spill/{id} | `?offset=` | processes, their output, and output too long for the chat |
| GET/POST board | `{op:add\|take\|done\|drop\|edit\|remove,id,text,note}` | the shared tasks |
| GET/PUT instructions | `{s,scope:user\|project,name,text}` | the files that are read before each message |
| GET/POST notes | `{op:add\|edit\|delete\|reset,id,text,pin}` | project notes and pinned facts |
| GET/PUT memory | `?s=` / `{text}` | the notes as one file |
| GET skills, GET hooks, POST hooks/trust | `{s,path,hash,allow}` | |
| GET mcp, PUT/DELETE mcp/{name} | `{command,args,env}` or `{url,headers,type}`, `rules:{tool:allow\|ask\|off}` | state, tools, prompts, resources |
| POST mcp/{name}/{op} | op `reconnect off rule prompt read` | |
| GET doctor | `?s=` | `[{name,state:ok\|warn\|fail\|off,text}]` |
| **App** | | |
| GET access, POST access/{api\|remote\|approve\|browser} | `{on,port,renew,public}` | the doors to the outside |
| GET channels, PUT channels/{kind}, POST channels/{kind}/{pair\|unpair\|test} | `{on,to,server,tool}` | |
| GET schedules, PUT/DELETE schedules/{id}, POST schedules/{id}/{run\|stop\|pause\|resume} | `{name,when,prompt,dir,model,effort,mode,max_steps}` | id `new` makes one |
| GET projects, projects/chats | `?path=` | projects opened lately, window only |
| GET/POST prefs | `{name:value}`, `null` removes | |
| GET/POST backup | `{app,schema,version,ts,prefs,endpoints}` | settings without keys |
| GET diagnostics | | text without chats, keys, names or addresses |
| GET data, POST data/reset | `{settings,chats}` | folder the files are in |
| POST update | | `{current,latest,url,newer}`; asks GitHub |
| POST pick, open, save, window, project, data/open | | native window only |

A choice is `{endpoint,model,effort:low|medium|high|extra|max,ultra,memory:off|lite|full|ultra}`. It is stored with the chat.

Events are `{s,type,data}`, where `s` is the chat, or empty for the whole app: `status msg delta stream progress phase
title meta todo plan diff term tool approval ask resolved notice agent board mcp schedule schedules lane bench telemetry
launch update window`. `stream` carries the live
numbers at most ten times a second.

## Chat files
One JSON object per line. A message holds `id parent role content reasoning calls model endpoint effort mode auto ts` and
`stats {prompt_n cache_n gen_n gen_tps peak_tps ttft_ms elapsed_ms reason_n reason_ms control think_cap saved_n cost source}`. `source` is
empty for numbers of the server, `client` for numbers measured here and `estimate` for estimated ones. Other lines hold
the title and settings of the chat, the plan, pinned facts, file snapshots and which branch is shown.

## Skills and hooks
`.llamaboard/skills/<name>/SKILL.md` in a project or in `~/.obsidian-cc/skills/`, with a YAML head: `description`,
`argument-hint`, `auto-invoke` and `menu` (`false` turns one off), `context: fork` (runs as an agent of its own),
`allowed-tools`, `model`. `$ARGUMENTS`, `$1` to `$9` and `${SKILL_DIR}` are filled in.

`.llamaboard/hooks.json` holds `{"PostToolUse":[{"matcher":"write|edit","command":"go vet ./..."}]}`. The events are
`SessionStart UserPromptSubmit PreToolUse PostToolUse PreCommit Stop SubagentStop`. `prompt` in place of `command` asks the
model of the chat. A command gets the event as JSON on its input. Exit code 2 stops the action and the
model reads why; after a tool, any failure hands the output to the model, so it can fix what a linter found. A command can
also answer with JSON: `decision` (`block`), `reason`, `additionalContext`.

## settings.json (user-level only: a cloned repo must not be able to add hooks or MCP servers unasked)
```json
{"upstream":"http://127.0.0.1:9931","api_key":"","presets":[{"name":"gpu","url":"http://host:8080","key":""}],
 "allow_paths":[],"deny_paths":["**/.env","**/*.pem"],"allow_cmds":["git status","go test*"],"deny_cmds":["*rm -rf /*"],
 "hooks":{"PreToolUse":[{"matcher":"shell","command":"my-check"}]},
 "mcp":{"files":{"command":"mcp-server","args":[]},"web":{"url":"http://127.0.0.1:3000/mcp"}}}
```
