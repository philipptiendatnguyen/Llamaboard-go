package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestVault(t *testing.T) {
	const key = "sk-test-0123456789abcdef"
	s := testServer(t, "http://127.0.0.1:1")
	file := filepath.Join(s.home, "endpoints.json")
	id, err := s.eps.put(Endpoint{Name: "A", URL: "https://a.example.com", Key: key})
	must(t, err)
	if text := read(t, file); strings.Contains(text, key) || !strings.Contains(text, `"vault:cdef"`) {
		t.Fatal("the key is in the file:", text)
	}
	up, err := s.eps.get(id)
	must(t, err)
	if _, k := up.get(); k != key {
		t.Fatal("the key did not come back")
	}
	if text := redact("it said " + key); strings.Contains(text, key) {
		t.Fatal(text)
	}
	must(t, s.eps.remove(id))
	if s.vault.has(id) {
		t.Fatal("the key outlived its server")
	}

	// No key store, as on a Linux machine without a desktop.
	keyring.MockInitWithError(errors.New("no secret service"))
	defer keyring.MockInit()
	if _, err := s.eps.put(Endpoint{Name: "B", URL: "https://b.example.com", Key: key}); !errors.Is(err, errNoStore) || strings.Contains(read(t, file), key) {
		t.Fatal("without a key store the key must be refused, not written down:", err)
	}
	must(t, os.WriteFile(file, []byte(`{"schema":1,"items":[{"id":"ep-old","name":"Old","url":"https://old.example.com","key":"`+key+`"}]}`), 0o600))
	s.eps, err = newEndpoints(s.home, s.cfg, s.vault)
	must(t, err)
	if v := s.eps.list(); !v[1].Plain || v[1].Key != "••••cdef" {
		t.Fatalf("a key of an earlier version must keep working and be reported: %+v", v[1])
	}
	if code, text := callAPI(t, s, "POST", "/api/vault/unlock", map[string]string{"passphrase": "short"}); code == 200 {
		t.Fatal(text)
	}
	if code, text := callAPI(t, s, "POST", "/api/vault/unlock", map[string]string{"passphrase": "correct horse"}); code != 200 || !strings.Contains(text, `"kind":"file"`) {
		t.Fatal(code, text)
	}
	if text := read(t, file) + read(t, s.vault.path); strings.Contains(text, key) || strings.Contains(text, "correct horse") {
		t.Fatal("plain text on disk:", text)
	}
	again, err := newVault(s.home)
	must(t, err)
	if _, err := again.get("ep-old"); !strings.Contains(fmt.Sprint(err), errLocked.Error()) {
		t.Fatal(err)
	}
	if again.unlock("wrong horse") == nil {
		t.Fatal("opened with a wrong passphrase")
	}
	must(t, again.unlock("correct horse"))
	if k, err := again.get("ep-old"); err != nil || k != key {
		t.Fatal(k, err)
	}
	again.doc.Items["other"] = again.doc.Items["ep-old"]
	if _, err := again.get("other"); err == nil {
		t.Fatal("an entry can be passed off as another")
	}
}

// native is a server that speaks one of the services' own formats and keeps what it was sent.
type native struct {
	*httptest.Server
	mu    sync.Mutex
	heads []http.Header
	paths []string
	reqs  []map[string]any
}

func newNative(t *testing.T, list map[string]string, reply func(n int, in map[string]any) (int, []string)) *native {
	f := &native{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			if text, ok := list[r.URL.Path]; ok {
				io.WriteString(w, text)
				return
			}
			http.NotFound(w, r)
			return
		}
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.reqs, f.heads, f.paths = append(f.reqs, in), append(f.heads, r.Header.Clone()), append(f.paths, r.URL.RequestURI())
		n := len(f.reqs)
		f.mu.Unlock()
		code, events := reply(n, in)
		w.WriteHeader(code)
		if code != 200 {
			io.WriteString(w, events[0])
			return
		}
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *native) body(i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.reqs) {
		return "no such request"
	}
	b, _ := json.Marshal(f.reqs[i])
	return string(b)
}

func has(t *testing.T, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("missing %s in %.3000s", w, text)
		}
	}
}

const readArgs = `{\"path\":\"a.txt\"}`

