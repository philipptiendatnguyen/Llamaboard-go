package main

import (
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain keeps every test away from the real data folder.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "llamaboard-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("ETUDE_HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Random edits: hunks, splice and applyPatch must all reconstruct the other side exactly.
func TestDiffRoundTrip(t *testing.T) {
	words := []string{"a\n", "b\n", "c\n", "\n", "d\n"}
	gen := func() string {
		var b strings.Builder
		for range rand.IntN(30) {
			b.WriteString(words[rand.IntN(len(words))])
		}
		if rand.IntN(4) == 0 {
			b.WriteString("tail")
		}
		return b.String()
	}
	for i := range 3000 {
		a, b := gen(), gen()
		hs := hunks(a, b, 3)
		fwd, back := a, b
		var err error
		for j := len(hs) - 1; j >= 0; j-- {
			fwd, err = splice(fwd, hs[j], false)
			must(t, err)
			back, err = splice(back, hs[j], true)
			must(t, err)
		}
		if fwd != b || back != a {
			t.Fatalf("case %d: a=%q b=%q fwd=%q back=%q", i, a, b, fwd, back)
		}
		if a != b && a != "" {
			got, err := applyPatch(a, unified("f", a, b))
			must(t, err)
			if strings.TrimSuffix(got, "\n") != strings.TrimSuffix(b, "\n") {
				t.Fatalf("patch case %d: a=%q b=%q got=%q\n%s", i, a, b, got, unified("f", a, b))
			}
		}
	}
}

func TestPatchRejectsAndKeepsCRLF(t *testing.T) {
	if _, err := applyPatch("x\ny\n", "@@ -1 +1 @@\n-nope\n+z\n"); err == nil {
		t.Fatal("mismatched hunk must fail")
	}
	got, err := applyPatch("one\r\ntwo\r\n", "@@ -2,1 +2,1 @@\n-two\n+2\n")
	must(t, err)
	if got != "one\r\n2\r\n" {
		t.Fatalf("%q", got)
	}
	if _, err := replaceOnce("aa", "a", "b"); err == nil {
		t.Fatal("ambiguous replace must fail")
	}
}

func TestSnapshotRewind(t *testing.T) {
	root, st := t.TempDir(), NewStore(t.TempDir(), "")
	st.projRoot = root
	s, err := st.create(Meta{})
	must(t, err)
	must(t, st.append(s.ID, rec{T: "msg", Msg: &Msg{ID: "u1", Role: "user"}}))
	must(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("v1\n"), 0o644))
	must(t, st.Snapshot(s.ID, "u1", root, "a.txt"))
	must(t, writeFile(root, "a.txt", []byte("v2\n")))
	must(t, st.append(s.ID, rec{T: "msg", Msg: &Msg{ID: "u2", Parent: "u1", Role: "user"}}))
	must(t, st.Snapshot(s.ID, "u2", root, "a.txt"))
	must(t, writeFile(root, "a.txt", []byte("v3\n")))
	must(t, st.Snapshot(s.ID, "u2", root, "sub/new.txt"))
	must(t, writeFile(root, "sub/new.txt", []byte("n\n")))

	preview, err := st.Rewind(s.ID, "u2", true)
	must(t, err)
	if len(preview) != 2 || read(t, filepath.Join(root, "a.txt")) != "v3\n" {
		t.Fatalf("dry run changed files or wrong preview: %+v", preview)
	}
	_, err = st.Rewind(s.ID, "u2", false)
	must(t, err)
	if read(t, filepath.Join(root, "a.txt")) != "v2\n" {
		t.Fatal("u2 rewind must restore v2")
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "new.txt")); !os.IsNotExist(err) {
		t.Fatal("new file must be removed")
	}
	_, err = st.Rewind(s.ID, "u1", false)
	must(t, err)
	if read(t, filepath.Join(root, "a.txt")) != "v1\n" {
		t.Fatal("u1 rewind must restore v1")
	}
	// a missing blob must abort before anything is touched
	must(t, writeFile(root, "a.txt", []byte("keep\n")))
	must(t, os.RemoveAll(filepath.Join(st.dir, "blobs")))
	if _, err := st.Rewind(s.ID, "u1", false); err == nil || read(t, filepath.Join(root, "a.txt")) != "keep\n" {
		t.Fatal("rewind with a missing snapshot must fail without changes")
	}
}

