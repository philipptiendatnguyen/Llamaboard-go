package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Fifty exchanges with three model changes in between: every model must be told what the others did.
func TestSwitchingModelsKeepsTheThread(t *testing.T) {
	f := newFake(t, "llama", "Alpha-7B", "Beta-3B", "Gamma-1B")
	f.nctx = 3000
	f.reply = func(s *stream, req map[string]any) {
		s.text(fmt.Sprint(req["model"], " says yes. ", strings.Repeat("word ", 20)))
	}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	must(t, s.store().SetFacts(sess.ID, []Fact{{Kind: "constraint", Text: "Keep it under 100 lines."}}))
	for i := range 52 {
		model := []string{"Alpha-7B", "Beta-3B", "Gamma-1B", "Alpha-7B"}[i/13]
		got := say(t, s, sess.ID, SendReq{Content: fmt.Sprintf("Step %d: %s", i, strings.Repeat("please ", 20)), Choice: &Choice{Model: model, Effort: "high", Memory: "full"}})
		m := got.find(got.Head)
		if m.Role != "assistant" || m.Model != model || !strings.HasPrefix(m.Content, model) || m.Effort != "high" || m.Mode != "chat" || m.Endpoint != localID {
			t.Fatalf("turn %d: %+v", i, m)
		}
		if st := m.Stats; st == nil || st.TTFTMs < 1 || st.PromptN != 10 || st.CacheN != 5 || st.GenN != 1 || st.ElapsedMs < st.TTFTMs {
			t.Fatalf("turn %d: %+v", i, st)
		}
	}
	reqs := f.sent()
	if len(reqs) != 52 || !slices.Equal(f.loads, []string{"Beta-3B", "Gamma-1B", "Alpha-7B"}) {
		t.Fatal(len(reqs), f.loads)
	}
	for i, r := range reqs {
		msgs := texts(r)
		if !strings.Contains(msgs[0], "Keep it under 100 lines.") {
			t.Fatalf("turn %d does not know the pinned constraint: %s", i, msgs[0])
		}
		if !strings.Contains(msgs[len(msgs)-1], fmt.Sprintf("Step %d:", i)) {
			t.Fatalf("turn %d ends with %q", i, msgs[len(msgs)-1])
		}
		if i > 0 && !strings.Contains(strings.Join(msgs, "\n"), fmt.Sprintf("Step %d:", i-1)) {
			t.Fatalf("turn %d does not know the one before it", i)
		}
		if n := (counter(0)).of(flat(wireOf(r))); n > f.nctx {
			t.Fatalf("turn %d is %d tokens long", i, n)
		}
	}
	first := strings.Join(texts(reqs[13]), "\n")
	if !strings.Contains(first, "written by Alpha-7B. From here on Beta-3B answers") || !strings.Contains(first, "Alpha-7B says yes") {
		t.Fatal("the second model was not told whose work it continues:\n" + first)
	}
	if last := texts(reqs[51])[0]; !strings.Contains(last, "Step 0") || !strings.Contains(last, "Earlier turns, shortened") {
		t.Fatal("the first turns are not in the shared memory:\n" + last)
	}
	saved, err := s.store().Load(sess.ID)
	must(t, err)
	if len(saved.Msgs) != 104 || saved.Msgs[1].Content == "" || saved.find(saved.Head).Stats.SavedN == 0 {
		t.Fatal("the transcript must keep every message in full", len(saved.Msgs), saved.find(saved.Head).Stats)
	}
}

func wireOf(req map[string]any) (out []map[string]any) {
	for _, t := range texts(req) {
		out = append(out, map[string]any{"content": t})
	}
	return
}

