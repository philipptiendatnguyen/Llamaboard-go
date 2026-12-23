package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Data written by v1.0.3 must load, keep its bytes and carry on working.
func TestOldDataLoadsUnchanged(t *testing.T) {
	f := newFake(t, "single", "m")
	home, proj := t.TempDir(), t.TempDir()
	proj, err := filepath.EvalSymlinks(proj)
	must(t, err)
	t.Setenv("ETUDE_HOME", home)
	put := func(path, text string) {
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(t, os.WriteFile(path, []byte(text), 0o600))
	}
	put(filepath.Join(home, "token"), "0123456789abcdef0123456789abcdef")
	put(filepath.Join(home, "settings.json"), `{"upstream":"`+f.URL+`","mode":"plan","presets":[{"name":"Old box","url":"http://10.0.0.2:8080","key":"old-preset-key-1234"}],"deny_paths":["x"]}`)
	put(filepath.Join(home, "state.json"), `{"upstream":"`+f.URL+`","last_model":"m","project":"C:\\old","model_dirs":["D:\\m"]}`)
	dir := filepath.Join(home, "projects", slug(proj))
	put(filepath.Join(dir, "MEMORY.md"), "- uses tabs\n")
	old := `{"t":"meta","meta":{"title":"Old chat","folder":"Work","mode":"auto","id":"67a-1"}}
{"t":"msg","msg":{"id":"u1","parent":"","role":"user","content":"hello","ts":1700000000}}
{"t":"msg","msg":{"id":"a1","parent":"u1","role":"assistant","content":"hi","model":"m","stats":{"prompt_n":10,"cache_n":2,"gen_n":3,"prompt_tps":50,"gen_tps":7,"ttft_ms":200,"elapsed_ms":900},"ts":1700000001}}
{"t":"todo","todos":[{"text":"x","status":"pending"}]}
{"t":"msg","msg":{"id":"a2","parent":"u1","role":"assi`
	file := filepath.Join(dir, "67a-1.jsonl")
	put(file, old)

	s, err := newServer("127.0.0.1:0", "", "", proj)
	must(t, err)
	if s.token != "0123456789abcdef0123456789abcdef" || s.cfg.Mode != "plan" || s.up().URL() != f.URL || loadState(home).ModelDirs[0] != `D:\m` {
		t.Fatal("settings of the old version were not taken over")
	}
	if l := s.eps.list(); len(l) != 2 || l[1].Name != "Old box" || !l[1].Fixed || strings.Contains(fmt.Sprint(l), "old-preset-key") {
		t.Fatalf("%+v", l)
	}
	metas, err := s.store().List()
	must(t, err)
	if len(metas) != 1 || metas[0].Title != "Old chat" || metas[0].Folder != "Work" {
		t.Fatalf("%+v", metas)
	}
	sess, err := s.store().Load("67a-1")
	must(t, err)
	if len(sess.Msgs) != 2 || sess.Head != "a1" || sess.Mode != "auto" || sess.find("a1").Stats.GenPS != 7 || len(sess.Todos) != 1 {
		t.Fatalf("%+v", sess)
	}
	got := say(t, s, "67a-1", SendReq{Content: "still there?"})
	if len(got.Msgs) != 4 || got.find(got.Head).Content != "ok" || got.Title != "Old chat" {
		t.Fatalf("%+v", got)
	}
	if now := read(t, file); !strings.HasPrefix(now, old+"\n{") {
		t.Fatal("the old records were rewritten")
	}
	if sent := strings.Join(texts(f.sent()[0]), "|"); !strings.Contains(sent, "user: hello|assistant: hi|user: still there?") {
		t.Fatal(sent)
	}
	s.tally.flush()
}

