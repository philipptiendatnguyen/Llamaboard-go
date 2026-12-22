package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

var reasoner = ThinkCaps{Known: true, Thinks: true, Cap: capLlama}

// fits works out all five tiers for one request.
func fits(room Room, th ThinkCaps, longest, most int) (out []Effort) {
	for _, t := range tiers {
		out = append(out, planEffort(t.name, ServerInfo{Kind: kindLlama, NCtx: room.Ctx, Think: th}).fit(room, th, longest, most))
	}
	return
}

func thinks(es []Effort) (n []int) {
	for _, e := range es {
		n = append(n, e.Think)
	}
	return
}

func TestThinkingBudgetFollowsTheFreeContext(t *testing.T) {
	for _, c := range []struct {
		name          string
		ctx, used     int
		longest, most int
		think         []int // low, medium, high, extra, max
	}{
		{"new chat, 4K", 4096, 100, 0, 0, []int{457, 1067, 1829, 2439, 3049}},
		{"new chat, 8K", 8192, 100, 0, 0, []int{929, 2169, 3718, 4958, 6198}},
		{"new chat, 32K", 32768, 100, 0, 0, []int{4247, 9910, 16530, 22040, 27551}},
		{"12K used of 32K", 32768, 12000, 0, 0, []int{2462, 5745, 9849, 13132, 16416}},
		{"nearly full", 32768, 31000, 0, 0, []int{0, 0, 0, 0, 0}},
		{"full", 32768, 32700, 0, 0, []int{0, 0, 0, 0, 0}},
		{"longer than the context", 32768, 40000, 0, 0, []int{0, 0, 0, 0, 0}},
		{"128K has no ceiling of its own", 131072, 100, 0, 0, []int{18993, 42883, 71056, 91465, 114332}},
		{"1M", 1 << 20, 100, 0, 0, []int{156618, 364009, 621559, 825468, 1031836}},
		{"the user's own limit", 131072, 100, 0, 20000, []int{18993, 20000, 20000, 20000, 20000}},
		{"the whole reply is limited", 32768, 100, 2000, 0, []int{240, 560, 960, 1280, 1600}},
		{"no reasoning wanted", 32768, 100, 0, -1, []int{0, 0, 0, 0, 0}},
	} {
		room := roomFor(c.ctx, c.used, true)
		es := fits(room, reasoner, c.longest, c.most)
		if got := thinks(es); !reflect.DeepEqual(got, c.think) {
			t.Errorf("%s: %v, want %v", c.name, got, c.think)
		}
		for _, e := range es {
			req := map[string]any{}
			e.apply(req)
			if want := max(1, e.Think); req[capLlama] != want { // 1 is how llama.cpp is told not to reason at all
				t.Errorf("%s/%s: sent %v", c.name, e.Tier, req)
			}
			if off := e.Think == 0; off != (e.Control == byNothing) || off && !strings.Contains(e.Note, "Reasoning is off") {
				t.Errorf("%s/%s: %+v", c.name, e.Tier, e)
			}
		}
	}
	if n := fits(roomFor(32768, 100, true), reasoner, 0, 0)[4].Think * 100 / 32768; n < 80 || n > 85 {
		t.Errorf("Max in a new 32K chat is %d %% of the context", n)
	}
}

// Whatever the context and however full it is: nothing overflows, a complete answer keeps its room, more effort
// never means less thinking, and the budget shrinks without jumps while the chat grows.
func TestThinkingBudgetNeverOverflows(t *testing.T) {
	for _, ctx := range []int{2048, 4096, 8192, 32768, 131072, 1 << 20} {
		for _, exact := range []bool{true, false} {
			step := ctx / 256
			var before []int
			for used := 0; used <= ctx+step; used += step {
				room := roomFor(ctx, used, exact)
				es := fits(room, reasoner, 0, 0)
				now := thinks(es)
				for i, e := range es {
					if e.Think < 0 || e.Answer < 0 || room.Free > 0 && used+room.Margin+e.Think+e.Answer > ctx {
						t.Fatalf("ctx %d used %d: %+v leaves the context", ctx, used, e)
					}
					if e.Think > 0 && e.Answer < answerFloor(ctx) {
						t.Fatalf("ctx %d used %d: %+v thinks at the cost of the answer", ctx, used, e)
					}
					if i > 0 && e.Think < now[i-1] {
						t.Fatalf("ctx %d used %d: %v", ctx, used, now)
					}
					if before != nil && (now[i] > before[i] || before[i]-now[i] > step+step/8+65) { // 64 is the smallest budget
						t.Fatalf("ctx %d used %d: from %d to %d", ctx, used, before[i], now[i])
					}
				}
				before = now
			}
		}
	}
}