func TestStopEndsTheRequestAndLeaksNothing(t *testing.T) {
	f := newFake(t, "single", "m")
	gone := make(chan struct{}, 8)
	f.reply = func(s *stream, _ map[string]any) {
		for {
			select {
			case <-s.r.Context().Done():
				gone <- struct{}{}
				return
			case <-time.After(2 * time.Millisecond):
				s.text("tick ")
			}
		}
	}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	events, done := s.bus.Subscribe()
	defer done()
	stop := func() {
		for len(events) > 0 { // what is left of the run before
			<-events
		}
		must(t, s.agents.Send(sess.ID, SendReq{Content: "go"}))
		for arrived := false; !arrived; {
			select {
			case e, open := <-events:
				if arrived = strings.Contains(string(e), `"delta"`); !open {
					t.Fatal("the page fell behind")
				}
			case <-time.After(20 * time.Second):
				t.Fatal("no text arrived")
			}
		}
		at := time.Now()
		s.agents.Cancel(sess.ID)
		eventually(t, "the stop", func() bool { return !s.agents.Running(sess.ID) })
		if d := time.Since(at); d > time.Second {
			t.Fatal("stopping took", d)
		}
		select {
		case <-gone:
		case <-time.After(3 * time.Second):
			t.Fatal("the server was not told to stop")
		}
	}
	stop()
	base := runtime.NumGoroutine()
	for range 5 {
		stop()
	}
	eventually(t, "goroutines to end", func() bool { return runtime.NumGoroutine() <= base+3 })
	got, err := s.store().Load(sess.ID)
	must(t, err)
	if m := got.find(got.Head); m.Role != "assistant" || !strings.Contains(m.Content, "tick") {
		t.Fatal("what arrived before the stop must be kept", m)
	}
}

func TestRequestsAdaptToTheServer(t *testing.T) {
	// A remote server that knows neither the effort nor the name of the length limit.
	f := newFake(t, "openai", "big-model")
	f.refuse = map[string]string{"reasoning_effort": "Unsupported parameter: 'reasoning_effort'", "max_tokens": "Unsupported parameter: use 'max_completion_tokens' instead of 'max_tokens'"}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	in := SendReq{Content: "hi", Params: Params{"max_tokens": 50.0, "top_k": 40.0, "temperature": .3}, Choice: &Choice{Effort: "high"}}
	got := say(t, s, sess.ID, in)
	if got.find(got.Head).Content != "ok" {
		t.Fatal(got.find(got.Head))
	}
	n := len(f.sent())
	got = say(t, s, sess.ID, in)
	reqs := f.sent()
	last := reqs[len(reqs)-1]
	if len(reqs) != n+1 || last["reasoning_effort"] != nil || last["max_tokens"] != nil || last["max_completion_tokens"] != 50.0 || last["top_k"] != nil || last["temperature"] != .3 {
		t.Fatal("the second request must already know what is refused", len(reqs)-n, last)
	}
	if st := got.find(got.Head).Stats; st.Source != "client" || st.PromptN != 15 {
		t.Fatalf("%+v", st)
	}
	info := s.up().last()
	if e := planEffort("high", info).fit(roomFor(4096, 100, false), info.Think, 0, 0); e.Level != "" || e.Control != byPrompt || !strings.Contains(e.Note, "refuses") {
		t.Fatalf("the page must show the fallback: %+v", e)
	}
	if st := got.find(got.Head).Stats; st.Control != byPrompt || st.ThinkCap != 0 {
		t.Fatalf("nothing but the instructions held this reply: %+v", st)
	}
}

func TestTooLongPromptIsShortenedOnce(t *testing.T) {
	f := newFake(t, "single", "m")
	f.reply = func(s *stream, req map[string]any) {
		if n := len(strings.Join(texts(req), "")); n > 5000 { // this model has more tokens per byte than estimated
			s.w.WriteHeader(400)
			json.NewEncoder(s.w).Encode(map[string]any{"error": map[string]any{"type": "exceed_context_size_error", "n_prompt_tokens": n / 2, "n_ctx": 4096, "message": "request exceeds the available context size"}})
			return
		}
		s.text("fits")
	}
	s := testServer(t, f.URL)
	sess, err := s.store().create(Meta{})
	must(t, err)
	parent := ""
	for i := range 20 {
		for _, role := range []string{"user", "assistant"} {
			id := fmt.Sprint(role[:1], i)
			must(t, s.store().append(sess.ID, rec{T: "msg", Msg: &Msg{ID: id, Parent: parent, Role: role, Content: strings.Repeat("text ", 55)}}))
			parent = id
		}
	}
	got := say(t, s, sess.ID, SendReq{Content: "and?"})
	if got.find(got.Head).Content != "fits" || len(f.sent()) < 2 {
		t.Fatal(got.find(got.Head).Content, len(f.sent()))
	}
}