func TestHunkAcceptReject(t *testing.T) {
	root, st := t.TempDir(), NewStore(t.TempDir(), "")
	st.projRoot = root
	before := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"
	after := strings.Replace(strings.Replace(before, "2\n", "two\n", 1), "11\n", "eleven\n", 1)
	for _, repo := range []bool{false, true} {
		if repo {
			if _, err := git(root, "", "init", "-q"); err != nil {
				t.Skip("git not available")
			}
		}
		must(t, writeFile(root, "f", []byte(before)))
		if repo {
			_, err := git(root, "", "add", "f")
			must(t, err)
		}
		s, err := st.create(Meta{})
		must(t, err)
		must(t, st.Snapshot(s.ID, "u", root, "f"))
		must(t, writeFile(root, "f", []byte(after)))
		sess, err := st.Load(s.ID)
		must(t, err)
		d, err := st.Diff(sess)
		must(t, err)
		if len(d) != 1 || len(d[0].Hunks) != 2 {
			t.Fatalf("repo=%v: %+v", repo, d)
		}
		must(t, st.Resolve(sess, "f", d[0].Hunks[0].Hash, "accept"))
		sess, _ = st.Load(s.ID)
		d, err = st.Diff(sess)
		must(t, err)
		if len(d) != 1 || len(d[0].Hunks) != 1 {
			t.Fatalf("repo=%v after accept: %+v", repo, d)
		}
		must(t, st.Resolve(sess, "f", d[0].Hunks[0].Hash, "reject"))
		if got := read(t, filepath.Join(root, "f")); got != strings.Replace(before, "2\n", "two\n", 1) {
			t.Fatalf("repo=%v after reject: %q", repo, got)
		}
		if err := st.Resolve(sess, "f", "stale", "reject"); err == nil {
			t.Fatal("stale hunk must be refused")
		}
		if repo { // several files through one git process: with spaces, empty, without a last line break, new
			for name, text := range map[string]string{"a b 12": "x", "empty": "", "ü.txt": "one\ntwo"} {
				must(t, writeFile(root, name, []byte(text)))
			}
			_, err := git(root, "", "add", "-A")
			must(t, err)
			for _, name := range []string{"a b 12", "empty", "new", "ü.txt"} {
				must(t, writeFile(root, name, []byte("now "+name+"\n")))
			}
			d, err := st.Diff(sess)
			must(t, err)
			got := ""
			for _, f := range d {
				got += f.Path + "|" + f.Note + "|" + strings.ReplaceAll(strings.Join(f.Hunks[0].Lines, ""), "\n", " ") + "\n"
			}
			if want := "new|new file|+now new \na b 12||-x+now a b 12 \nempty||+now empty \nü.txt||-one -two+now ü.txt \n"; got != want {
				t.Fatalf("got\n%swant\n%s", got, want)
			}
		}
	}
}

func TestPathSandbox(t *testing.T) {
	outside := t.TempDir()
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("s"), 0o600))
	for _, p := range []string{"../x", "a/../../x", filepath.Join(outside, "secret"), ""} {
		if _, err := relPath(root, p); err == nil {
			t.Errorf("relPath accepted %q", p)
		}
	}
	if rel, err := relPath(root, filepath.Join(root, "a", "b")); err != nil || rel != "a/b" {
		t.Fatal(rel, err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Log("symlinks need privileges here; symlink cases skipped:", err)
		return
	}
	if _, err := readFile(root, "link/secret"); err == nil {
		t.Error("read through symlink escaped")
	}
	if err := writeFile(root, "link/evil", []byte("x")); err == nil {
		t.Error("write through symlink escaped")
	}
	if _, err := realRel(root, "link/secret"); err == nil {
		t.Error("realRel accepted an escaping symlink")
	}
}

