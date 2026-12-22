package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fake is a model server for tests that keeps every completion request it gets.
type fake struct {
	*httptest.Server
	mu     sync.Mutex
	reqs   []map[string]any
	loads  []string
	kind   string // llama (router), single, ollama or openai
	models []string
	loaded string
	nctx   int
	levels []string // reasoning_effort values of the chat template
	refuse map[string]string
	reply  func(s *stream, req map[string]any)
	bytes  int                       // bytes per token
	old    bool                      // a build that cannot count whole requests
	counts int                       // how often it was asked to
	asleep bool                      // the loaded model sleeps until something needs it
	woken  []string                  // models that counting or polling has brought into memory
	extra  map[string]map[string]any // more fields for a model's list entry
	mute   bool                      // started without --metrics
}

// stream writes one reply as server-sent events.
type stream struct {
	w     http.ResponseWriter
	r     *http.Request
	n     int
	calls int
	llama bool
}

func (s *stream) send(v map[string]any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(s.w, "data: %s\n\n", b)
	s.w.(http.Flusher).Flush()
}

func (s *stream) delta(d map[string]any) {
	s.n++
	v := map[string]any{"choices": []any{map[string]any{"delta": d}}}
	if s.llama {
		v["timings"] = map[string]any{"cache_n": 5, "prompt_n": 10, "prompt_per_second": 50, "predicted_n": s.n, "predicted_per_second": 20}
	}
	s.send(v)
}

func (s *stream) text(t string) { s.delta(map[string]any{"content": t}) }
func (s *stream) call(name, args string) {
	s.calls++
	s.delta(map[string]any{"tool_calls": []any{map[string]any{"index": s.calls - 1, "id": fmt.Sprintf("c%d-%d", time.Now().UnixNano(), s.calls),
		"function": map[string]any{"name": name, "arguments": args}}}})
}

func newFake(t *testing.T, kind string, models ...string) *fake {
	t.Helper()
	f := &fake{kind: kind, models: models, loaded: models[0], nctx: 4096, bytes: 4}
	f.reply = func(s *stream, _ map[string]any) { s.text("ok") }
	f.Server = httptest.NewServer(f)
	t.Cleanup(f.Close)
	return f
}

