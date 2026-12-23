package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Preset struct{ Name, URL, Key string }

type Config struct {
	Upstream   string               `json:"upstream"`
	APIKey     string               `json:"api_key"`
	Presets    []Preset             `json:"presets"`
	Mode       string               `json:"mode"`
	AllowPaths []string             `json:"allow_paths"`
	DenyPaths  []string             `json:"deny_paths"`
	AllowCmds  []string             `json:"allow_cmds"`
	DenyCmds   []string             `json:"deny_cmds"`
	PassEnv    []string             `json:"pass_env"` // variables that look like secrets and that commands get anyway
	Hooks      map[string][]Hook    `json:"hooks"`
	MCP        map[string]MCPConfig `json:"mcp"`

	home string // the app's own data, which no tool shows
}

func loadConfig(path string) (*Config, error) {
	c := &Config{Upstream: "http://127.0.0.1:9931", Mode: "ask",
		DenyPaths: []string{"**/.env", "**/.env.*", "**/*.pem", "**/*.key", "**/id_rsa*", "**/id_ed25519*", ".git/**"}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err) // never run with silently dropped deny rules
	}
	if !validMode(c.Mode) {
		return nil, fmt.Errorf("%s: unknown mode %q", path, c.Mode)
	}
	return c, nil
}

// The kinds of model server the app can talk to.
const (
	kindLlama  = "llama.cpp"
	kindOllama = "ollama"
	kindOpenAI = "openai" // chat completions, as most servers offer them

	kindResponses = "openai-responses"
	kindAnthropic = "anthropic"
	kindGemini    = "gemini"
)

var kinds = []string{kindLlama, kindOllama, kindOpenAI, kindResponses, kindAnthropic, kindGemini}

func validKind(k string) bool { return k == "" || slices.Contains(kinds, k) }

// remoteKind reports a server that answers for models its list does not name.
func remoteKind(k string) bool { return k != kindLlama && k != kindOllama }

// Upstream is the connection to one model server.
type Upstream struct {
	ep      Endpoint // how the user set it up; fixed once in use
	mu      sync.RWMutex
	base    *url.URL
	key     string
	kind    string // empty until the server has shown what it is
	gen     int    // counts server changes, so late answers from the old one are dropped
	http    *http.Client
	timings Timings // of the last reply
	routed  string  // model named in requests that name none
	info    ServerInfo
	infoAt  time.Time
	asked   time.Time           // when known last had to ask
	refused map[string][]string // by model: parameters the server turned down
	ratio   map[string]float64  // by model: bytes per token
}

type Timings struct {
	CacheN   float64 `json:"cache_n"`
	PromptN  float64 `json:"prompt_n"`
	PromptPS float64 `json:"prompt_per_second"`
	PredN    float64 `json:"predicted_n"`
	PredPS   float64 `json:"predicted_per_second"`
	DraftN   float64 `json:"draft_n"`
	DraftOK  float64 `json:"draft_n_accepted"`
}

func NewUpstream(raw, key string) (*Upstream, error) {
	dial := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	u := &Upstream{http: &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment, DialContext: dial.DialContext, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: time.Minute, MaxIdleConnsPerHost: 4}}}
	return u, u.Set(raw, key)
}

// Set switches to a server whose kind is found out on first contact.
func (u *Upstream) Set(raw, key string) error { return u.SetKind(raw, key, "") }

func (u *Upstream) SetKind(raw, key, kind string) error {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	base = strings.TrimSuffix(base, "/v1") // many clients want the version in the base URL
	base = strings.TrimSuffix(base, "/v1beta")
	p, err := url.Parse(base)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return fmt.Errorf("the server address must be an http(s) URL, got %q", raw)
	}
	u.mu.Lock()
	u.gen++
	u.base, u.key, u.kind, u.timings, u.routed = p, key, kind, Timings{}, ""
	u.info, u.infoAt, u.asked, u.refused = ServerInfo{}, time.Time{}, time.Time{}, nil
	u.mu.Unlock()
	u.http.CloseIdleConnections()
	return nil
}

func (u *Upstream) get() (*url.URL, string) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.base, u.key
}

func (u *Upstream) routedModel() string {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.routed
}

// use names a model for later requests that do not name one themselves.
func (u *Upstream) use(model string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.routed = model
}

// query names the router's loaded model for the GET endpoints that need one.
func (u *Upstream) query() string {
	if m := u.routedModel(); m != "" {
		// autoload=false: polling must not undo the user's Unload.
		return "?autoload=false&model=" + url.QueryEscape(m)
	}
	return ""
}

// addModel fills in "model" where a router needs it and the caller gave none.
func (u *Upstream) addModel(path string, body map[string]any) {
	if m := u.routedModel(); m != "" && !strings.HasPrefix(path, "/models") {
		if v, ok := body["model"]; !ok || v == "" {
			body["model"] = m
		}
	}
}

// versioned finds addresses such as /v1beta/openai or /api/paas/v4, which take the place of /v1.
var versioned = regexp.MustCompile(`/v\d+[a-z]*(/|$)`)