func TestNativeFormats(t *testing.T) {
	for name, c := range map[string]struct {
		path   string
		list   map[string]string
		first  []string // thinks and calls read
		second []string // answers
		stale  string   // 400 for reasoning it no longer accepts
		head   string
		wire   string
		one    []string // parts of the first request
		two    []string // parts of the second: its own reasoning comes back unchanged
		never  []string
		stats  Stats
	}{
		kindAnthropic: {
			path: "/v1/messages",
			list: map[string]string{"/v1/models": `{"data":[{"id":"m1","display_name":"Model","max_input_tokens":200000,"max_tokens":9000,"capabilities":{"image_input":{"supported":true},"effort":{"supported":true,"low":{"supported":true},"high":{"supported":true},"xhigh":{"supported":true}},"thinking":{"supported":true,"types":{"adaptive":{"supported":true},"enabled":{"supported":false}}}}}]}`},
			first: []string{
				`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90,"cache_creation_input_tokens":5,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG1"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"XX"}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"ping"}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu_1","name":"read","input":{}}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a.txt\"}"}}`,
				`{"type":"content_block_stop","index":2}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}`,
				`{"type":"message_stop"}`},
			second: []string{
				`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"all "}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`},
			stale: `{"type":"error","error":{"type":"invalid_request_error","message":"this thinking block is bound to a different conversation"}}`,
			head:  "X-Api-Key", wire: "/v1/messages",
			one:   []string{`"system":"`, `"input_schema"`, `"output_config":{"effort":"high"}`, `"thinking":{"display":"summarized","type":"adaptive"}`, `"max_tokens":9000`, `"role":"user"`},
			two:   []string{`{"signature":"SIG1","thinking":"hmm","type":"thinking"}`, `{"data":"XX","type":"redacted_thinking"}`, `"input":{"path":"a.txt"}`, `"tool_use_id":"tu_1"`, `hello file`},
			never: []string{replayKey, "budget_tokens", `"stream_options"`},
			stats: Stats{PromptN: 10, CacheN: 90, GenN: 7},
		},
		kindResponses: {
			path: "/v1/responses",
			list: map[string]string{"/v1/models": `{"data":[{"id":"m1"},{"id":"text-embedding-3"}]}`},
			first: []string{
				`{"type":"response.created","response":{"usage":null}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
				`{"type":"response.reasoning_summary_part.added","output_index":0,"summary_index":0}`,
				`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"hmm"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[]}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_9","name":"read","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"path\":"}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"\"a.txt\"}"}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_9","name":"read","arguments":"` + readArgs + `"}}`,
				`{"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":40,"input_tokens_details":{"cached_tokens":90},"output_tokens_details":{"reasoning_tokens":30}}}}`},
			second: []string{
				`{"type":"response.output_text.delta","output_index":0,"delta":"all "}`,
				`{"type":"response.output_text.delta","output_index":0,"delta":"done"}`,
				`{"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":7,"input_tokens_details":{"cached_tokens":90}}}}`},
			stale: `{"error":{"message":"The encrypted content could not be verified."}}`,
			head:  "Authorization", wire: "/v1/responses",
			one:   []string{`"instructions":"`, `"store":false`, `"reasoning":{"effort":"high","summary":"auto"}`, `"type":"input_text"`, `"strict":false`},
			two:   []string{`"encrypted_content":"ENC"`, `"type":"function_call_output"`, `"call_id":"call_9"`, `hello file`},
			never: []string{replayKey, `"messages"`, `"max_output_tokens"`},
			stats: Stats{PromptN: 10, CacheN: 90, GenN: 7},
		},
		kindGemini: {
			path: "/v1beta/models/m1:streamGenerateContent",
			list: map[string]string{"/v1beta/models": `{"models":[{"name":"models/m1","displayName":"M","inputTokenLimit":100000,"outputTokenLimit":8000,"thinking":true,"supportedGenerationMethods":["generateContent"]},{"name":"models/embed","supportedGenerationMethods":["embedContent"]}]}`},
			first: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"hmm","thought":true}]}}],"usageMetadata":{"promptTokenCount":100}}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"g7","name":"read","args":{"path":"a.txt"}},"thoughtSignature":"SIG1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":10,"thoughtsTokenCount":30}}`},
			second: []string{
				`{"candidates":[{"content":{"parts":[{"text":"all "}]}}]}`,
				`{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":90,"candidatesTokenCount":7}}`},
			stale: `{"error":{"code":400,"message":"Corrupted thought signature."}}`,
			head:  "X-Goog-Api-Key", wire: "/v1beta/models/m1:streamGenerateContent?alt=sse",
			one:   []string{`"systemInstruction"`, `"functionDeclarations"`, `"parametersJsonSchema"`, `"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"high"}`, `"role":"user"`},
			two:   []string{`"thoughtSignature":"SIG1"`, `"functionResponse":{"id":"g7","name":"read"`, `hello file`},
			never: []string{replayKey, `"messages"`, `"tool_calls"`},
			stats: Stats{PromptN: 10, CacheN: 90, GenN: 7},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newNative(t, c.list, func(n int, in map[string]any) (int, []string) {
				switch n {
				case 1:
					return 200, c.first
				case 2:
					return 400, []string{c.stale}
				}
				return 200, c.second
			})
			s := testServer(t, "http://127.0.0.1:1")
			must(t, os.WriteFile(filepath.Join(s.project(), "a.txt"), []byte("hello file"), 0o600))
			in, out, cached := 2.0, 10.0, .2
			id, err := s.eps.put(Endpoint{Name: "Cloud", URL: f.URL, Kind: name, Key: "test-key-0123456789", Default: "m1",
				Models: map[string]ModelSetup{"m1": {RateIn: &in, RateOut: &out, RateCache: &cached}}})
			must(t, err)
			_, err = s.eps.use(id)
			must(t, err)
			sess, err := s.agents.NewSession(Meta{Mode: "auto"})
			must(t, err)
			got := say(t, s, sess.ID, SendReq{Content: "look", Agent: true, Choice: &Choice{Effort: "high"}})
			last := got.find(got.Head)
			if last.Content != "all done" || last.Stats.PromptN != c.stats.PromptN || last.Stats.CacheN != c.stats.CacheN || last.Stats.GenN != c.stats.GenN {
				t.Fatalf("%q %+v", last.Content, last.Stats)
			}
			if want := (10*in + 90*cached + 7*out) / 1e6; fmt.Sprintf("%.9f", last.Stats.Cost) != fmt.Sprintf("%.9f", want) {
				t.Error(last.Stats.Cost, want)
			}
			if m := got.Msgs[1]; m.Reasoning != "hmm" || len(m.Calls) != 1 || m.Calls[0].Function.Arguments != `{"path":"a.txt"}` || m.Stats.GenN != 40 {
				t.Errorf("%+v %+v", m, m.Stats)
			}
			if f.paths[0] != c.wire || !strings.Contains(f.heads[0].Get(c.head), "test-key-0123456789") {
				t.Error(f.paths, f.heads[0])
			}
			has(t, f.body(0), c.one...)
			has(t, f.body(1), c.two...)
			has(t, f.body(2), "hello file")
			for _, w := range c.never {
				if strings.Contains(f.body(0)+f.body(1), w) {
					t.Error("must not be sent:", w)
				}
			}
			if strings.Contains(f.body(2), "SIG1") || strings.Contains(f.body(2), "ENC") {
				t.Error("reasoning that was turned down went out again")
			}

			// Another model picks up the same chat: the transcript is what they share.
			other := newFake(t, "openai", "gpt-x")
			oid, err := s.eps.put(Endpoint{Name: "Other", URL: other.URL + "/v1"})
			must(t, err)
			say(t, s, sess.ID, SendReq{Content: "and now?", Agent: true, Choice: &Choice{Endpoint: oid, Model: "gpt-x"}})
			seen, _ := json.Marshal(other.sent()[0])
			has(t, string(seen), "hello file", "all done", "and now?")
			if strings.Contains(string(seen), replayKey) {
				t.Error("the private format reached another server")
			}
			before := len(f.reqs)
			say(t, s, sess.ID, SendReq{Content: "back again", Agent: true, Choice: &Choice{Endpoint: id, Model: "m1"}})
			has(t, f.body(before), "hello file", "back again", "and now?")
		})
	}
}

