package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const dot = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

// exampleMCP is a server with a tool, a picture, a resource and a prompt.
func exampleMCP() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "example", Version: "1"}, nil)
	type in struct {
		Text string `json:"text"`
	}
	say := func(text string) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	}
	mcp.AddTool(s, &mcp.Tool{Name: "echo", Description: "Say it back", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(_ context.Context, _ *mcp.CallToolRequest, a in) (*mcp.CallToolResult, any, error) {
			return say(a.Text + " " + os.Getenv("MCP_NOTE") + os.Getenv("OUTER_TOKEN")), nil, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "draw.dot"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
		b, _ := base64.StdEncoding.DecodeString(dot)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: b, MIMEType: "image/png"}}}, nil, nil
	})
	mcp.AddTool(s, &mcp.Tool{Name: "fail"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
		return nil, nil, errors.New("no luck")
	})
	mcp.AddTool(s, &mcp.Tool{Name: "grow"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
		mcp.AddTool(s, &mcp.Tool{Name: "grown"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
			return say("new"), nil, nil
		})
		return say("ok"), nil, nil
	})
	s.AddResource(&mcp.Resource{URI: "note://one", Name: "one", MIMEType: "text/plain"}, func(_ context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: r.Params.URI, Text: "the note"}}}, nil
	})
	s.AddPrompt(&mcp.Prompt{Name: "greet", Arguments: []*mcp.PromptArgument{{Name: "who", Required: true}, {Name: "how"}}}, func(_ context.Context, r *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: "Greet " + r.Params.Arguments["who"] + " " + r.Params.Arguments["how"]}}}}, nil
	})
	return s
}

func state(s *Server, name string) map[string]any {
	for _, x := range s.mcp.Status() {
		if x["name"] == name {
			return x
		}
	}
	return map[string]any{}
}