// at is the address of a path. Paths are written the way llama-server and OpenAI have them.
func at(base *url.URL, path string) string {
	if versioned.MatchString(base.Path) {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base.String() + path
}

func (u *Upstream) URL() string { b, _ := u.get(); return b.Redacted() }

func (u *Upstream) host() string { b, _ := u.get(); return b.Hostname() }

var proxied = []string{"/v1/chat/completions", "/v1/responses", "/v1/embeddings", "/v1/audio/speech", "/v1/audio/transcriptions", "/v1/messages",
	"/v1/models", "/props", "/slots", "/metrics", "/health", "/models", "/models/load", "/models/unload",
	"/tokenize", "/detokenize", "/apply-template", "/infill", "/rerank", "/tools"}

func (u *Upstream) Proxy(prefix string) http.Handler {
	rp := &httputil.ReverseProxy{
		Transport:     u.http.Transport,
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			base, key := u.get()
			p.Out.URL.Path = strings.TrimPrefix(p.Out.URL.Path, prefix)
			if versioned.MatchString(base.Path) {
				p.Out.URL.Path = strings.TrimPrefix(p.Out.URL.Path, "/v1")
			}
			p.Out.URL.RawPath = ""
			p.SetURL(base)
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Origin")
			p.Out.Header.Del("Cookie")
			u.sign(p.Out.Header, key)
		},
		ModifyResponse: func(r *http.Response) error {
			for k := range r.Header {
				if strings.HasPrefix(k, "Access-Control-") {
					r.Header.Del(k)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) { fail(w, http.StatusBadGateway, err) },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, prefix)
		for _, a := range proxied {
			if a == path {
				if u.routedModel() != "" {
					u.routeRequest(path, r)
				}
				rp.ServeHTTP(w, r)
				return
			}
		}
		http.NotFound(w, r)
	})
}

// routeRequest adds the loaded model to a proxied request, leaving non-JSON bodies alone.
func (u *Upstream) routeRequest(path string, r *http.Request) {
	switch {
	case r.Method == "GET" && (path == "/props" || path == "/slots" || path == "/metrics"):
		if q := r.URL.Query(); q.Get("model") == "" {
			q.Set("model", u.routedModel())
			q.Set("autoload", "false")
			r.URL.RawQuery = q.Encode()
		}
	case r.Method == "POST":
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
		var body map[string]any
		if err == nil && json.Unmarshal(raw, &body) == nil && body != nil {
			u.addModel(path, body)
			if b, err := json.Marshal(body); err == nil {
				raw = b
			}
		}
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	}
}

// statusError is a reply outside 2xx, with the server's own explanation if it gave one.
type statusError struct {
	Code         int
	Msg          string
	Prompt, NCtx int           // llama.cpp says how far a prompt was over
	Wait         time.Duration // Retry-After
}

func (e *statusError) Error() string {
	switch e.Code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("the server refused the API key (%d): %s", e.Code, e.Msg)
	}
	return fmt.Sprintf("the server answered %d: %s", e.Code, e.Msg)
}

func statusOf(err error) int {
	var se *statusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

var overflowText = regexp.MustCompile(`(?i)context.{0,24}(size|length|window)|maximum context|too many tokens|prompt is too long`)

// overflow reports that a prompt was too long, and the share of it that would have fitted.
func overflow(err error) (share float64, ok bool) {
	var se *statusError
	switch {
	case !errors.As(err, &se) || se.Code != 400 && se.Code != 413 && se.Code != 422:
		return 0, false
	case se.Prompt > 0 && se.NCtx > 0:
		return min(.9, .92*float64(se.NCtx)/float64(se.Prompt)), true
	case overflowText.MatchString(se.Msg):
		return .7, true
	}
	return 0, false
}

func newStatusError(res *http.Response, body []byte) *statusError {
	e := &statusError{Code: res.StatusCode, Msg: explain(res.StatusCode, body)}
	var v struct {
		Error struct {
			Prompt int `json:"n_prompt_tokens"`
			NCtx   int `json:"n_ctx"`
		}
	}
	if json.Unmarshal(body, &v) == nil {
		e.Prompt, e.NCtx = v.Error.Prompt, v.Error.NCtx
	}
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
		e.Wait = time.Duration(min(s, 60)) * time.Second
	}
	return e
}

// explain finds the readable part of an error body.
func explain(code int, body []byte) string {
	var v struct {
		Error   json.RawMessage
		Detail  any
		Message string
	}
	if json.Unmarshal(body, &v) == nil {
		var inner struct{ Message string }
		var text string
		switch {
		case json.Unmarshal(v.Error, &inner) == nil && inner.Message != "":
			return redact(clip(inner.Message, 600))
		case json.Unmarshal(v.Error, &text) == nil && text != "":
			return redact(clip(text, 600))
		case v.Message != "":
			return redact(clip(v.Message, 600))
		case v.Detail != nil:
			return redact(clip(fmt.Sprint(v.Detail), 600))
		}
	}
	if s := strings.TrimSpace(string(body)); s != "" && s[0] != '<' { // an HTML page explains nothing
		return redact(clip(s, 600))
	}
	return http.StatusText(code)
}