func TestVersionedAddresses(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[{"id":"deepseek-flash","context_window":1000000,"max_output_tokens":393216,"input_modalities":["text","image"],"effort":{"supported_levels":["low","high","max"]}},
				{"id":"router/x","context_length":8000,"supported_parameters":["tools"],"pricing":{"prompt":"0.000002","completion":"0.00001","input_cache_read":"0.0000002"}}]}`)
			return
		}
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	s := testServer(t, "http://127.0.0.1:1")
	id, err := s.eps.put(Endpoint{Name: "Gemini", URL: srv.URL + "/v1beta/openai/", Kind: kindOpenAI})
	must(t, err)
	sess, err := s.agents.NewSession(Meta{})
	must(t, err)
	say(t, s, sess.ID, SendReq{Content: "hi", Choice: &Choice{Endpoint: id, Model: "deepseek-flash"}})
	if !slices.Contains(paths, "/v1beta/openai/models") || !slices.Contains(paths, "/v1beta/openai/chat/completions") {
		t.Fatal(paths)
	}
	up, err := s.eps.get(id)
	must(t, err)
	info := up.last()
	if m := info.Models[0]; m.NCtx != 1000000 || m.MaxOut != 393216 || !*m.Vision || !slices.Equal(m.think.Levels, []string{"low", "high", "max"}) {
		t.Errorf("%+v", m)
	}
	if in, out, cached := up.rates("router/x"); in != 2 || out != 10 || cached != .2 {
		t.Error(in, out, cached)
	}
	tried, err := s.tryEndpoint(t.Context(), Endpoint{Name: "x", URL: srv.URL + "/v1"})
	must(t, err)
	if len(tried["info"].(ServerInfo).Models) != 2 {
		t.Error(tried)
	}
	if found := detectLocal(t.Context(), []Provider{{Name: "Here", URL: srv.URL + "/v1", Local: true}, {Name: "Closed", URL: "http://127.0.0.1:1", Local: true}}); len(found) != 1 || len(found[0].Models) != 2 {
		t.Error(found)
	}
	for raw, want := range map[string]string{"https://api.anthropic.com": kindAnthropic, "https://api.deepseek.com/anthropic": kindAnthropic, "https://api.openai.com/v1": kindResponses,
		"https://generativelanguage.googleapis.com/v1beta": kindGemini, "https://generativelanguage.googleapis.com/v1beta/openai/": "", "http://localhost:1234/v1": ""} {
		x := Endpoint{Name: "x", URL: raw}
		if must(t, x.check()); x.Kind != want {
			t.Error(raw, x.Kind)
		}
	}
}