func TestDamagedFilesAreKeptAside(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "prefs.json")
	for text, want := range map[string]any{`{"schema":1,"values":{"theme":"light"}}`: "light", `{"schema":1,"val`: nil, `{"schema":99,"values":{"theme":"dark"}}`: "dark"} {
		must(t, os.WriteFile(path, []byte(text), 0o600))
		p, err := newPrefs(home)
		must(t, err)
		baks, _ := filepath.Glob(path + ".*.bak")
		if p.all()["theme"] != want || (len(baks) == 1) != (text[:12] != `{"schema":1,` || want == nil) {
			t.Errorf("%s: %v, %d copies", text, p.all(), len(baks))
		}
		for _, b := range baks {
			if read(t, b) != text {
				t.Error("the copy differs")
			}
			os.Remove(b)
		}
	}
	p, err := newPrefs(home)
	must(t, err)
	must(t, p.set(map[string]any{"theme": nil, "poll_ms": 100.0, "log_level": "debug"}))
	if v := p.all(); v["theme"] != nil || p.num("poll_ms", 1000, 500, 60000) != 500 || logLevel.Level().String() != "DEBUG" {
		t.Fatal(v, logLevel.Level())
	}
	if p.set(map[string]any{"big": strings.Repeat("x", maxPrefs)}) == nil || p.all()["big"] != nil {
		t.Fatal("oversized settings accepted")
	}
	p.clear()
	again, err := newPrefs(home)
	must(t, err)
	if again.all()["log_level"] != "debug" {
		t.Fatal("clear only forgets the values in memory; the file is moved by reset")
	}
}