func (u *Upstream) do(ctx context.Context, method, path string, in any) (*http.Response, error) {
	base, key := u.get()
	var rd io.Reader
	if m, ok := in.(map[string]any); ok {
		u.addModel(path, m)
	}
	if in != nil {
		b, ok := in.([]byte) // already encoded by a caller that also records it
		if !ok {
			var err error
			if b, err = json.Marshal(in); err != nil {
				return nil, err
			}
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, at(base, path), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	u.sign(req.Header, key)
	res, err := u.http.Do(req)
	if err != nil {
		return nil, noAnswer(base.Host, err)
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
		return res, newStatusError(res, b)
	}
	return res, nil
}

func (u *Upstream) JSON(ctx context.Context, method, path string, in, out any) error {
	res, err := u.do(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	err = json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
	var wrong *json.UnmarshalTypeError
	if errors.As(err, &wrong) { // one odd field; the others were still read
		return nil
	}
	return err
}

type ServerInfo struct {
	Kind      string         `json:"kind"`
	Mode      string         `json:"mode"` // single | router
	Model     string         `json:"model"`
	NCtx      int            `json:"n_ctx"` // 0 when the server does not say
	Slots     int            `json:"slots"`
	MaxLoaded int            `json:"max_loaded"` // models kept in memory at once, 0 when unknown
	Vision    *bool          `json:"vision"`     // nil when the server does not say
	Audio     *bool          `json:"audio"`
	Tools     *bool          `json:"tools"`        // native tool calls
	Cache     *bool          `json:"prompt_cache"` // the server bills repeated prompts less when asked to
	Think     ThinkCaps      `json:"think"`
	MaxOut    int            `json:"max_out,omitempty"` // longest reply the model can write, 0 when unknown
	Asleep    bool           `json:"asleep,omitempty"`  // the server has let go of the model until the next request
	Caps      Caps           `json:"caps"`
	Models    []ModelEntry   `json:"models"`
	Details   map[string]any `json:"details,omitempty"`
	unlisted  ThinkCaps      // for a model the list says nothing about
}

// budget is the context size to plan with when the server does not report one.
func (i ServerInfo) budget() int {
	switch {
	case i.NCtx > 0:
		return i.NCtx
	case i.Kind != "" && remoteKind(i.Kind):
		return 32768
	}
	return 4096
}

// Caps lists what the endpoint supports, so the page can switch off what would fail.
type Caps struct {
	Load     bool `json:"load"`     // load and unload models
	Tokenize bool `json:"tokenize"` // exact token counts
	Continue bool `json:"continue"` // can extend a finished reply
	Extended bool `json:"extended"` // top_k, min_p, repeat_penalty, grammar
	Timings  bool `json:"timings"`  // reports its own speeds
}

func capsOf(kind, mode string) Caps {
	l := kind == kindLlama
	return Caps{Load: kind == kindOllama || l && mode == "router", Tokenize: l, Continue: l, Extended: l, Timings: l}
}

type ModelEntry struct {
	ID     string `json:"id"`
	Status string `json:"status"` // loaded | unloaded | loading | available ...
	Quant  string `json:"quant,omitempty"`
	Params string `json:"params,omitempty"`
	Size   int64  `json:"size,omitempty"` // bytes on disk
	NCtx   int    `json:"n_ctx,omitempty"`
	NTrain int    `json:"n_ctx_train,omitempty"`
	Vision *bool  `json:"vision,omitempty"`
	Tools  *bool  `json:"tools,omitempty"`
	MaxOut int    `json:"max_out,omitempty"`
	Name   string `json:"name,omitempty"`

	RateIn    float64 `json:"rate_in,omitempty"` // prices the server lists itself, per million tokens
	RateOut   float64 `json:"rate_out,omitempty"`
	RateCache float64 `json:"rate_cache,omitempty"`
	think     ThinkCaps
}

// inMemory reports whether a model answers without being loaded first. llama-server wakes a sleeping one by itself.
func (e ModelEntry) inMemory() bool { return e.Status == "loaded" || e.Status == "sleeping" }

// flexInt reads a number that some servers send as a string, a float or null.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	if v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64); err == nil && v > 0 && v < 1<<50 {
		*f = flexInt(v)
	}
	return nil
}

// modelItem is one entry of a model list, with the fields different servers use for the same facts.
type modelItem struct {
	ID     string `json:"id"`
	Status *struct {
		Value  string   `json:"value"`
		Args   []string `json:"args"`
		Failed bool     `json:"failed"`
		Exit   int      `json:"exit_code"`
	} `json:"status"`
	Owner  string   `json:"owned_by"`
	Params []string `json:"supported_parameters"` // this and the next three: OpenRouter
	Arch   struct {
		Input []string `json:"input_modalities"`
	} `json:"architecture"`
	Top struct {
		MaxOut flexInt `json:"max_completion_tokens"`
	} `json:"top_provider"`
	Reasoning *struct {
		Efforts   []string `json:"supported_efforts"`
		Budget    bool     `json:"supports_max_tokens"`
		Mandatory bool     `json:"mandatory"`
	} `json:"reasoning"`
	Meta struct {
		Params flexInt `json:"n_params"`
		Size   flexInt `json:"size"`
		FType  string  `json:"ftype"`
		NCtx   flexInt `json:"n_ctx"`
		NTrain flexInt `json:"n_ctx_train"`
	} `json:"meta"`
	Length flexInt  `json:"context_length"`     // llama.cpp router, OpenRouter
	MaxLen flexInt  `json:"max_model_len"`      // vLLM
	MaxCtx flexInt  `json:"max_context_length"` // LM Studio, Mistral
	Window flexInt  `json:"context_window"`     // Groq, DeepSeek
	Out    flexInt  `json:"max_output_tokens"`  // this and the next two: DeepSeek
	Input  []string `json:"input_modalities"`
	Effort *struct {
		Levels []string `json:"supported_levels"`
	} `json:"effort"`
	Can *struct { // Mistral
		Tools  *bool `json:"function_calling"`
		Vision *bool `json:"vision"`
	} `json:"capabilities"`
	Price *struct { // OpenRouter, dollars per token
		In    flexPrice `json:"prompt"`
		Out   flexPrice `json:"completion"`
		Cache flexPrice `json:"input_cache_read"`
	} `json:"pricing"`
}

// flexPrice reads dollars per token, given as text, and keeps dollars per million.
type flexPrice float64

func (f *flexPrice) UnmarshalJSON(b []byte) error {
	if v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64); err == nil && v > 0 && v < 1 {
		*f = flexPrice(math.Round(v*1e12) / 1e6)
	}
	return nil
}

