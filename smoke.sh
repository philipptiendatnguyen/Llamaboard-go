#!/bin/sh
# Smoke test for Linux, macOS, Termux. Usage: sh smoke.sh [upstream] ; needs go (or EXE=path) and curl.
set -u
UP="${1:-http://127.0.0.1:9931}"; PORT="${PORT:-7788}"; TMP="$(mktemp -d)"; TOKEN="smoke-$$-$(date +%s)000000"
EXE="${EXE:-$TMP/etude}"
[ -x "$EXE" ] || (cd "$(dirname "$0")" && go build -trimpath -ldflags="-s -w" -o "$EXE" .) || exit 1
mkdir "$TMP/proj"
ETUDE_HOME="$TMP/home" "$EXE" --headless --addr "127.0.0.1:$PORT" --token "$TOKEN" --upstream "$UP" --project "$TMP/proj" >"$TMP/log" 2>&1 &
PID=$!
trap 'kill $PID 2>/dev/null' EXIT
for _ in 1 2 3 4 5 6 7 8 9 10; do curl -s -m 2 -o /dev/null "http://127.0.0.1:$PORT/" && break; sleep 1; done
FAIL=0
check() { # name expected-status path [json]
  if [ -n "${4:-}" ]; then
    code=$(curl -s -m 180 -o "$TMP/out" -w '%{http_code}' -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d "$4" "http://127.0.0.1:$PORT$3")
  else
    code=$(curl -s -m 30 -o "$TMP/out" -w '%{http_code}' -H "Authorization: Bearer $TOKEN" "http://127.0.0.1:$PORT$3")
  fi
  if [ "$code" = "$2" ]; then echo "ok    $1"; else echo "FAIL  $1 ($code)"; head -c 300 "$TMP/out"; echo; FAIL=$((FAIL+1)); fi
}
check static 200 /
check state 200 /api/state
check health 200 /llm/health
check tokenize 200 /llm/tokenize '{"content":"hello"}'
check chat 200 /llm/v1/chat/completions '{"messages":[{"role":"user","content":"ok?"}],"max_tokens":4}'
check messages 200 /llm/v1/messages '{"model":"x","max_tokens":4,"messages":[{"role":"user","content":"ok?"}]}'
check responses 200 /llm/v1/responses '{"model":"x","max_output_tokens":4,"input":"ok?"}'
TOKEN_OK="$TOKEN"; TOKEN=wrong; check 'auth required' 401 /api/state; TOKEN="$TOKEN_OK"
[ -r /proc/$PID/status ] && grep VmRSS /proc/$PID/status
echo "failed: $FAIL"
exit $FAIL
