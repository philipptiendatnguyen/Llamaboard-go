# Llamaboard-go architecture and API

```
etude-cc/
  main.go      flags, auth/Host/Origin guard, CSP, REST routes, go:embed
  llama.go     upstream config, proxy, SSE reader, Prometheus parser, telemetry
  agent.go     JSONL sessions, agent loop, approvals, event bus, compact, subagents
  tools.go     tool registry, permissions, redaction, shell, web_fetch, search
  diff.go      path sandbox (os.Root), Myers diff, patch, snapshots/rewind, git
  ext.go       hooks, skills, MCP client (stdio + Streamable HTTP), QR
  proc_*.go    process-tree kill, RSS
  web/         index.html style.css app.js chat.js ide.js panels.js md.js sw.js manifest.json icon.svg
  smoke.ps1 / smoke.sh, *_test.go
```

State: `~/.obsidian-cc/` holds `token`, `settings.json`, and `projects/<slug>/<sid>.jsonl`.

## Guard (every request)
`Host` must be loopback (or a local IP when LAN-bound). `Origin`, if sent, must equal `Host`.
`/api/*` and `/llm/*` need `Authorization: Bearer <token>`. No CORS headers, no cookies.

## `/llm/*`
Pass-through to the active llama-server (its key is injected, yours is stripped):
`/v1/chat/completions /v1/responses /v1/embeddings /v1/audio/speech /v1/messages /v1/models
/props /slots /metrics /health /models /models/load /models/unload /tokenize /detokenize
/apply-template /infill /rerank /tools`

## `/api/*`
| Method, path | Body / query | Returns |
|---|---|---|
| GET state | | project, upstream, presets, mode, server props, slash commands |
| POST upstream | `{name}` or `{url,key}` | state |
| GET events | | SSE: `delta msg status approval ask todo tool term diff agent telemetry` |
| GET/POST sessions | `{title,folder,root}` | list / session |
| GET/PATCH/DELETE sessions/{id} | `{title,folder,mode}` | DELETE archives |
| POST sessions/{id}/send | `{content,attachments,parent,regenerate,continue,params,agent,system}` | 202 |
| POST sessions/{id}/edit, delete | `{id,content}` / `{id}` | edit adds a sibling reply; delete hides a message and its replies |
| POST sessions/{id}/cancel, head, fork, compact | `{id}` | |
| GET sessions/{id}/checkpoints, context, export | `?format=md\|json` | |
| POST sessions/{id}/rewind | `{msg,dry}` | diff preview, or atomic restore |
| POST import | exported JSON | session |
| POST approve / answer / bus | `{id,allow,always}` / `{id,text}` / `{to,text}` | |
| GET tree, file, diff, git | `?s=&path=` | |
| POST diff/hunk | `{s,path,hash,action:accept\|reject}` | |
| POST git/worktree | `{s,op:create\|switch\|remove,path,branch}` | |
| POST term, term/kill | `{s,cmd}` / `{id}` | output arrives as `term` events |
| GET skills, hooks, mcp, remote | | |
| GET/PUT memory | `?s=` / `{s,text}` | |

## settings.json (user-level only: a cloned repo must not be able to add hooks or MCP servers)
```json
{"upstream":"http://127.0.0.1:9931","api_key":"","presets":[{"name":"gpu","url":"http://host:8080","key":""}],
 "allow_paths":[],"deny_paths":["**/.env","**/*.pem"],"allow_cmds":["git status","go test*"],"deny_cmds":["*rm -rf /*"],
 "hooks":{"PreToolUse":[{"matcher":"shell","command":"my-check"}]},
 "mcp":{"files":{"command":"mcp-server","args":[]},"web":{"url":"http://127.0.0.1:3000/mcp"}}}
```