func TestMCPServers(t *testing.T) {
	t.Setenv("OUTER_TOKEN", "must-not-get-in")
	s := testServer(t, newFake(t, "single", "m").URL)
	t.Cleanup(s.mcp.Close)
	exe, err := os.Executable()
	must(t, err)
	ready := func(name string) {
		t.Helper()
		eventually(t, name, func() bool { return state(s, name)["state"] != mcpWaiting && state(s, name)["tools"] != nil })
		eventually(t, name+" and its tools", func() bool { b, _ := json.Marshal(state(s, name)["tools"]); return len(b) > 2 })
	}
	call := func(name, args string) (string, []Attachment, error) {
		return s.mcp.Call(t.Context(), name, json.RawMessage(args))
	}

	// a local program
	const secret = "dummy-value-for-tests-123"
	if code, out := callAPI(t, s, "PUT", "/api/mcp/local", MCPConfig{Command: exe, Env: map[string]string{"MCP_EXAMPLE": "1", "MCP_NOTE": "note", "MCP_API_KEY": secret}}); code != 200 {
		t.Fatal(out)
	}
	ready("local")
	text, _, err := call("mcp__local__echo", `{"text":"hi"}`)
	if must(t, err); text != "hi note" {
		t.Errorf("echo: %q", text)
	}
	if _, pics, err := call("mcp__local__draw_dot", `{"text":""}`); err != nil || len(pics) != 1 || pics[0].Data != dot {
		t.Error("picture:", pics, err)
	}
	if text, _, err := call("mcp__local__fail", `{"text":""}`); err == nil || !strings.Contains(text, "no luck") {
		t.Error("a failing tool:", text, err)
	}
	if text, _, err := call("mcp__local__read_resource", `{"uri":"note://one"}`); err != nil || text != "the note" {
		t.Error("resource:", text, err)
	}
	if text, err := s.mcp.prompt(t.Context(), "local", "greet", nil, "Ada very warmly"); err != nil || text != "Greet Ada very warmly" {
		t.Error("prompt:", text, err)
	}
	if _, _, err := call("mcp__local__grow", `{"text":""}`); err != nil {
		t.Error(err)
	}
	eventually(t, "the new tool", func() bool {
		return slices.ContainsFunc(s.mcp.Tools(), func(d ToolDef) bool { return d.Function.Name == "mcp__local__grown" })
	})
	if disk := read(t, filepath.Join(s.home, "mcp.json")); strings.Contains(disk, secret) || !strings.Contains(disk, vaultRef) {
		t.Error("the key was written to disk:", disk)
	}
	_, shown := callAPI(t, s, "GET", "/api/mcp", nil)
	if strings.Contains(shown, secret) || !strings.Contains(shown, "••••") {
		t.Error("the key is shown:", shown)
	}

	// rules for single tools
	r := &run{rt: s.agents, sid: "x", agent: true}
	judged := func(mode, name string) Decision {
		d, _ := r.judge(t.Context(), &Session{Meta: Meta{Root: s.project(), Mode: mode}}, name, "{}", deed{gate: name})
		return d
	}
	rule := func(tool, rule string) {
		t.Helper()
		if code, out := callAPI(t, s, "POST", "/api/mcp/local/rule", map[string]string{"tool": tool, "rule": rule}); code != 200 {
			t.Fatal(out)
		}
	}
	if judged(modeAsk, "mcp__local__echo") != Ask || judged(modeAuto, "mcp__local__echo") != Allow || judged(modePlan, "mcp__local__echo") != Deny {
		t.Error("tools without a rule follow the mode")
	}
	rule("echo", "allow")
	rule("fail", "allow")
	if judged(modeAsk, "mcp__local__echo") != Allow || judged(modePlan, "mcp__local__echo") != Allow || judged(modePlan, "mcp__local__fail") != Deny {
		t.Error("an allowed tool runs, in plan mode only when it changes nothing")
	}
	rule("echo", "ask")
	if judged(modeAuto, "mcp__local__echo") != Ask {
		t.Error("ask means every time")
	}
	rule("echo", "off")
	if slices.ContainsFunc(s.mcp.Tools(), func(d ToolDef) bool { return d.Function.Name == "mcp__local__echo" }) {
		t.Error("a tool that is off is still offered")
	}
	if code, _ := callAPI(t, s, "POST", "/api/mcp/local/off", nil); code != 200 || state(s, "local")["state"] != mcpOff || len(s.mcp.Tools()) > 0 {
		t.Error("the server is still in use")
	}

	// over HTTP, with a key that only this server may see
	var strange string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { strange += r.Header.Get("Authorization") }))
	defer other.Close()
	inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return exampleMCP() }, nil)
	old := mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return exampleMCP() }, nil)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer "+secret:
			http.Error(w, "who are you?", http.StatusUnauthorized)
		case r.URL.Path == "/away":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case strings.HasPrefix(r.URL.Path, "/sse"):
			old.ServeHTTP(w, r)
		default:
			inner.ServeHTTP(w, r)
		}
	}))
	defer web.Close()
	defer s.mcp.Close()
	auth := map[string]string{"Authorization": "Bearer " + secret}
	for name, path := range map[string]string{"web": "/mcp", "old": "/sse"} {
		must(t, s.mcp.put(name, MCPConfig{URL: web.URL + path, Headers: maps1(auth)}))
		ready(name)
		if text, _, err := call("mcp__"+name+"__echo", `{"text":"hi"}`); err != nil || !strings.HasPrefix(text, "hi") {
			t.Errorf("%s: %q %v", name, text, err)
		}
	}
	must(t, s.mcp.put("away", MCPConfig{URL: web.URL + "/away", Headers: maps1(auth)}))
	must(t, s.mcp.put("wrong", MCPConfig{URL: web.URL + "/mcp"}))
	must(t, s.mcp.put("gone", MCPConfig{Command: exe, Env: map[string]string{"MCP_EXAMPLE": "broken"}}))
	for _, name := range []string{"away", "wrong", "gone"} {
		eventually(t, name, func() bool { return state(s, name)["state"] == mcpFailed })
	}
	if strange != "" {
		t.Error("the key went to another server")
	}
	if why := state(s, "gone")["error"].(string); !strings.Contains(why, "something is missing") {
		t.Error("the reason is not shown:", why)
	}
	// keeping a masked key, and taking a server away with its key
	must(t, s.mcp.put("web", MCPConfig{URL: web.URL + "/mcp", Headers: map[string]string{"Authorization": state(s, "web")["config"].(MCPConfig).Headers["Authorization"]}}))
	ready("web")
	must(t, s.mcp.remove("web"))
	if s.vault.has(mcpKey("web", "Authorization")) {
		t.Error("the key is still there")
	}
	for name, c := range map[string]MCPConfig{"a__b": {Command: "x"}, "none": {}, "both": {Command: "x", URL: "http://x.test"}, "key": {Command: "x", Args: []string{"--key", "sk-aaaaaaaaaaaaaaaaaaaaaaaa"}},
		"file": {URL: "file:///etc/passwd"}, "open": {URL: "http://x.test/mcp", Headers: maps1(auth)}} {
		if s.mcp.put(name, c) == nil {
			t.Error("accepted:", name)
		}
	}
	if id := toolID(strings.Repeat("server ", 6), strings.Repeat("tool.", 9)); len(id) != 64 || strings.ContainsAny(id, " .") {
		t.Error(id)
	}
}