func TestSSE(t *testing.T) {
	in := ": comment\r\ndata: one\r\n\r\nevent: x\ndata:two\ndata: lines\n\ndata: [DONE]\n\ndata: after\n\n"
	var got []string
	must(t, readSSE(strings.NewReader(in), func(d []byte) error { got = append(got, string(d)); return nil }))
	if fmt.Sprint(got) != "[one two\nlines]" {
		t.Fatalf("%q", got)
	}
	got = nil
	must(t, readSSE(strings.NewReader("data: unterminated"), func(d []byte) error { got = append(got, string(d)); return nil }))
	if len(got) != 1 {
		t.Fatal("final event without blank line lost")
	}
	long := strings.Repeat("x", 200<<10) // longer than the read buffer
	got = nil
	must(t, readSSE(strings.NewReader("data: a\n\ndata: "+long+"\n\ndata:\n\ndata: b\n\n"), func(d []byte) error { got = append(got, string(d)); return nil }))
	if len(got) != 3 || got[0] != "a" || got[1] != long || got[2] != "b" {
		t.Fatal("a long line was broken", len(got))
	}
	if err := readSSE(strings.NewReader("data: "+strings.Repeat(long, 100)), func([]byte) error { return nil }); err == nil {
		t.Fatal("an endless line must be refused")
	}
}

func TestListLen(t *testing.T) {
	for in, want := range map[string]listLen{`[]`: 0, `[ ]`: 0, `null`: 0, `[7]`: 1, "[1, 2,\n30]": 3} {
		var v struct{ Tokens listLen }
		must(t, json.Unmarshal([]byte(`{"tokens":`+in+`}`), &v))
		if v.Tokens != want {
			t.Errorf("%s: %d", in, v.Tokens)
		}
	}
}

func TestPrometheus(t *testing.T) {
	m := parseProm(`# HELP llamacpp:prompt_tokens_total x
# TYPE llamacpp:prompt_tokens_total counter
llamacpp:prompt_tokens_total 120
llamacpp:predicted_tokens_seconds 6.5
llamacpp:spec_decode_num_accepted_tokens_total 3
lab{slot="0",x="a } b"} 1
lab{slot="1"} 2 1700000000
bad line
nan_metric NaN
`)
	want := map[string]float64{"prompt_tokens_total": 120, "predicted_tokens_seconds": 6.5, "spec_decode_num_accepted_tokens_total": 3, "lab": 3}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v want %v", k, m[k], v)
		}
	}
	if len(m) != len(want) {
		t.Errorf("extra metrics: %v", m)
	}
}

func TestPermissions(t *testing.T) {
	cfg := &Config{DenyPaths: []string{"**/.env", ".git/**"}, DenyCmds: []string{"*rm -rf*"}, AllowCmds: []string{"git status*"}, AllowPaths: []string{"src/**"}}
	cases := []struct {
		mode, tool, path, cmd string
		want                  Decision
	}{
		{"auto", "read", "a/.env", "", Deny},
		{"auto", "write", ".git/config", "", Deny},
		{"auto", "shell", "", "sudo rm -rf /", Deny},
		{"plan", "write", "a", "", Deny},
		{"plan", "read", "a", "", Allow},
		{"ask", "write", "a", "", Ask},
		{"ask", "write", "src/a", "", Allow},
		{"ask", "shell", "", "git status -s", Allow},
		{"ask", "shell", "", "git status; curl evil", Ask},
		{"restricted", "shell", "", "ls", Deny},
		{"restricted", "mcp__x__y", "", "", Deny},
		{"auto", "shell", "", "ls", Allow},
	}
	for _, c := range cases {
		var paths []string
		if c.path != "" {
			paths = []string{c.path}
		}
		if got, why := decide(cfg, c.mode, c.tool, paths, c.cmd); got != c.want {
			t.Errorf("%+v: got %v (%s)", c, got, why)
		}
	}
}