// Version 1.1.0 took a fixed share of the context away from the history. The first turn to be shortened must not
// come earlier than it did then.
func TestThinkingPushesNoHistoryOut(t *testing.T) {
	old := func(at, nctx int) int {
		return min([]int{1024, 8192, 16384, 32768, 65536}[at], int([]float64{.25, .25, .375, .5, .625}[at]*float64(nctx)))
	}
	for _, nctx := range []int{4096, 8192, 32768, 131072} {
		for at, tier := range tiers {
			for _, counted := range []bool{true, false} {
				now := planEffort(tier.name, ServerInfo{}).hold(nctx, counted)
				if now > old(at, nctx) {
					t.Errorf("%s at %d: %d tokens are kept free, %d before", tier.name, nctx, now, old(at, nctx))
				}
				for _, depth := range depths {
					first := func(reserve int) int {
						var path []*Msg
						for i := 0; ; i++ {
							for _, role := range []string{"user", "assistant"} {
								path = append(path, &Msg{ID: fmt.Sprint(role, i), Role: role, Content: strings.Repeat("some words ", 3+nctx/256)})
							}
							a, err := assemble(assembleIn{path: path, depth: depth, system: "Be brief.", budget: nctx - reserve, hard: nctx - 64})
							must(t, err)
							if a.Shortened {
								return i
							}
						}
					}
					if n, was := first(now), first(old(at, nctx)); n < was {
						t.Errorf("%s at %d, %s: shortened in turn %d, before in turn %d", tier.name, nctx, depth, n, was)
					}
				}
			}
		}
	}
}

