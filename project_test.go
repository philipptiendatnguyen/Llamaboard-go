package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTextCalls(t *testing.T) {
	const want = `write {"content":"a \"b\"\nc","path":"x.txt"}`
	for name, text := range map[string]string{
		"tag":         `Sure. <tool_call>{"name":"write","arguments":{"path":"x.txt","content":"a \"b\"\nc"}}</tool_call>`,
		"no end":      `<tool_call>{"name": "write", "arguments": {"path": "x.txt", "content": "a \"b\"\nc"}}`,
		"parameters":  `<function_call>{"name":"write","parameters":{"path":"x.txt","content":"a \"b\"\nc"}}</function_call>`,
		"python":      `<tool_call>{'name': 'write', 'arguments': {'path': 'x.txt', 'content': 'a "b"\nc',}}</tool_call>`,
		"line break":  "<tool_call>{\"name\":\"write\",\"arguments\":{\"path\":\"x.txt\",\"content\":\"a \\\"b\\\"\nc\"}}</tool_call>",
		"no escape":   "<tool_call>{\"name\":\"write\",\"arguments\":{\"path\":\"x.txt\",\"content\":\"a \"b\"\nc\"}}</tool_call>",
		"xml":         "<tool_call>\n<function=write>\n<parameter=path>\nx.txt\n</parameter>\n<parameter=content>\na \"b\"\nc\n</parameter>\n</function>\n</tool_call>",
		"invoke":      `<invoke name="write"><parameter name="path">x.txt</parameter><parameter name="content">a "b"` + "\nc</parameter></invoke>",
		"function":    `<function=write>{"path":"x.txt","content":"a \"b\"\nc"}</function>`,
		"pairs":       "<tool_call>write\n<arg_key>path</arg_key>\n<arg_value>x.txt</arg_value>\n<arg_key>content</arg_key>\n<arg_value>a \"b\"\nc</arg_value>\n</tool_call>",
		"list":        `[TOOL_CALLS][{"name":"write","arguments":{"path":"x.txt","content":"a \"b\"\nc"}}]`,
		"args":        `[TOOL_CALLS]write[ARGS]{"path":"x.txt","content":"a \"b\"\nc"}`,
		"bare":        `{"name":"write","arguments":{"path":"x.txt","content":"a \"b\"\nc"}}`,
		"python tag":  `<|python_tag|>{"type":"function","name":"write","parameters":{"path":"x.txt","content":"a \"b\"\nc"}}`,
		"quotes":      "{\"name\":\"write\",\"arguments\":{\"content\":\"a \"b\"\nc\",\"path\":\"x.txt\"}}",
		"other names": `<tool_call>{"name":"Write_File","arguments":{"file_path":"x.txt","text":"a \"b\"\nc"}}</tool_call>`,
		"twice":       `<tool_call>{"name":"write","arguments":"{\"path\":\"x.txt\",\"content\":\"a \\\"b\\\"\\nc\"}"}</tool_call>`,
	} {
		calls := textCalls(text, builtinTools)
		if len(calls) != 1 {
			t.Errorf("%s: %d calls", name, len(calls))
			continue
		}
		c, err := fixCall(builtinTools, calls[0])
		if got := c.Function.Name + " " + c.Function.Arguments; err != nil || got != want {
			t.Errorf("%s: %s (%v)", name, got, err)
		}
	}
	for _, text := range []string{"", "plain", "{}", `{"name":"Anna","arguments":{}}`, `["read"]`, "Use `<function=…>` like this", `{"name":"read"}`} {
		if c := textCalls(text, builtinTools); c != nil {
			t.Errorf("%q is no call: %+v", text, c)
		}
	}
	if c := textCalls(`<tool_call>{"name":"read","arguments":{"path":"a"}}</tool_call><tool_call>{"name":"ls"}</tool_call>`, builtinTools); len(c) != 2 {
		t.Error("two calls", c)
	}
	for content, want := range map[string]string{
		"<tool_response name=\"read\">\n1\tpackage a\n2\n3\tvar x = 1\n</tool_response>": "package a\n\nvar x = 1",
		"<tool_response name=\"read\">": "",
		"1\tone":                        "1\tone",
	} {
		var c ToolCall
		c.Function.Name, c.Function.Arguments = "write", string(jsonOf(map[string]any{"path": "a.go", "content": content}))
		c, err := fixCall(builtinTools, c)
		if got := argsOf(c).Content; (err == nil) != (want != "") || err == nil && got != want {
			t.Errorf("copied reply: %q %v", got, err)
		}
	}
	if v, err := looseJSON(`{path:"x", old: 'a', "new":"b"}`); err != nil || len(v.(map[string]any)) != 3 {
		t.Error("bare keys", v, err)
	}
	if v, err := looseJSON(`{"path":"a.go","content":"x := T{"a"}}"}`); err == nil {
		t.Error("half a text was taken for all of it", v)
	}
	inner := "```json\n{\n  \"name\": \"edit\",\n  \"arguments\": {\n    \"new\": \"t.Errorf(\"%v, want 4\", got)\\n\tf(\"a\", \"b\")\",\n    \"old\": \"x\",\n    \"path\": \"a.go\"\n  }\n}\n```"
	if c := textCalls(inner, builtinTools); len(c) != 1 || argsOf(c[0]).New != "t.Errorf(\"%v, want 4\", got)\n\tf(\"a\", \"b\")" || argsOf(c[0]).Path != "a.go" {
		t.Errorf("quotes in code: %+v", c)
	}
	if c := textCalls(`{"name":"test","arguments":{"command":"go test ./..."}}`, builtinTools); len(c) != 1 {
		t.Error("a wrong name", c)
	} else if fixed, err := fixCall(builtinTools, c[0]); err != nil || fixed.Function.Name != "shell" {
		t.Error("a command under another name", fixed, err)
	}
	one, two := `{"name":"read","arguments":{"path":"a"}}`, `{"name":"ls","arguments":{}}`
	for _, text := range []string{one + "\n" + two, one + " " + two, "```json\n" + one + "\n" + two + "\n```", "```json\n" + one + "\n```\n\n```json\n" + two + "\n```"} {
		if c := textCalls(text, builtinTools); len(c) != 2 || c[1].Function.Name != "ls" {
			t.Errorf("%q: %+v", text, c)
		}
	}
	said := "Let us look at it first.\n\n```json\n" + one + "\n```"
	if textCalls(said, builtinTools) != nil || len(closingCall(said, nil, builtinTools)) != 1 || closingCall(said+"\nThat is how.", nil, builtinTools) != nil ||
		closingCall(said, []*Msg{{Calls: make([]ToolCall, 1)}}, builtinTools) != nil {
		t.Error("a call that closes the message")
	}
	if c := textCalls("```json\n"+one, builtinTools); len(c) != 1 {
		t.Error("the end of the block is missing", c)
	}
	if c := textCalls(one+"\nand then", builtinTools); c != nil {
		t.Error("prose is no call", c)
	}
}

