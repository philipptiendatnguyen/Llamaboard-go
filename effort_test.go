package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestEffortMapsToWhatTheModelSupports(t *testing.T) {
	names := []string{"low", "medium", "high", "extra", "max"}
	for _, c := range []struct {
		name string
		info ServerInfo
		want string // reasoning_effort per tier
	}{
		{"named levels", ServerInfo{Kind: kindLlama, NCtx: 32768, Think: ThinkCaps{Known: true, Thinks: true, Levels: []string{"low", "medium", "high"}, Budget: true}}, "low medium high high high"},
		{"all levels", ServerInfo{Kind: kindOllama, NCtx: 32768, Think: ThinkCaps{Known: true, Thinks: true, Levels: []string{"low", "medium", "high", "max"}, Switch: true}}, "low medium high high max"},
		{"only a switch", ServerInfo{Kind: kindLlama, NCtx: 32768, Think: ThinkCaps{Known: true, Thinks: true, Switch: true, Budget: true}}, "none - - - -"},
		{"no reasoning", ServerInfo{Kind: kindLlama, NCtx: 4096, Think: ThinkCaps{Known: true}}, "- - - - -"},
		{"unknown remote", ServerInfo{Kind: kindOpenAI, Think: ThinkCaps{Try: true}}, "low - high xhigh xhigh"},
		{"remote refused xhigh", ServerInfo{Kind: kindOpenAI, Think: ThinkCaps{Try: true, Refused: []string{"xhigh"}}}, "low - high high high"},
		{"remote refused all", ServerInfo{Kind: kindOpenAI, Think: ThinkCaps{Try: true, Refused: []string{"low", "minimal", "high", "xhigh"}}}, "- - - - -"},
	} {
		var got []string
		last := 0
		for _, n := range names {
			e := planEffort(n, c.info)
			l := e.Level
			if l == "" {
				l = "-"
			}
			got = append(got, l)
			if e.Reserve < last || e.Reserve > int(.63*float64(c.info.budget())) || e.Steps == 0 || e.Note == "" {
				t.Errorf("%s/%s: %+v", c.name, n, e)
			}
			last = e.Reserve
			req := map[string]any{}
			e.apply(req, c.info.Kind)
			if _, sent := req["thinking_budget_tokens"]; sent != (c.info.Think.Budget && e.Level != "none") {
				t.Errorf("%s/%s: thinking budget sent = %v", c.name, n, sent)
			}
			if _, sent := req["max_tokens"]; sent != (n == "low") {
				t.Errorf("%s/%s: max_tokens sent = %v", c.name, n, sent)
			}
		}
		if s := strings.Join(got, " "); s != c.want {
			t.Errorf("%s: got %q, want %q", c.name, s, c.want)
		}
	}
	req := map[string]any{"max_tokens": 77}
	planEffort("low", ServerInfo{Kind: kindLlama, NCtx: 4096}).apply(req, kindLlama)
	if req["max_tokens"] != 77 {
		t.Error("a limit the user typed must win")
	}
	if e := planEffort("nonsense", ServerInfo{}); e.Tier != "medium" || e.Times != 1 {
		t.Error("unknown tier must fall back to medium", e)
	}
	if e := planEffort("max", ServerInfo{NCtx: 4096}); e.Times != 2.5 {
		t.Error("the multiplier must be the real one", e.Times)
	}
	if (Choice{Effort: "huge"}).check() == nil || (Choice{Memory: "x"}).check() == nil || (Choice{Effort: "max", Memory: "ultra"}).check() != nil {
		t.Error("choice check")
	}
}

func TestUltracodeKeepsGoingAndStops(t *testing.T) {
	open := []Todo{{Text: "a", Status: "pending"}}
	u := &ultra{}
	if !strings.Contains(u.next(nil, "hi"), "plan") {
		t.Fatal("must ask for a plan first")
	}
	u.saw("todo", "ok")
	if !strings.Contains(u.next(open, ""), `"a"`) {
		t.Fatal("must name the open step")
	}
	u.saw("edit", "ok: a.go updated")
	if !strings.Contains(u.next([]Todo{{Text: "a", Status: "completed"}}, ""), "check") {
		t.Fatal("must ask for a check after a change")
	}
	u.saw("shell", "PASS")
	if !strings.Contains(u.next(nil, "done"), "report") {
		t.Fatal("must ask for a report")
	}
	if s := u.next(nil, "done"); s != "" {
		t.Fatal("must end:", s)
	}
	stuck := &ultra{planned: true}
	n := 0
	for ; stuck.next(open, "no") != "" && n < 20; n++ {
	}
	if n > 6 {
		t.Fatal("a stuck model was nudged", n, "times")
	}
	if (&ultra{readOnly: true, planned: true}).next(open, "plan") != "" {
		t.Fatal("plan mode must stop after planning")
	}
}

// clock is a time source a test moves by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time              { return c.t }
func (c *clock) wait(d time.Duration) *clock { c.t = c.t.Add(d); return c }