type modelList struct {
	Data []modelItem `json:"data"`
}

func compactCount(n int) string {
	if n >= 1e9 {
		return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + "B"
	}
	return strconv.Itoa(n/1e6) + "M"
}

var quantName = strings.NewReplacer(" - Medium", "_M", " - Small", "_S", " - Large", "_L")

func (m modelItem) entry(status string) ModelEntry {
	e := ModelEntry{ID: m.ID, Status: status, Quant: quantName.Replace(m.Meta.FType), Size: int64(m.Meta.Size),
		NTrain: int(m.Meta.NTrain), NCtx: int(cmp.Or(m.Meta.NCtx, m.Length, m.MaxLen, m.MaxCtx, m.Window))}
	if m.Meta.Params > 0 {
		e.Params = compactCount(int(m.Meta.Params))
	}
	if in := append(m.Arch.Input, m.Input...); len(in) > 0 {
		v := slices.Contains(in, "image")
		e.Vision = &v
	}
	if m.Params != nil {
		v := slices.Contains(m.Params, "tools")
		e.Tools = &v
	}
	if m.Can != nil {
		e.Tools, e.Vision = cmp.Or(m.Can.Tools, e.Tools), cmp.Or(m.Can.Vision, e.Vision)
	}
	if m.Price != nil {
		e.RateIn, e.RateOut, e.RateCache = float64(m.Price.In), float64(m.Price.Out), float64(m.Price.Cache)
	}
	e.MaxOut = int(cmp.Or(m.Top.MaxOut, m.Out))
	if m.Status != nil {
		e.Status = m.Status.Value
		if m.Status.Failed {
			e.Status = "failed"
		}
	}
	return e
}

// think is what an OpenAI-style server says about a model's reasoning. Fields it does not know may still work, so
// they are tried unless it lists the ones it takes.
func (m modelItem) think(host string) ThinkCaps {
	t := ThinkCaps{Try: true}
	if m.Params != nil {
		ok := slices.Contains(m.Params, "reasoning") || slices.Contains(m.Params, "reasoning_effort")
		t = ThinkCaps{Known: true, Thinks: ok, Try: ok}
	}
	if m.Effort != nil && len(m.Effort.Levels) > 0 {
		t = ThinkCaps{Known: true, Thinks: true, Levels: m.Effort.Levels}
	}
	host = strings.ToLower(host)
	switch r := m.Reasoning; {
	case r != nil:
		if t.Switch = !r.Mandatory; r.Budget {
			t.Cap = capOpen
		}
		if len(r.Efforts) > 0 {
			t.Levels, t.Try = r.Efforts, false
		}
	case m.Owner == "vllm":
		t.Cap = capVLLM
	case strings.HasSuffix(host, ".aliyuncs.com") || strings.Contains(host, "siliconflow."):
		t.Cap = capQwen
	}
	return t
}

// choose settles which model unnamed requests go to: the last one while it is loaded, else a loaded
// one, else the last one again so the next chat brings it back, else the first.
func (u *Upstream) choose(all []ModelEntry, loaded []string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case slices.Contains(loaded, u.routed):
	case len(loaded) > 0:
		u.routed = loaded[0]
	case len(all) == 0 || slices.ContainsFunc(all, func(e ModelEntry) bool { return e.ID == u.routed }):
	default:
		u.routed = all[0].ID
	}
	return u.routed
}

func find(all []ModelEntry, id string) ModelEntry {
	if i := slices.IndexFunc(all, func(e ModelEntry) bool { return e.ID == id }); i >= 0 {
		return all[i]
	}
	return ModelEntry{}
}

// detect tells the server kinds apart by an endpoint only they have.
func (u *Upstream) detect(ctx context.Context) (string, error) {
	var first error
	for _, c := range []struct{ kind, path string }{{kindLlama, "/props"}, {kindOllama, "/api/version"}, {kindOpenAI, "/v1/models"}} {
		var v map[string]any
		err := u.JSON(ctx, "GET", c.path, nil, &v)
		if err == nil && v["error"] == nil && (c.kind != kindOllama || v["version"] != nil) { // LM Studio says 200 to anything
			return c.kind, nil
		}
		code := statusOf(err)
		if code == http.StatusUnauthorized || code == http.StatusForbidden || err != nil && code == 0 && ctx.Err() == nil && isDial(err) {
			return "", err // a missing key or a closed port will not improve with the next guess
		}
		if first == nil && err != nil {
			first = err
		}
	}
	return "", cmp.Or(first, errors.New("no known model server answers at this address"))
}

func isDial(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// netError says in plain words why a request got no answer. The original error stays inside.
type netError struct {
	text  string
	cause error
}

func (e *netError) Error() string { return e.text }
func (e *netError) Unwrap() error { return e.cause }

func noAnswer(host string, err error) error {
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &dns) && dns.IsNotFound:
		return &netError{"there is no server named " + dns.Name, err}
	case errors.Is(err, context.DeadlineExceeded):
		return &netError{host + " did not answer in time", err}
	case isDial(err):
		return &netError{"nothing answers at " + host, err}
	case wasCut(err):
		return &netError{host + " closed the connection without an answer", err}
	}
	return err
}

// wasCut reports a connection the other side closed too early.
func wasCut(err error) bool {
	var op *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &op) && op.Op == "read"
}