func TestCallsAreChecked(t *testing.T) {
	fix := func(name, args string) (string, error) {
		c := ToolCall{}
		c.Function.Name, c.Function.Arguments = name, args
		c, err := fixCall(builtinTools, c)
		return c.Function.Arguments, err
	}
	for _, x := range [][3]string{
		{"read", `{"path":"a","offset":"12","limit":3.0}`, `{"limit":3,"offset":12,"path":"a"}`},
		{"read", `{"path":"a","offset":null}`, `{"path":"a"}`},
		{"shell", `{"command":"dir C:\Windows","background":"True"}`, `{"background":true,"command":"dir C:\\Windows"}`},
		{"todo", `{"todos":"[{\"text\":\"a\"}]"}`, `{"todos":[{"text":"a"}]}`},
		{"todo", `{"todos":{"text":"a"}}`, `{"todos":[{"text":"a"}]}`},
		{"write", `{"path":"a","content":"\ud83d\ude00\u00fc <b>"`, `{"content":"😀ü <b>","path":"a"}`},
	} {
		if got, err := fix(x[0], x[1]); err != nil || got != x[2] {
			t.Errorf("%s %s: %s (%v)", x[0], x[1], got, err)
		}
	}
	for args, why := range map[string]string{`{"path":"a"}`: "content is missing", `{"path":"a","content":"cut of`: "not a complete JSON", `[1]`: "not a complete JSON", ``: "is missing"} {
		if _, err := fix("write", args); err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "write(") {
			t.Errorf("%s: %v", args, err)
		}
	}
	if _, err := fix("teleport", "{}"); err == nil || !strings.Contains(err.Error(), "shell") {
		t.Error(err)
	}
}