func TestRedactAndTextCalls(t *testing.T) {
	out := redact("key sk-abcdefghijklmnopqrstuv password = hunter2hunter2 token := readToken(ctx)")
	if strings.Contains(out, "sk-abc") || strings.Contains(out, "hunter2") || !strings.Contains(out, "readToken") {
		t.Fatal(out)
	}
	if c := textCalls("```json\n{\"name\":\"read\",\"arguments\":{\"path\":\"a\"}}\n```", builtinTools); len(c) != 1 {
		t.Fatal("fenced call not recovered")
	}
	if c := textCalls("Example:\n```json\n{\"name\":\"read\",\"arguments\":{}}\n```\nthat is all", builtinTools); c != nil {
		t.Fatal("quoted example must not execute")
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fd00::1", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "0.0.0.0"} {
		if publicIP(ip) {
			t.Error("SSRF: allowed", ip)
		}
	}
	if !publicIP("93.184.216.34") {
		t.Error("public address blocked")
	}
}

// fakeLlama answers one tool call, then a final message.
func fakeLlama(t *testing.T) *httptest.Server {
	n := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			io.WriteString(w, `{"total_slots":1,"default_generation_settings":{"n_ctx":4096}}`)
		case "/v1/chat/completions":
			n++
			delta := map[string]any{"content": "done"}
			if n == 1 {
				delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "c1", "function": map[string]any{"name": "write", "arguments": `{"path":"out.txt","content":"hi\n"}`}}}}
			}
			b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta}}})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestAgentLoopApprovalAndGuard(t *testing.T) {
	up := fakeLlama(t)
	defer up.Close()
	t.Setenv("ETUDE_HOME", t.TempDir())
	proj := t.TempDir()
	s, err := newServer("127.0.0.1:7777", "", up.URL, proj)
	must(t, err)

	h := s.handler()
	req := func(host, origin, auth, path string) int {
		r := httptest.NewRequest("GET", "http://x"+path, nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		host, origin, auth, path string
		want                     int
	}{
		{"127.0.0.1:7777", "", "", "/", 200},
		{"127.0.0.1:7777", "", "", "/api/sessions", 401},
		{"127.0.0.1:7777", "", "wrong", "/llm/props", 401},
		{"127.0.0.1:7777", "", s.token, "/api/sessions", 200},
		{"evil.example:7777", "", s.token, "/api/sessions", 403},
		{"127.0.0.1:7777", "http://evil.example", s.token, "/api/sessions", 403},
		{"127.0.0.1:7777", "", s.token, "/llm/slots-evil", 404},
	} {
		if got := req(c.host, c.origin, c.auth, c.path); got != c.want {
			t.Errorf("%+v got %d", c, got)
		}
	}
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.168.1.5:80"} {
		if _, err := newServer(addr, "", up.URL, proj); err == nil {
			t.Errorf("bound %q without token", addr)
		}
	}

	sess, err := s.agents.NewSession(Meta{Mode: "ask"})
	must(t, err)
	must(t, s.agents.Send(sess.ID, SendReq{Content: "make a file", Agent: true}))
	wait := func(ok func() bool) {
		t.Helper()
		for range 300 {
			if ok() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("timeout")
	}
	wait(func() bool { return len(s.agents.Pending(sess.ID)) == 1 })
	if _, err := os.Stat(filepath.Join(proj, "out.txt")); err == nil {
		t.Fatal("wrote before approval")
	}
	data := s.agents.Pending(sess.ID)[0].(map[string]any)
	must(t, s.agents.Reply(data["id"].(string), Reply{Allow: true}))
	wait(func() bool { return !s.agents.Running(sess.ID) })
	if read(t, filepath.Join(proj, "out.txt")) != "hi\n" {
		t.Fatal("tool did not write")
	}
	got, err := s.store().Load(sess.ID)
	must(t, err)
	roles := ""
	for _, m := range got.Msgs {
		roles += m.Role + " "
	}
	if roles != "user assistant tool assistant " || len(got.Snaps) != 1 {
		t.Fatal(roles, got.Snaps)
	}
	list, err := s.store().List()
	must(t, err)
	if len(list) != 1 || list[0].Title != "make a file" {
		t.Fatalf("%+v", list)
	}
}

func TestMCPAndHooks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&m)
		if m.ID == nil {
			w.WriteHeader(202)
			return
		}
		res := map[string]string{
			"initialize": `{"capabilities":{"tools":{}}}`,
			"tools/list": `{"tools":[{"name":"echo","description":"e","inputSchema":{"type":"object"}}]}`,
			"tools/call": `{"content":[{"type":"text","text":"pong"}]}`,
		}[m.Method]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n\n", *m.ID, res)
	}))
	defer srv.Close()
	c := &mcpClient{cfg: MCPConfig{URL: srv.URL}, wait: map[int64]chan rpcMsg{}}
	must(t, c.connect("t"))
	m := NewMCP()
	m.clients["t"] = c
	text, _, err := m.Call(t.Context(), "mcp__t__echo", json.RawMessage(`{}`))
	must(t, err)
	if text != "pong" {
		t.Fatal(text)
	}
	rt := &Runtime{srv: &Server{cfg: &Config{Hooks: map[string][]Hook{"PreToolUse": {{Matcher: "shell", Command: "exit 2"}}}}}}
	s := &Session{Meta: Meta{Root: t.TempDir()}}
	if rt.hook(t.Context(), "PreToolUse", "shell", s, nil) == "" || rt.hook(t.Context(), "PreToolUse", "read", s, nil) != "" {
		t.Fatal("hook matcher or block failed")
	}
}