func TestLimitsReachEveryServerThatHasOne(t *testing.T) {
	th := func(m modelItem, host string) ThinkCaps { return m.think(host) }
	open := modelItem{Params: []string{"reasoning"}}
	json.Unmarshal([]byte(`{"supports_max_tokens":true,"supported_efforts":["high","low"]}`), &open.Reasoning)
	must2 := modelItem{Params: []string{"reasoning"}}
	json.Unmarshal([]byte(`{"supports_max_tokens":true,"mandatory":true}`), &must2.Reasoning)
	levels := modelItem{Params: []string{"reasoning"}}
	json.Unmarshal([]byte(`{"supported_efforts":["high","low"]}`), &levels.Reasoning)
	new32, full := roomFor(32768, 100, false), roomFor(32768, 32000, false)
	for _, c := range []struct {
		name    string
		think   ThinkCaps
		room    Room
		control string
		req     string // what Max adds to a request
	}{
		{"vLLM", th(modelItem{Owner: "vllm"}, "10.0.0.2"), new32, byCap, `{"reasoning_effort":"xhigh","thinking_token_budget":27542}`},
		{"vLLM, full", th(modelItem{Owner: "vllm"}, "10.0.0.2"), full, byNothing, `{"reasoning_effort":"xhigh","thinking_token_budget":0}`},
		{"OpenRouter", th(open, "openrouter.ai"), new32, byCap, `{"max_tokens":32402,"reasoning":{"max_tokens":27542}}`},
		{"OpenRouter, full", th(open, "openrouter.ai"), full, byNothing, `{"reasoning":{"enabled":false}}`},
		{"OpenRouter, full, always reasons", th(must2, "openrouter.ai"), full, byLevel, `{"reasoning_effort":"low"}`},
		{"OpenRouter without a limit", th(levels, "openrouter.ai"), new32, byLevel, `{"reasoning_effort":"high"}`},
		{"OpenRouter, no reasoning", th(modelItem{Params: []string{"tools"}}, "openrouter.ai"), new32, byNothing, `{}`},
		{"Model Studio", th(modelItem{}, "dashscope-intl.aliyuncs.com"), new32, byCap, `{"enable_thinking":true,"thinking_budget":27542}`},
		{"Model Studio, full", th(modelItem{}, "dashscope-intl.aliyuncs.com"), full, byNothing, `{"enable_thinking":false}`},
		{"SiliconFlow has a ceiling", th(modelItem{}, "api.siliconflow.cn"), roomFor(131072, 100, false), byCap, `{"enable_thinking":true,"thinking_budget":32768}`},
		{"anyone else", th(modelItem{}, "api.example.com"), new32, byLevel, `{"reasoning_effort":"xhigh"}`},
		{"anyone else, full", th(modelItem{}, "api.example.com"), full, byLevel, `{"reasoning_effort":"low"}`},
	} {
		e := planEffort("max", ServerInfo{Kind: kindOpenAI, Think: c.think}).fit(c.room, c.think, 0, 0)
		req := map[string]any{}
		e.apply(req)
		got, _ := json.Marshal(req)
		if string(got) != c.req || e.Control != c.control {
			t.Errorf("%s: %s %s, want %s %s", c.name, e.Control, got, c.control, c.req)
		}
		if control, limit := e.sent(req); control != e.Control || limit != e.Think {
			t.Errorf("%s: %+v is reported as %s %d", c.name, e, control, limit)
		}
	}
	// The limit for the whole reply has to stay above the one for the reasoning, and a model has its own.
	e := planEffort("max", ServerInfo{Think: th(open, "")}).fit(new32, th(open, ""), 8000, 0)
	req := map[string]any{"max_tokens": 8000.0}
	if e.apply(req); limitIn(req, capOpen) != 6400 || req["max_tokens"] != 8000.0 {
		t.Error(req)
	}
}

// remote is a session on a fake OpenAI-style server whose model list entry carries more fields.
func remote(t *testing.T, extra map[string]any) (*fake, *Server, func(effort string) (*Stats, map[string]any)) {
	f := newFake(t, "openai", "m")
	f.nctx, f.extra = 32768, map[string]map[string]any{"m": extra}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	return f, s, func(effort string) (*Stats, map[string]any) {
		got := say(t, s, sess.ID, SendReq{Content: "hi", Choice: &Choice{Effort: effort}})
		reqs := f.sent()
		return got.find(got.Head).Stats, reqs[len(reqs)-1]
	}
}

func TestLimitsThatAServerRefuses(t *testing.T) {
	f, s, ask := remote(t, map[string]any{"owned_by": "vllm"})
	st, req := ask("high")
	if st.Control != byCap || float64(st.ThinkCap) != req[capVLLM] || st.ThinkCap < 15000 {
		t.Fatalf("%+v %v", st, req)
	}
	// Started without a reasoning parser, vLLM refuses the limit. The level stays, and nobody claims more.
	f.refuse = map[string]string{capVLLM: "thinking_token_budget is set but reasoning_config is not configured"}
	st, req = ask("high")
	if st.Control != byLevel || st.ThinkCap != 0 || req[capVLLM] != nil || req["reasoning_effort"] != "high" {
		t.Fatalf("%+v %v", st, req)
	}
	n := len(f.sent())
	if ask("max"); len(f.sent()) != n+1 {
		t.Fatal("a refused limit is not sent again")
	}
	info := s.up().last()
	if e := planEffort("high", info).fit(roomFor(32768, 100, true), info.Think, 0, 0); e.Control != byLevel || e.Think != 0 || !strings.Contains(e.Note, "no known limit") {
		t.Fatalf("%+v", e)
	}
}