func (f *fake) sent() []map[string]any { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.reqs) }

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out := func(v any) { json.NewEncoder(w).Encode(v) }
	var in map[string]any
	if r.Method == "POST" {
		json.NewDecoder(r.Body).Decode(&in)
	}
	llama := f.kind == "llama" || f.kind == "single"
	f.mu.Lock()
	if p := r.URL.Path; llama && (p == "/tokenize" || p == "/slots" || p == countPath && !f.old) { // these need the model itself
		m, _ := in["model"].(string)
		if m = cmp.Or(m, r.URL.Query().Get("model"), f.loaded); f.asleep || f.kind == "llama" && m != f.loaded {
			f.loaded, f.asleep, f.woken = m, false, append(f.woken, m)
		}
	}
	loaded, asleep := f.loaded, f.asleep
	f.mu.Unlock()
	switch p := r.URL.Path; {
	case p == "/v1/chat/completions":
		f.mu.Lock()
		f.asleep = false
		f.reqs = append(f.reqs, in)
		if m, _ := in["model"].(string); m != "" {
			f.loaded = m
		}
		var refused string
		for k, msg := range f.refuse {
			if _, sent := in[k]; sent {
				refused = msg
			}
		}
		reply := f.reply
		f.mu.Unlock()
		if refused != "" {
			w.WriteHeader(400)
			out(map[string]any{"error": map[string]any{"message": refused}})
			return
		}
		s := &stream{w: w, r: r, llama: llama}
		reply(s, in)
		if s.n > 0 && !s.llama {
			s.send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 15, "completion_tokens": s.n}})
		}
		if s.n > 0 {
			io.WriteString(w, "data: [DONE]\n\n")
		}
	case llama && p == "/props":
		if f.kind == "llama" && r.URL.Query().Get("model") == "" {
			out(map[string]any{"role": "router", "max_instances": 1})
			return
		}
		out(map[string]any{"total_slots": 1, "is_sleeping": asleep, "model_alias": loaded, "default_generation_settings": map[string]any{"n_ctx": f.nctx},
			"chat_template": "{{ enable_thinking }}<think>", "chat_template_caps": map[string]any{"reasoning_effort_levels": f.levels}})
	case llama && p == "/models":
		list := []any{}
		for _, m := range f.models {
			e := map[string]any{"id": m, "context_length": f.nctx}
			if f.kind == "llama" {
				e["status"] = map[string]any{"value": map[bool]string{true: "loaded", false: "unloaded"}[m == loaded]}
				if m == loaded && asleep {
					e["status"] = map[string]any{"value": "sleeping"}
				}
			}
			list = append(list, e)
		}
		out(map[string]any{"data": list})
	case f.kind == "llama" && (p == "/models/load" || p == "/models/unload"):
		m, _ := in["model"].(string)
		f.mu.Lock()
		defer f.mu.Unlock()
		on := p == "/models/load"
		if on == (f.loaded == m) {
			w.WriteHeader(400)
			out(map[string]any{"error": map[string]any{"message": map[bool]string{true: "model is already running", false: "model is not running"}[on]}})
			return
		}
		if f.loaded = ""; on {
			f.loaded, f.loads = m, append(f.loads, m)
		}
		out(map[string]any{"success": true})
	case llama && p == "/tokenize":
		text, _ := in["content"].(string)
		out(map[string]any{"tokens": make([]int, len(text)/f.bytes)})
	case llama && p == countPath && !f.old:
		f.mu.Lock()
		f.counts++
		f.mu.Unlock()
		tools, _ := json.Marshal(in["tools"])
		out(map[string]any{"input_tokens": (len(strings.Join(texts(in), "")) + len(tools)) / f.bytes})
	case llama && p == "/metrics" && f.mute:
		w.WriteHeader(501)
	case llama && p == "/metrics":
		io.WriteString(w, "llamacpp:requests_processing 2\n")
	case llama && p == "/slots":
		out([]any{map[string]any{"is_processing": true}, map[string]any{"is_processing": false}})
	case llama && p == "/health":
		out([]any{})
	case f.kind == "openai" && p == "/v1/models":
		list := []any{}
		for _, m := range f.models {
			e := map[string]any{"id": m, "context_length": f.nctx}
			maps.Copy(e, f.extra[m])
			list = append(list, e)
		}
		out(map[string]any{"data": list})
	case f.kind == "ollama" && p == "/api/version":
		out(map[string]any{"version": "1"})
	case f.kind == "ollama" && (p == "/api/tags" || p == "/api/ps"):
		list := []any{}
		for _, m := range f.models {
			if p == "/api/tags" || m == loaded {
				list = append(list, map[string]any{"name": m, "context_length": f.nctx, "details": map[string]any{"parameter_size": "8B", "quantization_level": "Q4_K_M"}})
			}
		}
		out(map[string]any{"models": list})
	case f.kind == "ollama" && p == "/api/show":
		out(map[string]any{"capabilities": []string{"completion", "thinking", "vision"}, "model_info": map[string]any{"qwen.context_length": 32768}})
	case f.kind == "ollama" && p == "/api/generate":
		out(map[string]any{"done": true})
	default:
		http.NotFound(w, r)
	}
}

// testServer is the app with its files in temporary folders.
func testServer(t *testing.T, upstream string) *Server {
	t.Helper()
	t.Setenv("ETUDE_HOME", t.TempDir())
	s, err := newServer("127.0.0.1:0", "test-token-0123456789", upstream, t.TempDir())
	must(t, err)
	t.Cleanup(func() { // the totals are written a little later; do not let that hit a removed folder
		s.tally.mu.Lock()
		defer s.tally.mu.Unlock()
		if s.tally.timer != nil {
			s.tally.timer.Stop()
		}
	})
	return s
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1500 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for", what)
}

// say sends a message, waits for the run to end and returns the session as it was saved.
func say(t *testing.T, s *Server, id string, in SendReq) *Session {
	t.Helper()
	must(t, s.agents.Send(id, in))
	eventually(t, "the reply", func() bool { return !s.agents.Running(id) })
	sess, err := s.store().Load(id)
	must(t, err)
	return sess
}

// call sends a request to the app's own API.
func callAPI(t *testing.T, s *Server, method, path string, in any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(in)
	r := httptest.NewRequest(method, "http://127.0.0.1:0"+path, strings.NewReader(string(b)))
	r.Host = "127.0.0.1:0"
	r.Header.Set("Authorization", "Bearer "+s.token)
	w := httptest.NewRecorder()
	s.handler().ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// texts returns the contents of a request's messages, one per message.
func texts(req map[string]any) (out []string) {
	msgs, _ := req["messages"].([]any)
	for _, m := range msgs {
		m := m.(map[string]any)
		c, ok := m["content"].(string)
		if !ok {
			b, _ := json.Marshal(m["content"])
			c = string(b)
		}
		out = append(out, m["role"].(string)+": "+c)
	}
	return
}