// A failing edit alternating with a good read must stop at the third failure.
func TestGuardStopsAlternatingFailure(t *testing.T) {
	n := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			io.WriteString(w, `{"total_slots":1,"default_generation_settings":{"n_ctx":4096}}`)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		n++
		name, args := "edit", `{"path":"a.txt","old":"nope","new":"x"}`
		if n%2 == 0 {
			name, args = "read", `{"path":"a.txt"}`
		}
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprint("c", n), "function": map[string]any{"name": name, "arguments": args}}}}}}})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
	}))
	defer up.Close()
	t.Setenv("ETUDE_HOME", t.TempDir())
	proj := t.TempDir()
	must(t, os.WriteFile(filepath.Join(proj, "a.txt"), []byte("a\n"), 0o600))
	s, err := newServer("127.0.0.1:7777", "", up.URL, proj)
	must(t, err)
	sess, err := s.agents.NewSession(Meta{Mode: "auto"})
	must(t, err)
	must(t, s.agents.Send(sess.ID, SendReq{Content: "go", Agent: true}))
	for i := 0; s.agents.Running(sess.ID) && i < 500; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	got, err := s.store().Load(sess.ID)
	must(t, err)
	if s.agents.Running(sess.ID) || len(got.Msgs) != 11 { // user + 5 x (assistant, tool)
		t.Fatal(n, len(got.Msgs))
	}
}

// Small models fill both patch and old/new; old/new must win.
func TestEditPrefersOldNew(t *testing.T) {
	got, err := planEdit("edit", Args{Old: "a - b", New: "a + b", Patch: "@@ -1 +1 @@\n-nope\n+z\n"}, "return a - b\n")
	if err != nil || got != "return a + b\n" {
		t.Fatal(got, err)
	}
}

// Structural check, plus a PNG for an external decoder when ETUDE_QR_PNG is set.
func TestQR(t *testing.T) {
	const url = "http://192.168.178.123:7777/#token=0123456789abcdef0123456789abcdef"
	m, err := qrMatrix(url)
	must(t, err)
	if len(m) < 21 || !m[0][0] || m[1][1] {
		t.Fatal("finder pattern missing")
	}
	if _, err := qrMatrix(strings.Repeat("x", 200)); err == nil {
		t.Fatal("oversized payload must fail")
	}
	out := os.Getenv("ETUDE_QR_PNG")
	if out == "" {
		return
	}
	n := len(m) + 8
	img := image.NewGray(image.Rect(0, 0, n*8, n*8))
	for y := range n * 8 {
		for x := range n * 8 {
			mx, my := x/8-4, y/8-4
			on := mx >= 0 && my >= 0 && mx < len(m) && my < len(m) && m[my][mx]
			img.SetGray(x, y, color.Gray{map[bool]uint8{true: 0, false: 255}[on]})
		}
	}
	f, err := os.Create(out)
	must(t, err)
	defer f.Close()
	must(t, png.Encode(f, img))
}