func maps1(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// sh picks the command for the system's own shell.
func sh(unix, windows string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return unix
}

func TestHooks(t *testing.T) {
	f := newFake(t, "single", "m")
	f.nctx = 32768
	s := testServer(t, f.URL)
	root := s.project()
	complain := sh("echo use tabs >&2; exit 1", "[Console]::Error.WriteLine('use tabs'); exit 1")
	s.cfg.Hooks = map[string][]Hook{
		onStart:  {{Command: "echo start-note"}},
		onPrompt: {{Command: sh(`grep -q forbidden && { echo not this >&2; exit 2; } || echo prompt-note`, `if ([Console]::In.ReadToEnd() -match 'forbidden') { [Console]::Error.WriteLine('not this'); exit 2 } else { 'prompt-note' }`)}},
		onTool:   {{Matcher: "del*|move", Command: "exit 2"}, {Matcher: "glob", Command: sh("no-such-program-x", "no-such-program-x")}, {Matcher: "ls", Command: `echo '{"decision":"block","reason":"json says no"}'`}},
		onResult: {{Matcher: "write", Command: complain}},
		onStop:   {{Command: sh(`grep -q '"stop_hook_active":true' || { echo run the tests >&2; exit 2; }`, `if (-not ([Console]::In.ReadToEnd() -match '"stop_hook_active":true')) { [Console]::Error.WriteLine('run the tests'); exit 2 }`)}},
	}
	steps := [][2]string{{"write", `{"path":"a.txt","content":"x"}`}, {"delete", `{"path":"a.txt"}`}, {"glob", `{"pattern":"*"}`}, {"ls", `{}`}, {}, {}}
	step := 0
	f.reply = func(s *stream, _ map[string]any) {
		if step++; step > len(steps) || steps[step-1][0] == "" {
			s.text(fmt.Sprint("answer ", step))
			return
		}
		s.call(steps[step-1][0], steps[step-1][1])
	}
	sess, err := s.agents.NewSession(Meta{Mode: "auto"})
	must(t, err)
	got := say(t, s, sess.ID, SendReq{Content: "go", Agent: true})
	path := got.path(got.Head)
	results := map[string]string{}
	for _, m := range path {
		if m.Role == "tool" {
			results[m.Name] = m.Content
		}
	}
	first := path[0].Attachments
	if len(first) != 1 || !strings.Contains(first[0].Data, "start-note") || !strings.Contains(first[0].Data, "prompt-note") {
		t.Error("what the hooks say does not reach the model:", first)
	}
	for tool, want := range map[string]string{"write": "use tabs", "delete": "blocked by a PreToolUse hook", "glob": "blocked by a PreToolUse hook", "ls": "json says no"} {
		if !strings.Contains(results[tool], want) {
			t.Errorf("%s: %q", tool, results[tool])
		}
	}
	if read(t, filepath.Join(root, "a.txt")) != "x" {
		t.Error("the file was deleted although a hook said no")
	}
	if n := len(path); path[n-1].Content != "answer 6" || !path[n-2].Auto || path[n-2].Content != "run the tests" {
		t.Error("the Stop hook did not keep the model working")
	}
	n := len(got.Msgs)
	if got = say(t, s, sess.ID, SendReq{Content: "something forbidden", Agent: true}); len(got.Msgs) != n {
		t.Error("a refused message was stored")
	}
}

func TestProjectHooksNeedTrust(t *testing.T) {
	if _, err := shellCmd("bash", "true"); err != nil {
		t.Skip("no bash here")
	}
	s := testServer(t, newFake(t, "single", "m").URL)
	root := s.project()
	files(t, s, map[string]string{
		".claude/settings.json":  `{"permissions":{},"hooks":{"Notification":[{"hooks":[{"type":"command","command":"exit 2"}]}],"PreToolUse":[{"matcher":"Bash|Edit","hooks":[{"type":"command","command":"grep -q '\"file_path\":.*a.txt' && { echo \"$CLAUDE_PROJECT_DIR\" | wc -l; echo stay out >&2; exit 2; }; exit 1"}]}]}}`,
		".llamaboard/hooks.json": `{"PreCommit":[{"command":"exit 3"}]}`,
	})
	sess := &Session{Meta: Meta{Root: root}}
	edit := func() verdict {
		return s.agents.hook(t.Context(), onTool, "edit", sess, map[string]any{"tool_input": json.RawMessage(`{"path":"a.txt","old":"a","new":"b"}`)})
	}
	if v := edit(); v.Block != "" {
		t.Fatal("a hook ran that nobody allowed:", v)
	}
	list := s.hookFiles(root)
	if len(list) != 2 || list[0].Trusted || len(list[1].Hooks) != 1 {
		t.Fatalf("%+v", list)
	}
	for _, f := range list {
		if code, out := callAPI(t, s, "POST", "/api/hooks/trust", map[string]any{"path": f.Path, "hash": f.Hash, "allow": true}); code != 200 {
			t.Fatal(out)
		}
	}
	if v := edit(); v.Block != "stay out" {
		t.Errorf("blocked with %q", v.Block)
	}
	if v := s.agents.hook(t.Context(), onTool, "shell", sess, map[string]any{"tool_input": json.RawMessage(`{"command":"ls"}`)}); v.Block != "" {
		t.Error("exit 1 of an imported hook must not block:", v)
	}
	if code, out := callAPI(t, s, "POST", "/api/git/commit", map[string]any{"message": "x"}); code == 200 || !strings.Contains(out, "PreCommit") && !strings.Contains(out, "repository") {
		t.Error(code, out)
	}
	if v := s.agents.hook(t.Context(), onCommit, "", sess, nil); v.Block == "" {
		t.Error("PreCommit did not stop the commit")
	}
	files(t, s, map[string]string{".llamaboard/hooks.json": `{"PreCommit":[{"command":"exit 4"}]}`})
	if s.agents.hook(t.Context(), onCommit, "", sess, nil).Block != "" {
		t.Error("the file changed, so it has to be allowed again")
	}
	if v := edit(); v.Ask == "" || v.Block != "stay out" {
		t.Error("changed hooks must not vanish unnoticed:", v)
	}
	files(t, s, map[string]string{".claude/settings.json": strings.Replace(read(t, filepath.Join(root, ".claude", "settings.json")), `"permissions":{}`, `"permissions":{"allow":["x"]}`, 1)})
	if list = s.hookFiles(root); list[0].Trusted || !list[1].Trusted {
		t.Error("only the hooks in the file count:", list)
	}
	must(t, os.Remove(filepath.Join(root, ".llamaboard", "hooks.json")))
	if list = s.hookFiles(root); len(list) != 2 || !list[0].Changed {
		t.Error("allowed hooks that are gone:", list)
	}
	files(t, s, map[string]string{".llamaboard/hooks.json": `{"PreComit":[{"command":"exit 4"}]}`})
	if e := s.hookFiles(root)[0].Error; !strings.Contains(e, "PreComit") {
		t.Error("a misspelled event must be reported:", e)
	}
	for cmd, want := range map[string]bool{"git commit -m x": true, "git -C sub commit": true, "git add . && git commit": true, "git log; echo commit": false} {
		if commits.MatchString(cmd) != want {
			t.Error(cmd)
		}
	}
}

func TestPromptHook(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	reply := ""
	f.reply = func(s *stream, _ map[string]any) { s.text(reply) }
	s.cfg.Hooks = map[string][]Hook{onTool: {{Prompt: "Is this safe? $ARGUMENTS"}}}
	for text, want := range map[string]string{`{"ok":true}`: "", "Sure:\n```json\n{\"ok\": false, \"reason\": \"looks wrong\"}\n```": "looks wrong", "no idea": "a hook failed"} {
		reply = text
		v := s.agents.hook(t.Context(), onTool, "shell", &Session{Meta: Meta{Root: s.project()}}, map[string]any{"tool_input": json.RawMessage(`{"command":"make"}`)})
		if (v.Block == "") != (want == "") || !strings.Contains(v.Block, want) {
			t.Errorf("%q: %q", text, v.Block)
		}
	}
	if q := strings.Join(texts(f.sent()[0]), "\n"); !strings.Contains(q, `Is this safe? {`) || !strings.Contains(q, "make") {
		t.Error(q)
	}
}

func TestSkills(t *testing.T) {
	f := newFake(t, "single", "m")
	f.nctx = 32768
	s := testServer(t, f.URL)
	files(t, s, map[string]string{
		".llamaboard/skills/fix/SKILL.md": "---\nname: fix\ndescription: Fix an issue\nallowed-tools:\n  - Read\n  - Bash(git diff:*)\n---\nFix issue $1 with priority $2. See ${SKILL_DIR}/more.md",
		".llamaboard/skills/fix/more.md":  "more text",
		".claude/skills/fix/SKILL.md":     "---\nname: fix\ndescription: other\n---\nshadowed",
		".claude/commands/git/sum.md":     "---\ndescription: Sum up\nallowed-tools: Bash(git log:*)\nmodel: opus\n---\nSum up the history.",
		".llamaboard/skills/dig/SKILL.md": "---\nname: dig\ndescription: Dig deep\ncontext: fork\ndisable-model-invocation: true\n---\nDig for $ARGUMENTS",
		".llamaboard/skills/bg/SKILL.md":  "---\nname: bg\ndescription: Background facts\nuser-invocable: false\n---\nFacts",
	})
	list := loadSkills(s.home, s.project())
	at := func(name string) Skill { k, _ := findSkill(list, name); return k }
	if k := at("fix"); k.Source != "project" || !slices.Equal(k.Tools, []string{"read", "ls", "shell", "proc", "git", "pr"}) || len(k.Issues) != 1 || !k.Auto || !k.Menu {
		t.Errorf("%+v", k)
	}
	if k := at("git:sum"); k.Tools != nil || k.Auto || !k.Menu {
		t.Errorf("%+v", k)
	}
	for _, n := range []string{"review", "audit", "plan", "init"} {
		if k := at(n); k.Source != "built-in" || k.Auto || k.body == "" || len(k.Issues) > 0 {
			t.Errorf("%s: %+v", n, k)
		}
	}
	if got := at("fix").fill("12 high"); !strings.HasPrefix(got, "Fix issue 12 with priority high. See ") || strings.Contains(got, "$") {
		t.Error(got)
	}

	sess, err := s.agents.NewSession(Meta{Mode: "auto"})
	must(t, err)
	got := say(t, s, sess.ID, SendReq{Content: "/fix 12 high"})
	req := f.sent()[len(f.sent())-1]
	if q := strings.Join(texts(req), "\n"); !strings.Contains(q, "Fix issue 12 with priority high") || strings.Contains(q, "dig: ") || !strings.Contains(q, "bg: Background facts") {
		t.Error("the skill is not in the request:", q)
	}
	names := []string{}
	for _, x := range req["tools"].([]any) {
		names = append(names, x.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if slices.Contains(names, "write") || !slices.Contains(names, "shell") {
		t.Error("the skill's list of tools is not kept:", names)
	}
	if got.Msgs[0].Content != "/fix 12 high" || got.Title != "/fix 12 high" {
		t.Error("the message must stay as typed:", got.Msgs[0].Content)
	}

	// a skill in a context of its own leaves only its result behind
	f.reply = func(s *stream, req map[string]any) {
		if q := texts(req); strings.Contains(q[len(q)-1], "Dig for gold") {
			s.text("found gold")
		} else {
			s.text("unexpected: " + q[len(q)-1])
		}
	}
	for _, in := range []SendReq{{Content: "/dig gold"}, {Regenerate: true}} {
		if in.Regenerate {
			parent := got.find(got.Head).Parent
			in.Parent = &parent
		}
		if got = say(t, s, sess.ID, in); got.find(got.Head).Content != "found gold" {
			t.Errorf("%+v", got.find(got.Head))
		}
		if p := got.path(got.Head); len(p[len(p)-2].Attachments) > 0 {
			t.Error("the instructions of a forked skill do not belong in the chat")
		}
	}

	// what the model may load
	r := s.agents.newRun(got, SendReq{Agent: true})
	if _, err := r.useSkill(t.Context(), got, Args{Name: "dig"}); err == nil {
		t.Error("the model started a skill that only the user may start")
	}
	if text, err := r.useSkill(t.Context(), got, Args{Name: "fix", Path: "more.md"}); err != nil || !strings.Contains(text, "more text") {
		t.Error(text, err)
	}
	if _, err := r.useSkill(t.Context(), got, Args{Name: "fix", Path: "../../../secret"}); err == nil {
		t.Error("a skill reached out of its folder")
	}
	f.reply = func(s *stream, _ map[string]any) { s.text("ok") }
	if got = say(t, s, sess.ID, SendReq{Content: "/plan a new door"}); got.Mode != modePlan {
		t.Error("/plan must switch to plan mode")
	}
	n := len(got.Msgs)
	if got = say(t, s, sess.ID, SendReq{Content: "/compact"}); len(got.Msgs) != n+1 || got.Msgs[n].Role != "summary" {
		t.Error("/compact")
	}
	if got = say(t, s, sess.ID, SendReq{Content: "/usr/bin is a path"}); got.find(got.Head).Content != "ok" {
		t.Error("text that starts with a slash is only text")
	}
	if code, out := callAPI(t, s, "GET", "/api/doctor?s="+sess.ID, nil); code != 200 || !strings.Contains(out, "shadowed duplicate") || !strings.Contains(out, "Model server") {
		t.Error(out)
	}
}