// On a small context most tools are only named until the model asks for them.
func TestDeferredTools(t *testing.T) {
	f := newFake(t, "single", "m")
	step := 0
	f.reply = func(s *stream, _ map[string]any) {
		switch step++; step {
		case 1:
			s.call("tool_search", `{"query":"move a file"}`)
		case 2:
			s.call("move", `{"path":"a.txt","to":"b.txt"}`)
		default:
			s.text("done")
		}
	}
	s := testServer(t, f.URL)
	sess := files(t, s, map[string]string{"a.txt": "x"})
	say(t, s, sess.ID, SendReq{Content: "rename it", Agent: true})
	names := func(req map[string]any) string {
		b, _ := json.Marshal(req["tools"])
		return string(b)
	}
	reqs := f.sent()
	if len(reqs) != 3 || strings.Contains(names(reqs[0]), `"move"`) || !strings.Contains(names(reqs[0]), `"tool_search"`) || !strings.Contains(texts(reqs[0])[0], "move") {
		t.Fatal(len(reqs), names(reqs[0]))
	}
	if !strings.Contains(names(reqs[1]), `"move"`) || !strings.HasPrefix(names(reqs[1]), strings.TrimSuffix(names(reqs[0]), "]")) {
		t.Fatal("a loaded tool comes last, so that the server can reuse the start of the prompt")
	}
	if read(t, filepath.Join(sess.Root, "b.txt")) != "x" {
		t.Fatal("not moved")
	}
	c, err := s.agents.Context(context.Background(), sess.ID, true)
	must(t, err)
	used := 0
	for _, p := range c.(map[string]any)["parts"].([]map[string]any) {
		used += p["tokens"].(int)
	}
	if m := c.(map[string]any); used == 0 || used+m["think"].(int)+m["answer"].(int) > m["n_ctx"].(int) || m["deferred_tokens"].(int) <= 0 || m["error"] != nil {
		t.Fatal(used, m)
	}
	f.nctx = 1 << 20
	big := testServer(t, f.URL)
	sess = files(t, big, nil)
	say(t, big, sess.ID, SendReq{Content: "hi", Agent: true})
	reqs = f.sent()
	if all := names(reqs[len(reqs)-1]); !strings.Contains(all, `"move"`) || strings.Contains(all, "tool_search") {
		t.Fatal("with room for all of them, all are described")
	}
}

// A server that takes no tools gets them described in words, and earlier native calls are told in words as well.
func TestToolsInWords(t *testing.T) {
	f := newFake(t, "single", "m")
	f.refuse = map[string]string{"tools": "tools param requires --jinja flag"}
	step := 0
	f.reply = func(s *stream, _ map[string]any) {
		if step++; step == 1 {
			s.text(`<tool_call>{"name":"read_file","arguments":{"file_path":"a.txt"}}</tool_call>`)
		} else {
			s.text("it says hello")
		}
	}
	s := testServer(t, f.URL)
	sess := files(t, s, map[string]string{"a.txt": "hello"})
	native := &Msg{Parent: "", Role: "assistant", Calls: []ToolCall{{ID: "n1", Type: "function"}}}
	native.Calls[0].Function.Name, native.Calls[0].Function.Arguments = "ls", "{}"
	must(t, s.agents.add(sess.ID, native))
	must(t, s.agents.add(sess.ID, &Msg{Parent: native.ID, Role: "tool", CallID: "n1", Name: "ls", Content: "a.txt"}))
	got := say(t, s, sess.ID, SendReq{Content: "read it", Agent: true})
	reqs := f.sent()
	if len(reqs) != 3 || reqs[1]["tools"] != nil || got.Msgs[len(got.Msgs)-1].Content != "it says hello" {
		t.Fatal(len(reqs), got.Msgs[len(got.Msgs)-1].Content)
	}
	all := strings.Join(texts(reqs[2]), "\n")
	for _, want := range []string{"- read(path", `<tool_call>{"arguments":{},"name":"ls"}</tool_call>`, `<tool_response name="ls">`, `<tool_response name="read">`, "hello"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %s", want)
		}
	}
	if m := reqs[2]["messages"].([]any); strings.Contains(string(jsonOf(m)), `"role":"tool"`) {
		t.Error("a role the server does not know")
	}
}

func TestLookingInCircles(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	sess := files(t, s, map[string]string{"a.txt": "alpha text", "b.txt": "beta text"})
	step := 0
	f.reply = func(st *stream, _ map[string]any) {
		if step++; step == 4 {
			st.call("write", `{"path":"a.txt","content":"new text"}`)
		} else {
			st.call("read", []string{`{"path":"b.txt"}`, `{"path":"a.txt"}`}[step%2])
		}
	}
	got := say(t, s, sess.ID, SendReq{Content: "go", Agent: true})
	results := []string{}
	for _, m := range got.path(got.Head) {
		if m.Role == "tool" {
			results = append(results, m.Content)
		}
	}
	// a, b, a again, write, a with its new text, then the same two in turns until the run is stopped
	if len(results) != 10 || results[2] != unchanged || !strings.Contains(results[4], "new text") || results[5] != unchanged {
		t.Errorf("%d results: %q", len(results), results)
	}
}