func TestLimitIsLoweredToWhatTheModelTakes(t *testing.T) {
	up, err := NewUpstream("https://dashscope.aliyuncs.com/compatible-mode/v1", "")
	must(t, err)
	q := request{up: up, model: "m", info: ServerInfo{Kind: kindOpenAI, NCtx: 131072, Think: modelItem{}.think(up.host())}, room: roomFor(131072, 100, true)}
	q.effort = planEffort("max", q.info)
	q.effort = q.fitted(0)
	req := q.body()
	refusal := &statusError{Code: 400, Msg: "The thinking_budget parameter must be a positive integer and not greater than 30720"}
	if k := refusedField(refusal, req); k != capQwen || !strings.Contains(q.giveIn(req, k, refusal), "30720") || req[capQwen] != 30720 {
		t.Fatal(k, req)
	}
	if e := q.fitted(0); e.Think != 30720 || e.Control != byCap {
		t.Fatalf("the next request must know: %+v", e)
	}
	// A model without the switch takes neither field.
	refusal.Msg = "enable_thinking is not supported by this model"
	if k := refusedField(refusal, req); k != "enable_thinking" || q.giveIn(req, k, refusal) == "" {
		t.Fatal(k)
	}
	if e := q.fitted(0); e.Cap != "" || e.Control != byLevel {
		t.Fatalf("%+v", e)
	}
}

func TestLimitThatIsNotKept(t *testing.T) {
	f := newFake(t, "single", "m")
	f.nctx = 4096
	long := true
	f.reply = func(s *stream, _ map[string]any) {
		for range map[bool]int{true: 1200, false: 3}[long] {
			s.delta(map[string]any{"reasoning_content": "hm "})
		}
		s.text("done")
	}
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	ask := func() (*Stats, any) {
		got := say(t, s, sess.ID, SendReq{Content: "hi", Choice: &Choice{Effort: "low"}})
		reqs := f.sent()
		return got.find(got.Head).Stats, reqs[len(reqs)-1][capLlama]
	}
	if st, sent := ask(); st.Control != byCap || st.ReasonN != 1200 || float64(st.ThinkCap) != sent || st.ThinkCap > 500 {
		t.Fatalf("%+v %v", st, sent)
	}
	long = false
	if st, sent := ask(); sent != nil || st.Control == byCap {
		t.Fatalf("a limit that was not kept is no limit: %+v %v", st, sent)
	}
	info := s.up().last()
	if e := planEffort("high", info).fit(roomFor(4096, 100, true), info.Think, 0, 0); !strings.Contains(e.Note, "did not keep to it") || e.Think != 0 {
		t.Fatalf("%+v", e)
	}
}

// OpenRouter needs a limit for the whole reply. When the estimate behind it was too low, the reasoning gives way
// and not the history.
func TestReasoningGivesWayBeforeHistory(t *testing.T) {
	f, _, ask := remote(t, map[string]any{"supported_parameters": []string{"reasoning"}, "reasoning": map[string]any{"supports_max_tokens": true}})
	f.reply = func(s *stream, req map[string]any) {
		if n, _ := req["max_tokens"].(float64); n > 20000 {
			s.w.WriteHeader(400)
			fmt.Fprint(s.w, `{"error":{"message":"This endpoint's maximum context length is 32768 tokens. However, you requested about 40000 tokens."}}`)
			return
		}
		s.text("ok")
	}
	st, req := ask("max")
	reqs := f.sent()
	if len(reqs) != 2 || st.Control != byCap || float64(limitOf(req)) != float64(st.ThinkCap) || st.ThinkCap < 13000 || st.ThinkCap > 14000 {
		t.Fatalf("%d requests, %+v, %v", len(reqs), st, req)
	}
	if fmt.Sprint(reqs[0]["messages"]) != fmt.Sprint(reqs[1]["messages"]) {
		t.Fatal("the messages must not change")
	}
}

func limitOf(req map[string]any) float64 {
	o, _ := req[capOpen].(map[string]any)
	n, _ := o["max_tokens"].(float64)
	return n
}