func TestReconnectsWhenTheServerComesBack(t *testing.T) {
	f := newFake(t, "single", "m")
	busy := 2
	f.reply = func(s *stream, _ map[string]any) {
		if busy > 0 {
			busy--
			s.w.Header().Set("Retry-After", "0")
			s.w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(s.w, `{"error":{"message":"Loading model"}}`)
			return
		}
		s.text("back")
	}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	events, cancel := s.bus.Subscribe()
	defer cancel()
	if got := say(t, s, sess.ID, SendReq{Content: "hi"}); got.find(got.Head).Content != "back" {
		t.Fatal(got.find(got.Head))
	}
	phases := 0
	for len(events) > 0 {
		if strings.Contains(string(<-events), "is loading its model") {
			phases++
		}
	}
	if phases == 0 {
		t.Fatal("the page was not told what it waits for")
	}
}

func TestSilentServerRunsIntoTheLimit(t *testing.T) {
	f := newFake(t, "single", "m")
	f.reply = func(s *stream, _ map[string]any) { s.text("a"); <-s.r.Context().Done() }
	s := testServer(t, f.URL)
	s.prefs.mu.Lock()
	s.prefs.doc.Values["timeout_s"] = 1.0 // below the smallest allowed value, which is 10
	s.prefs.mu.Unlock()
	if n := s.prefs.num("timeout_s", 300, 10, 3600); n != 10 {
		t.Fatal("limit not clamped", n)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	time.AfterFunc(50*time.Millisecond, func() { cancel(errors.New("the server sent nothing")) })
	m, err := s.agents.complete(ctx, request{up: s.up(), info: ServerInfo{Kind: kindLlama}})
	if m.Content != "a" || err == nil || err.Error() != "the server sent nothing" {
		t.Fatal(m.Content, err)
	}
}

func TestConnectionTroubleInPlainWords(t *testing.T) {
	f := newFake(t, "single", "m")
	f.reply = func(s *stream, _ map[string]any) { s.text("half"); panic(http.ErrAbortHandler) }
	s := testServer(t, f.URL)
	m, err := s.agents.complete(context.Background(), request{up: s.up(), info: ServerInfo{Kind: kindLlama}})
	if m.Content != "half" || err == nil || err.Error() != "the server closed the connection before the reply was complete" {
		t.Fatal(m.Content, err)
	}
	f.Close()
	if _, _, err = s.up().ping(context.Background()); !isDial(err) || !strings.HasPrefix(err.Error(), "nothing answers at 127.0.0.1:") {
		t.Fatal(err)
	}
}

func TestUltracodeRun(t *testing.T) {
	f := newFake(t, "single", "m")
	step := 0
	f.reply = func(s *stream, _ map[string]any) {
		step++
		switch step {
		case 1:
			s.text("I will just answer.")
		case 2:
			s.call("todo", `{"todos":[{"text":"write the file","status":"pending"}]}`)
		case 3:
			s.call("write", `{"path":"a.txt","content":"x\n"}`)
			s.call("todo", `{"todos":[{"text":"write the file","status":"completed"}]}`)
		case 4:
			s.text("Done.")
		case 5:
			s.call("shell", `{"command":"echo checked"}`)
		default:
			s.text(strings.Repeat("Report: wrote a.txt and checked it. ", 4))
		}
	}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{Mode: "auto"})
	must(t, err)
	got := say(t, s, sess.ID, SendReq{Content: "Write a.txt", Choice: &Choice{Ultra: true}})
	var autos []string
	for _, m := range got.Msgs {
		if m.Auto {
			autos = append(autos, m.Content[:12])
		}
		if m.Mode != "ultracode" && m.Role != "tool" {
			t.Errorf("%s has mode %q", m.Role, m.Mode)
		}
	}
	if len(autos) != 2 || step != 6 || !strings.HasPrefix(got.find(got.Head).Content, "Report") || len(got.Todos) != 1 || got.Todos[0].Status != "completed" {
		t.Fatal(autos, step, got.find(got.Head).Content, got.Todos)
	}
	if read(t, filepath.Join(sess.Root, "a.txt")) != "x\n" {
		t.Fatal("file not written")
	}
	if len(got.Checkpoints()) != 1 {
		t.Fatal("the app's own nudges are not checkpoints", got.Checkpoints())
	}
	msgs := strings.Join(texts(f.sent()[0]), "\n")
	if !strings.Contains(msgs, "Work through this as a complete task") {
		t.Fatal("the instructions for the phases are missing")
	}
}