func TestMeterMath(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	m := newMeter(c.now)
	c.wait(400 * time.Millisecond)
	m.add("", "", "", &Timings{PromptN: 90, CacheN: 10}) // reading the prompt is not a first token
	c.wait(100 * time.Millisecond)
	n := 0.0
	tick := func(d time.Duration, text, thought string) {
		c.wait(d)
		n++
		m.add(text, thought, "", &Timings{PromptN: 90, CacheN: 10, PredN: n, PredPS: 50})
	}
	tick(0, "", "hm")
	if m.TTFTMs != 500 {
		t.Fatal("ttft", m.TTFTMs)
	}
	for range 50 { // one second at 50 tokens a second
		tick(20*time.Millisecond, "", "x")
	}
	if math.Abs(m.TPS-50) > 1 || math.Abs(m.Peak-50) > 1 {
		t.Fatal("steady speed", m.TPS, m.Peak)
	}
	for range 100 { // then two seconds at 200
		tick(5*time.Millisecond, "ab", "")
	}
	if m.TPS < 90 || m.TPS > 130 { // 50 + 150*(1-1/e^0.5) = 109 after half a second
		t.Fatal("the average must follow without jumping", m.TPS)
	}
	l, ok := m.due()
	if _, again := m.due(); !ok || again || l.GenN != 151 || l.PromptN != 90 || l.CacheN != 10 || l.Thinking {
		t.Fatalf("%+v ok=%v again=%v", l, ok, again)
	}
	s := m.stats(Timings{PromptPS: 60, PredPS: 80}, nil)
	if s.GenN != 151 || s.ReasonN != 51 || s.ReasonMs != 1005 || s.TTFTMs != 500 || s.GenPS != 80 || s.Chars != 252 || s.PeakPS < 80 || s.ElapsedMs != 2000 || s.Source != "" {
		t.Fatalf("%+v", s)
	}
}

func TestMeterWithoutTimings(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	m := newMeter(c.now)
	for i := range 41 {
		c.wait(25 * time.Millisecond)
		text := "word "
		if i < 10 {
			text = map[bool]string{true: "<think>a", false: "b"}[i == 0]
		} else if i == 10 {
			text = "</think>word "
		}
		m.add(text, "", "", nil)
	}
	if m.GenN != 41 || m.Source != "client" || m.ReasonN != 10 {
		t.Fatalf("%+v", m.Live)
	}
	u := &Usage{Prompt: 100, Gen: 82}
	u.Details.Cached = 40
	s := m.stats(Timings{}, u)
	if s.GenN != 82 || s.CacheN != 40 || s.PromptN != 60 || s.ReasonN != 20 || math.Abs(s.GenPS-81) > .5 || s.Source != "client" {
		t.Fatalf("%+v", s)
	}
}

func TestMeterCountsToolCalls(t *testing.T) {
	c := &clock{time.Unix(1000, 0)}
	m := newMeter(c.now)
	c.wait(300 * time.Millisecond)
	m.add("", "", `read{"path"`, nil)
	c.wait(100 * time.Millisecond)
	m.add("", "", `:"a"}`, nil)
	if s := m.stats(Timings{}, nil); s.TTFTMs != 300 || s.GenN != 2 || s.Chars != 16 || s.GenPS != 10 || s.PeakPS != 10 {
		t.Fatalf("%+v", s)
	}
	one := newMeter(c.now)
	one.add("x", "", "", &Timings{PredN: 1, PredPS: 1e6})
	if s := one.stats(Timings{PredPS: 1e6}, nil); s.GenPS != 0 || s.PeakPS != 0 {
		t.Fatalf("one token has no speed: %+v", s)
	}
}

func TestThinkTagsAcrossChunks(t *testing.T) {
	for _, cut := range []int{1, 2, 3, 7} {
		text := "\n<think>\nplan it\n</think>\n\nThe <think> tag."
		var scan thinkScan
		inside := 0
		for i := 0; i < len(text); i += cut {
			if scan.feed(text[i:min(len(text), i+cut)]) {
				inside++
			}
		}
		if inside == 0 || scan.state != 2 {
			t.Errorf("cut %d: %d inside, state %d", cut, inside, scan.state)
		}
	}
	for in, want := range map[string]string{"<think>a</think>\nb": "a|b", "b <think>x</think>": "|b <think>x</think>", "<think>never closed": "never closed|", "plain": "|plain"} {
		if r, a := cutThink(in); r+"|"+a != want {
			t.Errorf("%q: %q", in, r+"|"+a)
		}
	}
}

func TestWatcherBacksOff(t *testing.T) {
	var w watcher
	var got []string
	step := func(ok bool) { s, d := w.next(ok, time.Second); got = append(got, fmt.Sprint(s, d)) }
	for _, ok := range []bool{false, false, true, false, false, false, false, false, false, true} {
		step(ok)
	}
	want := "[offline1s offline2s connected1s reconnecting1s reconnecting2s reconnecting4s reconnecting8s reconnecting15s offline15s connected1s]"
	if fmt.Sprint(got) != want {
		t.Fatal(got)
	}
}