func (u *Upstream) Kind(ctx context.Context) (string, error) {
	u.mu.RLock()
	kind, gen := u.kind, u.gen
	u.mu.RUnlock()
	if kind != "" {
		return kind, nil
	}
	kind, err := u.detect(ctx)
	if err != nil {
		return "", err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.gen == gen {
		u.kind = kind
	}
	return kind, nil
}

// Info asks the server what it is, which models it has and what it supports.
func (u *Upstream) Info() (ServerInfo, error) {
	limit := 4 * time.Second
	if !isLocalHost(u.host()) {
		limit = 12 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	u.mu.RLock()
	gen := u.gen
	u.mu.RUnlock()
	kind, err := u.Kind(ctx)
	if err != nil {
		return ServerInfo{Mode: "single"}, err
	}
	var info ServerInfo
	switch kind {
	case kindOllama:
		info, err = u.ollamaInfo(ctx)
	case kindLlama:
		info, err = u.llamaInfo(ctx)
	default:
		info, err = u.openaiInfo(ctx, kind)
	}
	if err != nil {
		return info, err
	}
	info.Kind, info.Caps = kind, capsOf(kind, info.Mode)
	if info.NCtx == 0 {
		info.NCtx = u.ep.NCtx
	}
	if info.Vision == nil {
		info.Vision = u.ep.Vision
	}
	u.tune(&info)
	u.mu.Lock()
	defer u.mu.Unlock()
	info.Think = u.learned(info.Model, info.Think)
	if u.gen == gen {
		u.info, u.infoAt = info, time.Now()
	}
	return info, nil
}

// tune puts what the user says about a model above what the server says.
func (u *Upstream) tune(info *ServerInfo) {
	m, ok := u.ep.Models[info.Model]
	if !ok {
		return
	}
	info.NCtx, info.MaxOut = cmp.Or(m.NCtx, info.NCtx), cmp.Or(m.MaxOut, info.MaxOut)
	info.Vision, info.Tools, info.Cache = cmp.Or(m.Vision, info.Vision), cmp.Or(m.Tools, info.Tools), cmp.Or(m.Cache, info.Cache)
	switch {
	case m.Reasoning == nil:
	case !*m.Reasoning:
		info.Think = ThinkCaps{Known: true}
	case !info.Think.Thinks:
		info.Think.Thinks, info.Think.Try = true, len(info.Think.Levels) == 0
	}
}

// Recent returns the last Info while it is fresh, so starting a reply costs no extra round trip.
func (u *Upstream) Recent() (ServerInfo, error) {
	u.mu.RLock()
	info, at := u.info, u.infoAt
	u.mu.RUnlock()
	if time.Since(at) < 15*time.Second {
		return info, nil
	}
	return u.Info()
}

// last returns what the server said the last time it was asked, or nothing.
func (u *Upstream) last() ServerInfo {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.info
}

// about is the same server seen from another of its models, as far as its list describes that one.
func (u *Upstream) about(info ServerInfo, model string) ServerInfo {
	if model == "" || model == info.Model || info.Mode == "single" {
		return info
	}
	e := find(info.Models, model)
	if e.ID == "" || !remoteKind(info.Kind) {
		e.think = info.unlisted
	}
	info.Model, info.NCtx, info.MaxOut = model, cmp.Or(e.NCtx, u.ep.NCtx), e.MaxOut
	info.Vision, info.Audio, info.Tools, info.Asleep, info.Think = cmp.Or(e.Vision, u.ep.Vision), nil, e.Tools, e.Status == "sleeping", e.think
	u.tune(&info)
	info.Think = u.corrected(model, info.Think)
	return info
}

// known returns the last Info however old it is. Without one it asks, but does not keep asking a dead server.
func (u *Upstream) known() ServerInfo {
	u.mu.Lock()
	info, ask := u.info, u.info.Kind == "" && time.Since(u.asked) > 30*time.Second
	if ask {
		u.asked = time.Now()
	}
	u.mu.Unlock()
	if ask {
		info, _ = u.Info() // without a server the defaults have to do
	}
	return info
}

type llamaProps struct {
	Role         string `json:"role"`
	Alias        string `json:"model_alias"`
	Slots        int    `json:"total_slots"`
	Build        string `json:"build_info"`
	Sleeping     bool   `json:"is_sleeping"`
	MaxInstances int    `json:"max_instances"`
	Defaults     struct {
		NCtx int `json:"n_ctx"`
	} `json:"default_generation_settings"`
	Modalities *struct{ Vision, Audio bool } `json:"modalities"`
	Template   string                        `json:"chat_template"`
	Caps       struct {
		Levels  []string `json:"reasoning_effort_levels"`
		Refused []string `json:"reasoning_effort_rejected"`
	} `json:"chat_template_caps"`
}

var thinkTemplate = regexp.MustCompile(`<think|</think|enable_thinking|reasoning_content|reasoning_effort|thinking_budget`)

// think reads from the chat template whether the model reasons and what steers it.
func (p llamaProps) think() (t ThinkCaps) {
	if p.Template == "" && p.Caps.Levels == nil {
		return
	}
	t.Known, t.Levels, t.Refused = true, p.Caps.Levels, p.Caps.Refused
	t.Thinks = len(t.Levels) > 0 || thinkTemplate.MatchString(p.Template)
	t.Switch = strings.Contains(p.Template, "enable_thinking") || slices.Contains(t.Levels, "none")
	if t.Thinks {
		t.Cap = capLlama
	}
	return
}

func (u *Upstream) llamaInfo(ctx context.Context) (ServerInfo, error) {
	info := ServerInfo{Mode: "single", unlisted: ThinkCaps{Cap: capLlama}} // the limit does no harm to a model that never reasons
	var p llamaProps
	if err := u.JSON(ctx, "GET", "/props", nil, &p); err != nil {
		return info, err
	}
	var list modelList
	u.JSON(ctx, "GET", "/models", nil, &list) // older servers have no list; /props is enough
	var loaded []string
	for _, m := range list.Data {
		e := m.entry("loaded")
		if m.Status != nil {
			info.Mode = "router"
			if e.inMemory() {
				loaded = append(loaded, e.ID)
			}
			if i := slices.Index(m.Status.Args, "--model"); e.Size == 0 && i >= 0 && i+1 < len(m.Status.Args) && isLoopbackHost(u.host()) {
				if st, err := os.Stat(m.Status.Args[i+1]); err == nil {
					e.Size = st.Size()
				}
			}
		}
		info.Models = append(info.Models, e)
	}
	info.Details = map[string]any{"build": p.Build}
	if was := u.last(); was.Asleep && find(info.Models, was.Model).Status == "loading" { // waking up, and still the same
		was.Models = info.Models
		return was, nil
	}
	if p.Role == "router" || info.Mode == "router" {
		info.Mode, info.MaxLoaded = "router", p.MaxInstances
		active := u.choose(info.Models, loaded)
		p = llamaProps{} // the router's own answer has no context size or modalities
		if slices.Contains(loaded, active) {
			info.Model = active
			u.JSON(ctx, "GET", "/props"+u.query(), nil, &p)
		}
		e := find(info.Models, active)
		info.NCtx, info.Vision, info.Asleep = e.NCtx, e.Vision, e.Status == "sleeping"
	} else if info.Model = p.Alias; info.Model == "" && len(info.Models) > 0 {
		info.Model = info.Models[0].ID
	}
	info.Slots, info.Think, info.Asleep = p.Slots, p.think(), info.Asleep || p.Sleeping
	if p.Defaults.NCtx > 0 {
		info.NCtx = p.Defaults.NCtx
	}
	if p.Modalities != nil {
		info.Vision, info.Audio = &p.Modalities.Vision, &p.Modalities.Audio
	}
	return info, nil
}

func (u *Upstream) ollamaInfo(ctx context.Context) (ServerInfo, error) {
	info := ServerInfo{Mode: "router"}
	var tags, running struct {
		Models []struct {
			Name    string  `json:"name"`
			Size    int64   `json:"size"`
			NCtx    flexInt `json:"context_length"`
			Details struct {
				Params string `json:"parameter_size"`
				Quant  string `json:"quantization_level"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := u.JSON(ctx, "GET", "/api/tags", nil, &tags); err != nil {
		return info, err
	}
	u.JSON(ctx, "GET", "/api/ps", nil, &running) // without it nothing is shown as loaded
	ctxOf := map[string]int{}
	var loaded []string
	for _, m := range running.Models {
		loaded, ctxOf[m.Name] = append(loaded, m.Name), int(m.NCtx)
	}
	for _, m := range tags.Models {
		e := ModelEntry{ID: m.Name, Status: "unloaded", Size: m.Size, Params: m.Details.Params, Quant: m.Details.Quant}
		if slices.Contains(loaded, m.Name) {
			e.Status, e.NCtx = "loaded", ctxOf[m.Name]
		}
		info.Models = append(info.Models, e)
	}
	active := u.choose(info.Models, loaded)
	info.Model, info.NCtx = active, ctxOf[active]
	if active == "" {
		return info, nil
	}
	var show struct {
		Capabilities []string       `json:"capabilities"`
		Info         map[string]any `json:"model_info"`
		Thinking     *struct {
			Values []any `json:"values"` // names of levels, or true and false
		} `json:"thinking"`
	}
	if u.JSON(ctx, "POST", "/api/show", map[string]any{"model": active}, &show) == nil {
		info.Think.Known = true
		if show.Capabilities != nil {
			v := slices.Contains(show.Capabilities, "vision")
			info.Vision = &v
			t := slices.Contains(show.Capabilities, "tools")
			info.Tools = &t
		}
		if t := &info.Think; show.Thinking != nil {
			for _, v := range show.Thinking.Values {
				switch v := v.(type) {
				case string:
					t.Levels, t.Thinks = append(t.Levels, v), true
				case bool:
					t.Thinks, t.Switch = t.Thinks || v, t.Switch || !v
				}
			}
		} else if slices.Contains(show.Capabilities, "thinking") {
			t.Thinks, t.Switch, t.Levels = true, true, []string{"low", "medium", "high", "max"}
		}
		for k, v := range show.Info {
			if n, ok := v.(float64); ok && strings.HasSuffix(k, ".context_length") {
				i := slices.IndexFunc(info.Models, func(e ModelEntry) bool { return e.ID == active })
				if i >= 0 {
					info.Models[i].NTrain = int(n)
				}
			}
		}
	}
	return info, nil
}

func (u *Upstream) openaiInfo(ctx context.Context, kind string) (ServerInfo, error) {
	info := ServerInfo{Mode: "router"}
	models, unlisted, err := u.models(ctx, kind)
	if c := statusOf(err); err != nil && c != http.StatusNotFound && c != http.StatusMethodNotAllowed {
		return info, err // without a model list a server can still chat once a model name is typed in
	}
	info.Models, info.unlisted = models, unlisted
	if info.Model = u.routedModel(); info.Model == "" { // a name typed in by the user need not be listed
		info.Model = u.choose(info.Models, nil)
	}
	if e := find(info.Models, info.Model); e.ID != "" {
		info.NCtx, info.Vision, info.Tools, info.Think, info.MaxOut = e.NCtx, e.Vision, e.Tools, e.think, e.MaxOut
	} else {
		info.Think = info.unlisted
	}
	return info, nil
}

// SetLoaded loads or unloads a model where the server can.
func (u *Upstream) SetLoaded(ctx context.Context, model string, on bool) error {
	kind, err := u.Kind(ctx)
	if err != nil {
		return err
	}
	switch kind {
	case kindOllama:
		keep := any(0)
		if on {
			keep = "30m"
		}
		return u.JSON(ctx, "POST", "/api/generate", map[string]any{"model": model, "keep_alive": keep, "stream": false}, &struct{}{})
	case kindLlama:
	default:
		return errors.New("this endpoint cannot load or unload models")
	}
	path, there := "/models/unload", "not running"
	if on {
		path, there = "/models/load", "already running"
	}
	err = u.JSON(ctx, "POST", path, map[string]any{"model": model}, &struct{}{})
	if statusOf(err) == http.StatusBadRequest && strings.Contains(err.Error(), there) {
		return nil // it is as asked; another window or the server itself was faster
	}
	return err
}

// readSSE calls fn for each "data:" payload until [DONE] or EOF. Multi-line data is joined.
// One buffer serves the whole stream, so a payload is only valid during the call.
func readSSE(r io.Reader, fn func(data []byte) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line, data []byte
	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		d := data
		data = data[:0]
		if string(d) == "[DONE]" {
			return io.EOF
		}
		return fn(d)
	}
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if len(line)+len(data) > 16<<20 {
			return errors.New("sse event too large")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		text := bytes.TrimRight(line, "\r\n")
		line = line[:0]
		if rest, ok := bytes.CutPrefix(text, []byte("data:")); ok {
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(rest, []byte(" "))...)
		} else if len(text) == 0 {
			if e := flush(); e != nil {
				if e == io.EOF {
					return nil
				}
				return e
			}
		}
		if err != nil {
			if e := flush(); e != nil && e != io.EOF {
				return e
			}
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// parseProm parses Prometheus text into name -> value, summing labelled series.
func parseProm(text string) map[string]float64 {
	out := map[string]float64{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		name, rest := line, ""
		if i := strings.IndexByte(line, '{'); i >= 0 {
			j := strings.LastIndexByte(line, '}')
			if j < i {
				continue
			}
			name, rest = line[:i], line[j+1:]
		} else if i := strings.IndexAny(line, " \t"); i >= 0 {
			name, rest = line[:i], line[i:]
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v, err := strconv.ParseFloat(f[0], 64)
		if err != nil || v != v {
			continue
		}
		out[strings.TrimPrefix(name, "llamacpp:")] += v
	}
	return out
}

type Telemetry struct {
	Endpoint  string   `json:"endpoint"`
	Online    bool     `json:"online"`
	State     string   `json:"state"`    // connected | loading | reconnecting | offline
	RetryIn   int      `json:"retry_in"` // seconds until the next attempt
	Error     string   `json:"error,omitempty"`
	Kind      string   `json:"kind"`
	Ping      *float64 `json:"ping_ms"`
	Model     string   `json:"model"`
	SlotsBusy int      `json:"slots_busy"`
	Slots     int      `json:"slots"`
	Deferred  *float64 `json:"deferred"`
	PromptTPS *float64 `json:"prompt_tps"` // of the last request, else the server's average
	GenTPS    *float64 `json:"gen_tps"`
	PromptSum *float64 `json:"prompt_total"`
	GenSum    *float64 `json:"gen_total"`
	Cache     *float64 `json:"cache_pct"`
	Spec      *float64 `json:"spec_pct"`
	NCtx      int      `json:"n_ctx"`
	RSS       uint64   `json:"rss"`
	Launch    string   `json:"launch"`
}

func ptr(f float64) *float64 { return &f }

var pingPath = map[string]string{kindLlama: "/health", kindOllama: "/api/version", kindOpenAI: "/v1/models",
	kindResponses: "/v1/models", kindAnthropic: "/v1/models?limit=1", kindGemini: "/v1beta/models?pageSize=1"}

// ping times the lightest request a server has. A llama-server that is still loading answers 503.
func (u *Upstream) ping(ctx context.Context) (took time.Duration, loading bool, err error) {
	kind, err := u.Kind(ctx)
	if err != nil {
		return 0, false, err
	}
	start := time.Now()
	res, err := u.do(ctx, "GET", pingPath[kind], nil)
	took = time.Since(start)
	switch code := statusOf(err); {
	case code == http.StatusServiceUnavailable && kind == kindLlama:
		return took, true, nil
	case code == http.StatusNotFound || code == http.StatusMethodNotAllowed: // it did answer
		return took, false, nil
	case err != nil:
		return 0, false, err
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20)) // read to the end so the connection is reused
	res.Body.Close()
	return took, false, nil
}

// telemetry is one look at the server. A busy llama-server answers /health at once but can hold back
// /slots and /metrics until its current batch is done, so only the ping decides whether it is online.
func (u *Upstream) telemetry(info ServerInfo) Telemetry {
	t := Telemetry{Endpoint: u.ep.ID, Model: info.Model, Slots: info.Slots, NCtx: info.NCtx, Kind: info.Kind, RSS: rss()}
	limit := 3 * time.Second
	if !isLocalHost(u.host()) {
		limit = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	took, loading, err := u.ping(ctx)
	cancel()
	if err != nil {
		t.Error = redact(err.Error())
		return t
	}
	t.Online, t.Ping = true, ptr(float64(took.Microseconds())/1000)
	if loading {
		t.State = "loading"
	}
	u.mu.RLock()
	last := u.timings
	u.mu.RUnlock()
	if last.PredN > 0 {
		t.PromptTPS, t.GenTPS = ptr(last.PromptPS), ptr(last.PredPS)
	}
	if n := last.CacheN + last.PromptN; n > 0 {
		t.Cache = ptr(100 * last.CacheN / n)
	}
	if last.DraftN > 0 {
		t.Spec = ptr(100 * last.DraftOK / last.DraftN)
	}
	if info.Kind != kindLlama || loading || info.Mode == "router" && info.Model == "" {
		return t
	}
	ctx, cancel = context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if res, err := u.do(ctx, "GET", "/metrics"+u.query(), nil); err == nil {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		t.addMetrics(parseProm(string(b)))
		return t
	}
	if info.Asleep { // unlike /metrics, /slots wakes a model, and asking often would never let it sleep
		return t
	}
	var slots []struct {
		Busy bool `json:"is_processing"`
	}
	if u.JSON(ctx, "GET", "/slots"+u.query(), nil, &slots) == nil {
		t.Slots = len(slots)
		for _, s := range slots {
			if s.Busy {
				t.SlotsBusy++
			}
		}
	}
	return t
}

func (t *Telemetry) addMetrics(m map[string]float64) {
	set := func(dst **float64, k string) {
		if v, ok := m[k]; ok {
			*dst = ptr(v)
		}
	}
	if t.PromptTPS == nil && m["prompt_tokens_seconds"] > 0 {
		set(&t.PromptTPS, "prompt_tokens_seconds")
	}
	if t.GenTPS == nil && m["predicted_tokens_seconds"] > 0 {
		set(&t.GenTPS, "predicted_tokens_seconds")
	}
	t.SlotsBusy = int(m["requests_processing"])
	set(&t.PromptSum, "prompt_tokens_total")
	set(&t.GenSum, "tokens_predicted_total")
	set(&t.Deferred, "requests_deferred")
	cached, ok := m["prompt_tokens_cached_total"]
	if !ok {
		cached, ok = m["prompt_tokens_cache_total"] // name used by older builds
	}
	if n := cached + m["prompt_tokens_total"]; ok && n > 0 {
		t.Cache = ptr(100 * cached / n)
	}
	if n := m["spec_decode_num_draft_tokens_total"]; n > 0 {
		t.Spec = ptr(100 * m["spec_decode_num_accepted_tokens_total"] / n)
	}
}

// rememberModel keeps the model the user last loaded on a server this app runs.
func (s *Server) rememberModel(name string) {
	if name == "" || !s.launch.Status().Managed || loadState(s.home).LastModel == name {
		return
	}
	updateState(s.home, func(st *appState) { st.LastModel = name }) // only a convenience
}

const maxRetry = 15 * time.Second

// watcher turns poll results into a connection state, with growing pauses while nothing answers.
type watcher struct {
	fails int
	seen  bool // this server has answered before
}

func (w *watcher) next(ok bool, poll time.Duration) (state string, wait time.Duration) {
	if ok {
		w.fails, w.seen = 0, true
		return "connected", poll
	}
	wait = min(maxRetry, time.Second<<min(w.fails, 4))
	w.fails++
	if w.seen && w.fails <= 5 {
		return "reconnecting", wait
	}
	return "offline", wait
}

// Poke makes the connection check run now instead of at its next turn.
func (s *Server) Poke() {
	select {
	case s.poke <- struct{}{}:
	default:
	}
}

func (s *Server) pollEvery(kind string) time.Duration {
	poll := time.Duration(s.prefs.num("poll_ms", 1000, 500, 60000)) * time.Millisecond
	if kind == kindOpenAI && !isLocalHost(s.up().host()) {
		return max(poll, 30*time.Second) // someone else's server, and its model list is not free
	}
	return poll
}

func (s *Server) telemetryLoop() {
	var (
		w     watcher
		up    *Upstream
		gen   = -1
		state string
	)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-s.poke:
		case <-timer.C:
		}
		if s.bus.Count() == 0 || s.hidden.Load() {
			timer.Reset(time.Second) // nobody is looking: no requests
			continue
		}
		cur := s.up()
		cur.mu.RLock()
		now, info, at := cur.gen, cur.info, cur.infoAt // a reply that loads another model renews them
		cur.mu.RUnlock()
		if cur != up || now != gen {
			up, gen, w, state = cur, now, watcher{}, ""
		}
		t := up.telemetry(info)
		if t.Online && time.Since(at) > max(10*time.Second, s.pollEvery(info.Kind)) {
			if i, err := up.Info(); err == nil {
				info = i
				t.Model, t.NCtx, t.Kind = info.Model, info.NCtx, info.Kind
				if up == s.eps.local() && info.Mode == "router" && info.Kind == kindLlama {
					s.rememberModel(info.Model)
				}
			}
		}
		next, wait := w.next(t.Online, s.pollEvery(info.Kind))
		if t.State == "" {
			t.State = next
		}
		if t.State != state {
			logger.Info("connection", "state", t.State, "kind", t.Kind, "error", t.Error)
			state = t.State
		}
		t.RetryIn = int(wait.Seconds())
		t.Launch = s.launch.Status().Message
		s.bus.Emit("", "telemetry", t)
		timer.Reset(wait)
	}
}