func TestEndpoints(t *testing.T) {
	remote, ollama := newFake(t, "openai", "gpt-x"), newFake(t, "ollama", "qwen3:8b", "other")
	s := testServer(t, "http://127.0.0.1:1")
	const key = "secret-key-value-42"
	add := func(e Endpoint) string { id, err := s.eps.put(e); must(t, err); return id }
	id := add(Endpoint{Name: "Remote", URL: remote.URL + "/v1/", Key: key, RateIn: 2, RateOut: 8})
	oid := add(Endpoint{Name: "Ollama", URL: ollama.URL})
	for _, bad := range []Endpoint{{Name: "", URL: "http://x"}, {Name: "a", URL: "ftp://x"}, {Name: "a", URL: "http://u:p@x"}, {Name: "a", URL: "http://x", Kind: "zzz"}, {Name: "a", URL: "http://x", RateIn: -1}, {ID: "ep-nope", Name: "a", URL: "http://x"}} {
		if _, err := s.eps.put(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	m, err := s.look(context.Background(), id)
	must(t, err)
	if !m.Online || m.Info.Kind != kindOpenAI || m.Info.Model != "gpt-x" || m.Info.NCtx != 4096 || m.Info.Caps.Load || m.Key != "••••e-42" || !m.HasKey || m.Ping < 0 {
		t.Fatalf("%+v", m)
	}
	if m, err = s.look(context.Background(), oid); err != nil || m.Info.Kind != kindOllama || !m.Info.Caps.Load || m.Info.Models[0].Quant != "Q4_K_M" || !m.Info.Think.Thinks || m.Info.Vision == nil || !*m.Info.Vision {
		t.Fatalf("%+v %v", m, err)
	}
	if m, err = s.look(context.Background(), localID); err != nil || m.Online || m.Error == "" {
		t.Fatalf("a closed port must be reported as offline: %+v %v", m, err)
	}

	// The masked key stands for the stored one, but only for the same address.
	edit := Endpoint{ID: id, Name: "Renamed", URL: remote.URL, Key: "••••e-42"}
	add(edit)
	up, err := s.eps.get(id)
	must(t, err)
	if _, k := up.get(); k != key {
		t.Fatal("the key was lost on a rename")
	}
	edit.URL = "http://elsewhere.example"
	if _, err := s.eps.put(edit); err == nil {
		t.Fatal("the key must not follow another address")
	}
	t.Setenv("TEST_MODEL_KEY", "from-the-environment")
	env := add(Endpoint{Name: "Env", URL: remote.URL, Key: "env:TEST_MODEL_KEY"})
	up, err = s.eps.get(env)
	must(t, err)
	if _, k := up.get(); k != "from-the-environment" || !strings.Contains(read(t, filepath.Join(s.home, "endpoints.json")), "env:TEST_MODEL_KEY") {
		t.Fatal("the key must come from the environment and only its name be stored")
	}
	if _, err := s.eps.get(add(Endpoint{Name: "Unset", URL: remote.URL, Key: "env:NOT_SET_ANYWHERE"})); err == nil || !strings.Contains(err.Error(), "NOT_SET_ANYWHERE is not set") {
		t.Fatal(err)
	}

	// A chat keeps its server when another one becomes the active one, and its cost follows the rate.
	add(Endpoint{ID: id, Name: "Remote", URL: remote.URL, Key: "••••e-42", RateIn: 2, RateOut: 8})
	_, err = s.eps.use(oid)
	must(t, err)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	got := say(t, s, sess.ID, SendReq{Content: "hi", Choice: &Choice{Endpoint: id, Model: "gpt-x"}})
	if r := got.find(got.Head); r.Endpoint != id || r.Stats.Cost != (15*2+1*8)/1e6 || s.up().ep.ID != oid {
		t.Fatalf("%+v %+v", r, r.Stats)
	}
	must(t, s.eps.remove(id))
	if s.eps.remove(localID) == nil || s.eps.remove("preset-1") == nil {
		t.Fatal("removed a built-in entry")
	}
	must(t, s.eps.remove(oid))
	if s.up().ep.ID != localID {
		t.Fatal("removing the active server must fall back to the local one")
	}
	reopened, err := newEndpoints(s.home, s.cfg, s.vault)
	must(t, err)
	if n := len(reopened.saved()); n != 2 {
		t.Fatal(n, "entries after a restart")
	}
}

func TestLoadingTwiceIsFine(t *testing.T) {
	f := newFake(t, "llama", "a", "b")
	u, err := NewUpstream(f.URL, "")
	must(t, err)
	for _, step := range []struct {
		model string
		on    bool
	}{{"a", true}, {"b", true}, {"b", true}, {"b", false}, {"b", false}} {
		must(t, u.SetLoaded(context.Background(), step.model, step.on))
	}
	info, err := u.ready(context.Background(), "a", func(string) {})
	must(t, err)
	if info.Model != "a" || info.NCtx != 4096 {
		t.Fatalf("%+v", info)
	}
	if _, err := u.ready(context.Background(), "gone", func(string) {}); err == nil || !strings.Contains(err.Error(), "gone is not on this server") {
		t.Fatal(err)
	}
}

func TestBackupRoundTrip(t *testing.T) {
	a := testServer(t, "http://127.0.0.1:1")
	id, err := a.eps.put(Endpoint{Name: "Box", URL: "https://api.example.com", Key: "literal-key-123456", RateIn: 1})
	must(t, err)
	_, err = a.eps.put(Endpoint{Name: "Env", URL: "https://b.example.com", Key: "env:BOX_KEY"})
	must(t, err)
	must(t, a.prefs.set(map[string]any{"theme": "light", "prompts": []any{"p"}, "history": []any{"typed text"}}))
	code, text := callAPI(t, a, "GET", "/api/backup", nil)
	if code != 200 || strings.Contains(text, "literal-key") || strings.Contains(text, "typed text") || !strings.Contains(text, "env:BOX_KEY") || !strings.Contains(text, `"schema":1`) {
		t.Fatal(code, text)
	}
	var b Backup
	must(t, json.Unmarshal([]byte(text), &b))

	must(t, a.prefs.set(map[string]any{"theme": "dark", "extra": true}))
	must(t, a.restore(b))
	if v := a.prefs.all(); v["theme"] != "light" || v["extra"] != nil || v["history"] == nil {
		t.Fatal(v)
	}
	if e := a.eps.saved(); len(e) != 2 || e[0].ID != id || e[0].Key != "vault:3456" || !a.vault.has(id) {
		t.Fatalf("restoring on the same computer must keep the keys: %+v", e)
	}
	other := testServer(t, "http://127.0.0.1:1")
	if code, text := callAPI(t, other, "POST", "/api/backup", b); code != 200 || len(other.eps.saved()) != 2 || other.prefs.all()["theme"] != "light" {
		t.Fatal(code, text)
	}
	for name, change := range map[string]func(*Backup){
		"newer format": func(b *Backup) { b.Schema = 2 },
		"other app":    func(b *Backup) { b.App = "x" },
		"bad server":   func(b *Backup) { b.Endpoints = []Endpoint{{Name: "x", URL: "file:///etc"}} },
	} {
		bad := b
		bad.Prefs = map[string]any{"theme": "broken"}
		change(&bad)
		if other.restore(bad) == nil || other.prefs.all()["theme"] != "light" || len(other.eps.saved()) != 2 {
			t.Error(name, "was accepted or changed something")
		}
	}
}

func TestExports(t *testing.T) {
	s := testServer(t, "http://127.0.0.1:1")
	sess, err := s.store().create(Meta{Title: "Tour"})
	must(t, err)
	call := ToolCall{ID: "c"}
	call.Function.Name, call.Function.Arguments = "shell", "{\"command\":\"echo ```\"}"
	for _, m := range []*Msg{{ID: "u", Role: "user", Content: "q", Attachments: []Attachment{{Type: "text", Name: "a.go", Data: "secretdata"}}},
		{ID: "x", Parent: "u", Role: "user", Auto: true, Content: "nudge"},
		{ID: "a", Parent: "x", Role: "assistant", Model: "dir/Alpha.gguf", Content: "r", Calls: []ToolCall{call}, Stats: &Stats{GenN: 5, PromptN: 7, GenPS: 4.25, TTFTMs: 1500, ElapsedMs: 3000}}} {
		must(t, s.store().append(sess.ID, rec{T: "msg", Msg: m}))
	}
	get := func(q string) string {
		code, text := callAPI(t, s, "GET", "/api/sessions/"+sess.ID+"/export?"+q, nil)
		if code != 200 {
			t.Fatal(q, code, text)
		}
		return text
	}
	md := get("format=md")
	for _, want := range []string{"# Tour", "## You", "## Alpha", "*4.2 tok/s, 7 prompt + 5 generated tokens, first token after 1.5 s, 3.0 s in total*", "[attached: a.go]", "echo '''"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown misses %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "nudge") || strings.Contains(get("format=md&metrics=0"), "tok/s") || strings.Contains(get("format=txt"), "##") {
		t.Error("export options ignored")
	}
	if strings.Contains(get("format=json&metrics=0"), "gen_tps") || !strings.Contains(get("format=json"), "gen_tps") {
		t.Error("json metrics")
	}
	var back Session
	must(t, json.Unmarshal([]byte(get("format=json")), &back))
	in, err := s.store().Import(back)
	must(t, err)
	if len(in.Msgs) != 3 || in.Head != "a" || in.Title != "Tour" || in.ID == sess.ID {
		t.Fatalf("%+v", in)
	}

	rows, err := csv.NewReader(strings.NewReader(usageCSV([]usageRow{{Name: "=HYPERLINK(1)", Model: "a,b", Requests: 2, Gen: 30, GenSec: 3, Cost: .5}}))).ReadAll()
	must(t, err)
	if len(rows) != 2 || rows[1][0] != "'=HYPERLINK(1)" || rows[1][1] != "a,b" || rows[1][6] != "10.00" {
		t.Fatal(rows)
	}
}

func TestUsageSurvivesARestart(t *testing.T) {
	home := t.TempDir()
	u, err := newUsageBook(home)
	must(t, err)
	ep := Endpoint{ID: "e", Name: "Box"}
	u.add(ep, "m", &Stats{PromptN: 100, CacheN: 20, GenN: 50, GenPS: 10, Cost: .25})
	u.add(ep, "m", &Stats{PromptN: 1, GenN: 50, GenPS: 5})
	u.add(ep, "n", &Stats{GenN: 1})
	u.flush()
	v, err := newUsageBook(home)
	must(t, err)
	if len(v.run) != 0 || len(v.doc.Rows) != 2 {
		t.Fatalf("%+v", v.doc)
	}
	if r := v.doc.Rows[0]; r.Requests != 2 || r.Prompt != 101 || r.Cached != 20 || r.Gen != 100 || r.GenSec != 15 || r.Cost != .25 {
		t.Fatalf("%+v", r)
	}
}

func TestDiagnosticsAreAnonymous(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	_, err := s.eps.put(Endpoint{Name: "Private host", URL: "https://corp.internal.example", Key: "corp-key-1234567890"})
	must(t, err)
	must(t, s.prefs.set(map[string]any{"theme": "dark", "history": []any{"my secret question"}, "system": "a private prompt"}))
	sess, err := s.agents.NewSession(Meta{Title: "Divorce papers"})
	must(t, err)
	say(t, s, sess.ID, SendReq{Content: "my secret question"})
	logger.Info("something", "path", s.project(), "key", "corp-key-1234567890", "error", noAnswer("corp.internal.example", io.EOF), "at", "Private host")
	text := s.diagnostics()
	home, _ := os.UserHomeDir()
	for _, leak := range []string{"corp-key", "corp.internal", "Private host", "Divorce", "secret question", "private prompt", s.project(), home, filepath.ToSlash(home), s.token} {
		if strings.Contains(text, leak) {
			t.Errorf("diagnostics contain %q", leak)
		}
	}
	for _, want := range []string{"Llamaboard-go " + Version, "llama.cpp", "theme: dark", "goroutines", "<project>"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostics miss %q:\n%s", want, text)
		}
	}
}

func TestResetMovesDataAside(t *testing.T) {
	s := testServer(t, "http://127.0.0.1:1")
	sess, err := s.agents.NewSession(Meta{Title: "keep me"})
	must(t, err)
	must(t, s.prefs.set(map[string]any{"theme": "light"}))
	_, err = s.eps.put(Endpoint{Name: "Box", URL: "http://10.0.0.1"})
	must(t, err)
	eventually(t, "the session hook", func() bool { _, err := s.store().Load(sess.ID); return err == nil })
	dir, err := s.reset(true, true)
	must(t, err)
	metas, err := s.store().List()
	must(t, err)
	if len(metas) != 0 || len(s.prefs.all()) != 0 || len(s.eps.saved()) != 0 {
		t.Fatal("still there", metas, s.prefs.all(), s.eps.saved())
	}
	if kept, _ := filepath.Glob(filepath.Join(dir, "*", sess.ID+".jsonl")); len(kept) != 1 || !strings.Contains(read(t, filepath.Join(dir, "prefs.json")), "light") {
		t.Fatal("the data is not in", dir)
	}
	if _, err := s.agents.NewSession(Meta{}); err != nil {
		t.Fatal("unusable after a reset:", err)
	}
}

func TestNotesAndFacts(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	st := s.store()
	must(t, st.addNote("uses  tabs", false))
	must(t, st.addNote("deploy on Fridays is forbidden", true))
	n := st.notes()
	if len(n) != 2 || n[0].Text != "uses tabs" || !n[1].Pin {
		t.Fatalf("%+v", n)
	}
	must(t, st.changeNote(n[0].ID, "uses spaces", true))
	if st.changeNote(n[0].ID, "again", false) == nil {
		t.Fatal("changed a note that is no longer there")
	}
	if st.addNote("   ", false) == nil {
		t.Fatal("empty note")
	}
	sess, err := s.agents.NewSession(Meta{Title: "A"})
	must(t, err)
	must(t, st.SetFacts(sess.ID, []Fact{{Text: "port 8080", Kind: "nonsense"}}))
	if st.SetFacts(sess.ID, []Fact{{Text: " "}}) == nil || st.SetFacts(sess.ID, make([]Fact, 101)) == nil {
		t.Fatal("bad facts accepted")
	}
	code, text := callAPI(t, s, "GET", "/api/notes", nil)
	if code != 200 || !strings.Contains(text, "uses spaces") || !strings.Contains(text, `"text":"port 8080"`) || !strings.Contains(text, `"kind":"fact"`) || !strings.Contains(text, sess.ID) {
		t.Fatal(code, text)
	}
	// Pinned notes and facts reach the model unless memory is off, and the page can see exactly what is sent.
	got := say(t, s, sess.ID, SendReq{Content: "hi"})
	if sent := texts(f.sent()[0])[0]; !strings.Contains(sent, "deploy on Fridays") || !strings.Contains(sent, "port 8080") {
		t.Fatal(sent)
	}
	v, err := s.agents.Recall(context.Background(), sess.ID, false)
	must(t, err)
	if m := v.(map[string]any); !strings.Contains(m["ledger"].(string), "port 8080") || m["exact"] != true || m["full"].(int) < 1 || len(m["modes"].(map[string]any)) != 4 {
		t.Fatalf("%+v", m)
	}
	for d, mode := range v.(map[string]any)["modes"].(map[string]any) {
		if m := mode.(map[string]any); m["shortened"] == false && m["saved"] != 0 {
			t.Fatal("nothing was left out, so nothing was saved", d, m)
		}
	}
	agent, err := s.agents.Recall(context.Background(), sess.ID, true)
	must(t, err)
	if a, b := agent.(map[string]any)["full"].(int), v.(map[string]any)["full"].(int); a < b+300 {
		t.Fatal("the tool definitions are part of the prompt", a, b)
	}
	say(t, s, sess.ID, SendReq{Content: "again", Choice: &Choice{Memory: "off"}})
	if sent := strings.Join(texts(f.sent()[1]), "\n"); strings.Contains(sent, "Fridays") || strings.Contains(sent, "8080") || !strings.Contains(sent, got.find(got.Head).Content) {
		t.Fatal(sent)
	}
	must(t, st.resetMemory())
	must(t, st.resetMemory()) // nothing left to move
	if olds, _ := filepath.Glob(filepath.Join(st.dir, "MEMORY-*.md")); len(st.notes()) != 0 || len(olds) != 1 {
		t.Fatal("a reset must move the file aside", olds)
	}
}

func TestSearchArchiveAndPurge(t *testing.T) {
	s := testServer(t, "http://127.0.0.1:1")
	st := s.store()
	a, err := st.create(Meta{Title: "A", Tags: []string{"x"}, Pinned: true})
	must(t, err)
	b, err := st.create(Meta{Title: "B"})
	must(t, err)
	must(t, st.append(a.ID, rec{T: "msg", Msg: &Msg{ID: "1", Role: "user", Content: "Grüße aus \"Köln\" " + strings.Repeat("ä", 100)}}))
	must(t, st.append(b.ID, rec{T: "msg", Msg: &Msg{ID: "2", Role: "user", Content: strings.Repeat("long ", 20000) + "needle"}}))
	for q, want := range map[string]string{"köln": a.ID, `"KÖLN"`: a.ID, "needle": b.ID, "nothing here": "", "x": ""} {
		hits, err := st.Search(context.Background(), q)
		must(t, err)
		if got := strings.Join(func() (o []string) {
			for _, h := range hits {
				o = append(o, h.ID)
			}
			return
		}(), ","); got != want {
			t.Errorf("%q found %q, want %q", q, got, want)
		}
	}
	root := st.projRoot
	must(t, os.WriteFile(filepath.Join(root, "f"), []byte("1"), 0o600))
	must(t, st.Snapshot(a.ID, "1", root, "f"))
	must(t, os.WriteFile(filepath.Join(root, "f"), []byte("2"), 0o600))
	must(t, st.Snapshot(b.ID, "2", root, "f"))
	must(t, st.Archive(a.ID))
	list, _ := st.List()
	gone, _ := st.Archived()
	if len(list) != 1 || len(gone) != 1 || gone[0].Title != "A" || !gone[0].Pinned {
		t.Fatal(list, gone)
	}
	must(t, st.Restore(a.ID))
	if st.Restore(a.ID) == nil {
		t.Fatal("restored twice")
	}
	must(t, st.Archive(a.ID))
	must(t, st.Purge(a.ID))
	if blobs, _ := os.ReadDir(filepath.Join(st.dir, "blobs")); len(blobs) != 1 {
		t.Fatal("purging must drop only its own snapshots", len(blobs))
	}
	if _, err := st.Rewind(b.ID, "2", true); err != nil {
		t.Fatal(err)
	}
	if st.Purge("../x") == nil || st.Archive("a/b") == nil {
		t.Fatal("bad id accepted")
	}
}

func TestInspectorShowsNoSecrets(t *testing.T) {
	const key = "inspect-key-1234567890"
	f := newFake(t, "openai", "m")
	f.reply = func(s *stream, _ map[string]any) { s.text("it's " + key) }
	s := testServer(t, f.URL)
	id, err := s.eps.put(Endpoint{Name: "R", URL: f.URL, Key: key})
	must(t, err)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	say(t, s, sess.ID, SendReq{Content: "don't use " + key, Attachments: []Attachment{{Type: "image", Name: "i", Mime: "image/png", Data: strings.Repeat("QUJD", 5000)}}, Choice: &Choice{Endpoint: id}})
	_, list := callAPI(t, s, "GET", "/api/inspect", nil)
	_, one := callAPI(t, s, "GET", "/api/inspect/1", nil)
	var x struct {
		Request, Raw, Curl string
		Status, Chunks     int
		Done               bool
	}
	must(t, json.Unmarshal([]byte(one), &x))
	if strings.Contains(list+one, key) || strings.Contains(list, "messages") || x.Status != 200 || x.Chunks != 2 || !x.Done {
		t.Fatal(list, one)
	}
	if !json.Valid([]byte(x.Request)) || strings.Contains(x.Request, "QUJDQUJD") || !strings.Contains(x.Curl, `$API_KEY`) || !strings.Contains(x.Curl, `don'\''t`) || !strings.Contains(x.Raw, "[REDACTED]") {
		t.Fatalf("%+v", x)
	}
	for range 20 {
		s.inspect.begin(request{up: s.up()})
	}
	if len(s.inspect.list) != keepExchanges {
		t.Fatal(len(s.inspect.list), "requests kept")
	}
	long := sanitize([]byte(`{"a":["` + strings.Repeat("x", 300000) + `"],"n":1}`))
	if len(long) > maxRequest || !json.Valid([]byte(long)) {
		t.Fatal(len(long))
	}
}

func TestUpdateCheck(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v1.1.0", "1.0.3", true}, {"v1.10.0", "1.9.9", true}, {"v1.0.3", "1.1.0", false}, {"v1.1.0", "1.1.0", false}, {"v2.0.0-rc1", "1.1.0", false}, {"", "1.1.0", false}} {
		if newer(c.a, c.b) != c.want {
			t.Errorf("newer(%q, %q)", c.a, c.b)
		}
	}
	answer := `{"tag_name":"v9.0.0","html_url":"https://evil.example/x"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != appName || r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" {
			t.Error("the check must not send anything about the user", r.Header, r.URL)
		}
		fmt.Fprint(w, answer)
	}))
	defer srv.Close()
	u, err := checkUpdate(context.Background(), srv.URL)
	must(t, err)
	if !u.Newer || u.Latest != "v9.0.0" || u.URL != releaseWeb {
		t.Fatalf("%+v", u)
	}
}

func TestSystemMonitor(t *testing.T) {
	var m sysmon
	a := m.sample(context.Background())
	if a.RAM < 1<<28 || a.RAMUsed == 0 || a.RAMUsed > a.RAM || a.Cores < 1 || a.App == 0 || a.CPU != nil {
		t.Fatalf("%+v", a)
	}
	for end := time.Now().Add(900 * time.Millisecond); time.Now().Before(end); { // some load to measure
	}
	b := m.sample(context.Background())
	if _, _, ok := cpuTimes(); ok && (b.CPU == nil || *b.CPU <= 0 || *b.CPU > 100) {
		t.Fatalf("%+v", b)
	}
	g := parseSMI("NVIDIA GeForce RTX 4090, 37, 2048, 24564, 51\nTesla, [N/A], 1, 2, [N/A]\ngarbage\n")
	if len(g) != 2 || *g[0].Util != 37 || *g[0].Used != 2048<<20 || *g[0].Temp != 51 || g[1].Util != nil || g[1].Temp != nil {
		t.Fatalf("%+v", g)
	}
}

func TestVersionIsTheSameEverywhere(t *testing.T) {
	for path, want := range map[string][]string{
		"build/info.json":               {`"file_version": "` + Version + `"`, `"product_version": "` + Version + `"`, `"FileVersion": "` + Version + `"`, `"ProductVersion": "` + Version + `"`, `"ProductName": "Llamaboard-go"`, `"0409"`},
		"build/app.manifest":            {`version="` + Version + `.0"`},
		"build/Info.plist":              {"<string>" + Version + "</string>"},
		"web/sw.js":                     {"'llamaboard-" + Version + "'"},
		".github/workflows/release.yml": {"New in " + Version + ":", "**Windows** (amd64)", "**Linux** (amd64)", "**macOS** (universal)", "not notarised", "SHA256SUMS.txt"},
		"README.md":                     {"Windows", "Linux", "macOS", "notarised"},
	} {
		text := read(t, path)
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s misses %q", path, w)
			}
		}
	}
	if n := strings.Count(read(t, "build/Info.plist"), "<string>"+Version+"</string>"); n != 2 {
		t.Error("Info.plist holds the version", n, "times, want 2")
	}
	shell := read(t, "web/sw.js")
	files, err := webFS.ReadDir("web")
	must(t, err)
	for _, f := range files {
		if n := f.Name(); n != "sw.js" && n != "index.html" && !strings.HasPrefix(n, "remote.") && !strings.Contains(shell, "'"+n+"'") {
			t.Errorf("web/sw.js does not list %s", n)
		}
	}
}

// Another process of the app counts into the same file.
func TestUsageShared(t *testing.T) {
	home := t.TempDir()
	a, err := newUsageBook(home)
	must(t, err)
	b, err := newUsageBook(home)
	must(t, err)
	for _, u := range []*usageBook{a, b, a} {
		u.add(Endpoint{ID: "x"}, "m", &Stats{GenN: 10})
		u.flush()
	}
	b.sync()
	if len(b.doc.Rows) != 1 || b.doc.Rows[0].Gen != 30 || b.run[0].Gen != 10 {
		t.Errorf("%+v %+v", b.doc.Rows, b.run)
	}
}