func TestStepLimitFollowsTheEffort(t *testing.T) {
	f := newFake(t, "single", "m")
	n := 0
	f.reply = func(s *stream, _ map[string]any) { n++; s.call("glob", fmt.Sprintf(`{"pattern":"*.%d"}`, n)) }
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{Mode: "auto"})
	must(t, err)
	events, cancel := s.bus.Subscribe()
	defer cancel()
	say(t, s, sess.ID, SendReq{Content: "loop", Agent: true, Choice: &Choice{Effort: "low"}})
	eventually(t, "the end of the run", func() bool {
		for len(events) > 0 {
			if strings.Contains(string(<-events), "stopped after 10 tool steps, the limit at low effort") {
				return true
			}
		}
		return false
	})
	if n != 10 {
		t.Fatal(n)
	}
}

func TestContinueSendsThePrefix(t *testing.T) {
	f := newFake(t, "single", "m")
	f.reply = func(s *stream, _ map[string]any) { s.text(" world") }
	s := testServer(t, f.URL)
	sess, err := s.store().create(Meta{})
	must(t, err)
	must(t, s.store().append(sess.ID, rec{T: "msg", Msg: &Msg{ID: "u1", Role: "user", Content: "q"}}, rec{T: "msg", Msg: &Msg{ID: "a1", Parent: "u1", Role: "assistant", Content: "hello"}}))
	got := say(t, s, sess.ID, SendReq{Continue: "a1"})
	if h := got.find(got.Head); h.Content != "hello world" || h.Parent != "u1" || got.find("a1") == nil {
		t.Fatal(h)
	}
	r := f.sent()[0]
	if msgs := texts(r); msgs[len(msgs)-1] != "assistant: hello" || r["thinking_budget_tokens"] != nil || fmt.Sprint(r["chat_template_kwargs"]) != "map[enable_thinking:false]" {
		t.Fatal(r)
	}
	// A model that only repeats what is there adds no version.
	f.reply = func(s *stream, _ map[string]any) { s.text("hello world") }
	err = s.agents.extend(context.Background(), sess.ID, got, got.find(got.Head), SendReq{})
	after, lerr := s.store().Load(sess.ID)
	must(t, lerr)
	if err == nil || !strings.Contains(err.Error(), "nothing to add") || after.Head != got.Head || len(after.Msgs) != len(got.Msgs) {
		t.Fatal(err, after.Head, len(after.Msgs))
	}
}

func TestWireRepairsTheHistory(t *testing.T) {
	done, lost := ToolCall{ID: "1"}, ToolCall{ID: "2"}
	path := []*Msg{{Role: "user", Content: "a"}, {Role: "user", Content: "b", Attachments: []Attachment{{Type: "image", Name: "i.png", Mime: "image/png", Data: "QUJD"}}},
		{Role: "assistant", Content: "<think>secret</think>c", Calls: []ToolCall{done, lost}}, {Role: "tool", CallID: "1", Content: "r"}, {Role: "assistant"}}
	out := wire(path, senses{})
	if len(out) != 4 || len(out[0]["content"].([]map[string]any)) != 3 || out[1]["content"] != "c" || len(out[1]["tool_calls"].([]ToolCall)) != 1 || out[3]["content"] == "" {
		t.Fatal(out)
	}
	blind := wire(path, senses{sight: true})
	if s, ok := blind[0]["content"].(string); !ok || !strings.Contains(s, "i.png") || strings.Contains(s, "QUJD") {
		t.Fatal("a model without vision must get a note instead of the picture", blind[0])
	}
}