func TestReminderToAct(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	sess := files(t, s, map[string]string{"a.txt": "hello"})
	reply := ""
	f.reply = func(st *stream, _ map[string]any) { st.text(reply) }
	for text, want := range map[string]int{"To fix `a.txt`, open it and change the line.": 2, "Hello! Use `go test` or `b.txt`.": 1} {
		reply = text
		before := len(f.sent())
		got := say(t, s, sess.ID, SendReq{Content: "fix it", Agent: true})
		if n := len(f.sent()) - before; n != want {
			t.Errorf("%q: %d requests, want %d", text, n, want)
		}
		if p := got.path(got.Head); want == 2 && (p[len(p)-2].Name != "nudge" || !p[len(p)-2].Auto) {
			t.Errorf("%+v", p[len(p)-2])
		}
	}
	reply = "See `a.txt`."
	before := len(f.sent())
	say(t, s, sess.ID, SendReq{Content: "a chat without tools"})
	if len(f.sent())-before != 1 {
		t.Error("a chat needs no tools")
	}
}

func TestInstructions(t *testing.T) {
	s := testServer(t, "http://127.0.0.1:1")
	top := t.TempDir()
	root := filepath.Join(top, "app", "web")
	must(t, os.MkdirAll(root, 0o755))
	must(t, os.Mkdir(filepath.Join(top, ".git"), 0o755))
	for p, text := range map[string]string{filepath.Join(s.home, "AGENTS.md"): "mine", filepath.Join(top, "CLAUDE.md"): "top rules", filepath.Join(root, "AGENTS.md"): "web rules", filepath.Join(root, "CLAUDE.md"): "web rules",
		filepath.Join(filepath.Dir(top), "AGENTS.md"): "not part of the repository"} {
		must(t, os.WriteFile(p, []byte(text), 0o644))
	}
	got := s.agents.guidance(root)
	if a, b, c := strings.Index(got, "mine"), strings.Index(got, "top rules"), strings.Index(got, "web rules"); a < 0 || b < a || c < b || strings.Count(got, "web rules") != 1 || strings.Contains(got, "not part") {
		t.Fatal(got)
	}
	s.setProject(root)
	if code, out := callAPI(t, s, "PUT", "/api/instructions", map[string]string{"Scope": "project", "Name": "LLAMABOARD.md", "Text": "first"}); code != 200 {
		t.Fatal(out)
	}
	if _, out := callAPI(t, s, "GET", "/api/instructions", nil); !strings.Contains(out, `"text":"first"`) {
		t.Fatal(out)
	}
	for _, bad := range []map[string]string{{"Scope": "project", "Name": "../x.md"}, {"Scope": "parent", "Name": "AGENTS.md"}} {
		if code, _ := callAPI(t, s, "PUT", "/api/instructions", bad); code == 200 {
			t.Error("accepted", bad)
		}
	}
}

func TestRecall(t *testing.T) {
	s := testServer(t, "http://127.0.0.1:1")
	st := s.store()
	must(t, st.addNote("The staging database runs on port 5433", false))
	old, err := st.create(Meta{Title: "Deploy"})
	must(t, err)
	must(t, s.agents.add(old.ID, &Msg{Role: "assistant", Content: "We moved the database to Frankfurt."}))
	got, err := st.recall(context.Background(), "where is the database?", "x")
	must(t, err)
	if !strings.Contains(got, "5433") || !strings.Contains(got, "Frankfurt") {
		t.Fatal(got)
	}
	if got, _ := st.recall(context.Background(), "database", old.ID); strings.Contains(got, "Frankfurt") {
		t.Fatal("the session itself is not an earlier one")
	}
}

type noShell struct{ Shell }

func TestProjectsAndMentions(t *testing.T) {
	s := testServer(t, "")
	first := s.project()
	files(t, s, map[string]string{"src/main_window.go": "x", "docs/window/old.md": "x", ".env": "x", "a.txt": "x"})
	code, out := callAPI(t, s, "GET", "/api/files?q=WINDOW", nil)
	if code != 200 || !strings.HasPrefix(strings.TrimSpace(out), `["src/main_window.go","docs/window/old.md"`) {
		t.Fatal(code, out)
	}
	if _, out = callAPI(t, s, "GET", "/api/files?q=env", nil); strings.Contains(out, ".env") {
		t.Fatal("a protected file was offered: " + out)
	}
	must(t, s.setProject(first))
	other := t.TempDir()
	must(t, s.setProject(other))
	if _, out = callAPI(t, s, "GET", "/api/projects", nil); strings.TrimSpace(out) != "[]" {
		t.Fatal("without a window no project can be opened: " + out)
	}
	s.shell = noShell{}
	if got := s.recent(); len(got) != 1 || got[0] != first {
		t.Fatal(got)
	}
	open := func(dir string) int {
		b, _ := json.Marshal(map[string]string{"name": dir})
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, httptest.NewRequest("POST", "/api/project", bytes.NewReader(b)))
		return w.Code
	}
	if open(t.TempDir()) == 200 {
		t.Fatal("a folder nobody has opened before")
	}
	if code := open(first); code != 200 || s.project() != first {
		t.Fatal(code, s.project())
	}
}