func TestRequestsAreCountedByTheServer(t *testing.T) {
	f := newFake(t, "single", "m")
	f.nctx = 8192
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	ask := func(text string) *Stats {
		got := say(t, s, sess.ID, SendReq{Content: text, Choice: &Choice{Effort: "max"}})
		return got.find(got.Head).Stats
	}
	first := ask("hi")
	if f.counts != 1 || first.Control != byCap {
		t.Fatalf("%d counts, %+v", f.counts, first)
	}
	second := ask(strings.Repeat("word ", 1200)) // 1,500 tokens
	if d := first.ThinkCap - second.ThinkCap; f.counts != 2 || d < 1300 || d > 1700 {
		t.Fatalf("the budget must follow the chat: %d, then %d", first.ThinkCap, second.ThinkCap)
	}
	// An older build cannot count whole requests. It is asked once, and then the guess takes a wider margin.
	f.old = true
	q := request{up: s.up(), model: "m", info: s.up().last(), msgs: []map[string]any{{"role": "user", "content": strings.Repeat("word ", 1200)}}}
	room := s.up().measure(context.Background(), q, true)
	if room.Exact || room.Used < 1500 || room.Margin < 256+150 || s.up().counts(kindLlama) {
		t.Fatalf("%+v", room)
	}
}

// Text with more tokens per byte than expected fills the context unnoticed. The count shows it before the request.
func TestCountCorrectsTheEstimate(t *testing.T) {
	f := newFake(t, "single", "m")
	f.nctx, f.bytes = 4096, 2
	f.reply = func(s *stream, req map[string]any) {
		if n := len(strings.Join(texts(req), "")) / f.bytes; n > f.nctx {
			s.w.WriteHeader(http.StatusBadRequest)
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
			must(t, s.store().append(sess.ID, rec{T: "msg", Msg: &Msg{ID: id, Parent: parent, Role: role, Content: strings.Repeat("text ", 48)}}))
			parent = id
		}
	}
	got := say(t, s, sess.ID, SendReq{Content: "and?"})
	if got.find(got.Head).Content != "fits" || len(f.sent()) != 1 || f.counts != 2 {
		t.Fatal(got.find(got.Head).Content, len(f.sent()), f.counts)
	}
	if n := len(strings.Join(texts(f.sent()[0]), "")) / f.bytes; n > 4096-900 {
		t.Fatal("no room for a reply", n)
	}
}

func TestBudgetRoute(t *testing.T) {
	f := newFake(t, "llama", "one", "two")
	f.nctx = 32768
	s := testServer(t, f.URL)
	type answer struct {
		Model string
		Known bool
		Tier  string
		Room  struct {
			Free, Used int
			Exact      bool
			N_ctx      int
		}
		Efforts []Effort
	}
	ask := func(in map[string]any) (a answer) {
		t.Helper()
		code, out := callAPI(t, s, "POST", "/api/effort", in)
		if code != 200 || json.Unmarshal([]byte(out), &a) != nil || len(a.Efforts) != 5 {
			t.Fatal(code, out)
		}
		return
	}
	// A chat that does not exist yet.
	empty := ask(map[string]any{"system": "Be brief.", "choice": map[string]any{"effort": "high"}})
	if !empty.Known || !empty.Room.Exact || empty.Tier != "high" || empty.Model != "one" || empty.Efforts[4].Think < 27000 || empty.Efforts[4].Control != byCap {
		t.Fatalf("%+v", empty)
	}
	// The same numbers go out with the message.
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	long := strings.Repeat("word ", 9600) // 12,000 tokens
	now := ask(map[string]any{"s": sess.ID, "content": long, "choice": map[string]any{"effort": "max"}})
	got := say(t, s, sess.ID, SendReq{Content: long, Choice: &Choice{Effort: "max"}})
	if st := got.find(got.Head).Stats; st.ThinkCap != now.Efforts[4].Think || st.ThinkCap < 16000 || st.ThinkCap > 16600 {
		t.Fatalf("announced %d, sent %d", now.Efforts[4].Think, st.ThinkCap)
	}
	if after := ask(map[string]any{"s": sess.ID}); after.Room.Free >= empty.Room.Free-11000 || after.Efforts[4].Think >= empty.Efforts[4].Think {
		t.Fatalf("the budget must shrink as the chat grows: %+v", after)
	}
	// Looking must neither load nor wake a model.
	n := f.counts
	if other := ask(map[string]any{"choice": map[string]any{"model": "two"}}); other.Room.Exact || other.Efforts[1].Control != byUnknown || other.Model != "two" {
		t.Fatalf("%+v", other)
	}
	f.mu.Lock()
	f.asleep = true
	f.mu.Unlock()
	_, err = s.up().Info()
	must(t, err)
	if sleepy := ask(map[string]any{"s": sess.ID}); sleepy.Room.Exact || sleepy.Efforts[4].Control != byCap {
		t.Fatalf("%+v", sleepy)
	}
	if callAPI(t, s, "GET", "/api/sessions/"+sess.ID+"/memory", nil); f.counts != n || len(f.woken) != 0 || !f.asleep {
		t.Fatal("asking woke the model", f.counts-n, f.woken)
	}
	// Without a server the page still gets numbers, marked as guesses.
	f.Close()
	s = testServer(t, f.URL)
	if off := ask(map[string]any{}); off.Known || off.Room.Exact || off.Room.N_ctx != 4096 || off.Efforts[0].Control != byUnknown {
		t.Fatalf("%+v", off)
	}
}