func TestLab(t *testing.T) {
	f := newFake(t, "llama", "one", "two")
	f.reply = func(s *stream, req map[string]any) {
		if req["model"] == "two" && strings.Contains(strings.Join(texts(req), ""), "forever") {
			for s.r.Context().Err() == nil {
				s.text("x")
				time.Sleep(2 * time.Millisecond)
			}
			return
		}
		for range 5 {
			s.text(fmt.Sprint(req["model"], " "))
			time.Sleep(5 * time.Millisecond)
		}
	}
	s := testServer(t, f.URL)
	events, cancel := s.bus.Subscribe()
	defer cancel()
	id, err := s.agents.Compare("run forever", []Lane{{Choice: Choice{Model: "one"}, System: "Be {{model}}."}, {Choice: Choice{Model: "two", Effort: "low"}}})
	must(t, err)
	time.Sleep(150 * time.Millisecond)
	must(t, s.lab.stop(id, 1))
	eventually(t, "both lanes", func() bool { return !s.lab.busy() })
	states := map[string]bool{}
	for len(events) > 0 {
		var e struct {
			Type string
			Data struct {
				Lane  int
				State string
				Text  string
			}
		}
		json.Unmarshal(<-events, &e)
		if e.Type == "lane" {
			states[fmt.Sprint(e.Data.Lane, e.Data.State)] = true
		}
	}
	if !states["0done"] || !states["1stopped"] || states["1done"] || !states["0live"] {
		t.Fatal(states)
	}
	if len(f.loads)+len(f.woken) != 0 {
		t.Fatal("a comparison must not load models itself", f.loads, f.woken)
	}
	if got := texts(f.sent()[0])[0] + texts(f.sent()[1])[0]; !strings.Contains(got, "Be one.") {
		t.Fatal(got)
	}
	if s.lab.stop(id, 0) == nil {
		t.Fatal("stopped a run that has ended")
	}
	if _, err := s.agents.Compare("x", []Lane{{}}); err == nil {
		t.Fatal("one lane is no comparison")
	}

	n := len(f.sent())
	_, err = s.agents.Bench(BenchReq{Choice: Choice{Model: "one"}, Prompts: []BenchPrompt{{"p", "say it"}}, Warm: 2, MaxTokens: 16})
	must(t, err)
	eventually(t, "the benchmark", func() bool { return !s.lab.busy() })
	reqs := f.sent()[n:]
	if len(reqs) != 3 || reqs[0]["cache_prompt"] != false || reqs[1]["cache_prompt"] != true || fmt.Sprint(reqs[1]["messages"]) != fmt.Sprint(reqs[0]["messages"]) || reqs[0]["temperature"] != 0.0 {
		t.Fatal(len(reqs), reqs)
	}
	metas, err := s.store().List()
	must(t, err)
	if len(metas) != 0 {
		t.Fatal("the lab must not write sessions")
	}
}

func TestBenchTotals(t *testing.T) {
	b := &BenchReport{Model: "m", Rows: []BenchRow{{Prompt: "a|b", Cold: true, TTFTMs: 900, GenTPS: 10, GenN: 100, PromptN: 50}, {Prompt: "a|b", TTFTMs: 100, GenTPS: 20, GenN: 100, CacheN: 50}}}
	speeds := []float64{}
	for i := range 100 {
		speeds = append(speeds, float64(100-i))
	}
	b.tally(speeds)
	if b.ColdTTFT != 900 || b.WarmTTFT != 100 || fmt.Sprintf("%.2f", b.AvgTPS) != "13.33" || b.P95TPS != 5 || b.Tokens != 300 {
		t.Fatalf("%+v", b)
	}
	if md := b.Markdown(); !strings.Contains(md, `a\|b`) || !strings.Contains(md, "13.3 tok/s") {
		t.Fatal(md)
	}
	(&BenchReport{}).tally(nil) // nothing measured must not divide by zero
}

func TestRememberKeepsNotesOfOthers(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	must(t, os.MkdirAll(s.store().dir, 0o700))
	must(t, os.WriteFile(s.store().MemoryPath(), []byte("# Notes\r\n- old one\r\n"), 0o600))
	step := 0
	f.reply = func(st *stream, _ map[string]any) {
		if step++; step == 1 {
			st.call("remember", `{"note":"uses\ntabs"}`)
			return
		}
		st.text("ok")
	}
	sess, err := s.agents.NewSession(Meta{Mode: "auto"})
	must(t, err)
	say(t, s, sess.ID, SendReq{Content: "remember", Agent: true})
	if got := read(t, s.store().MemoryPath()); got != "# Notes\n- old one\n- uses tabs\n" {
		t.Fatalf("%q", got)
	}
}