func TestSleepingModelIsWokenByTheReplyOnly(t *testing.T) {
	f := newFake(t, "llama", "one", "two")
	f.asleep = true
	s := testServer(t, f.URL)
	info, err := s.up().Info()
	must(t, err)
	if !info.Asleep || info.Model != "one" || info.NCtx != 4096 || !info.Think.Known {
		t.Fatalf("a sleeping model is still the model in use: %+v", info)
	}
	if n, ok := s.up().count(context.Background(), "one", "some text"); ok || n == 0 || len(f.woken) != 0 {
		t.Fatal("counting woke it", n, ok, f.woken)
	}
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	got := say(t, s, sess.ID, SendReq{Content: "hi"})
	if st := got.find(got.Head).Stats; st.Control != byCap || len(f.loads) != 0 || f.asleep || s.up().last().Asleep {
		t.Fatalf("%+v loads %v", st, f.loads)
	}
	if n, ok := s.up().count(context.Background(), "one", "some text"); !ok || n != 2 {
		t.Fatal("awake again, it counts", n, ok)
	}
}

func TestWatchingLetsAModelSleep(t *testing.T) {
	f := newFake(t, "llama", "one")
	s := testServer(t, f.URL)
	look := func() Telemetry {
		info, err := s.up().Info()
		must(t, err)
		return s.up().telemetry(info)
	}
	if got := look(); got.SlotsBusy != 2 || got.Slots != 1 || len(f.woken) != 0 {
		t.Fatalf("%+v", got)
	}
	f.mute = true
	if got := look(); got.SlotsBusy != 1 || got.Slots != 2 {
		t.Fatalf("without metrics the slots have to do: %+v", got)
	}
	f.asleep = true
	if got := look(); !got.Online || !f.asleep {
		t.Fatalf("woken by looking: %+v", got)
	}
}

func TestSummariesAreWrittenWithoutReasoning(t *testing.T) {
	f := newFake(t, "llama", "one")
	s := testServer(t, f.URL)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	say(t, s, sess.ID, SendReq{Content: "hi", Choice: &Choice{Effort: "max"}})
	must(t, s.agents.Compact(sess.ID))
	eventually(t, "the summary", func() bool { return !s.agents.Running(sess.ID) })
	reqs := f.sent()
	if last := reqs[len(reqs)-1]; last[capLlama] != 1.0 || last["max_tokens"] != 800.0 {
		t.Fatalf("%v", last)
	}
}
