package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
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
	Hooks      map[string][]Hook    `json:"hooks"`
	MCP        map[string]MCPConfig `json:"mcp"`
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

// Upstream is the active llama-server.
type Upstream struct {
	mu     sync.RWMutex
	base   *url.URL
	key    string
	http   *http.Client
	last   Timings
	routed string // loaded model of a router, sent with requests that name none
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
	u := &Upstream{http: &http.Client{}}
	return u, u.Set(raw, key)
}

func (u *Upstream) Set(raw, key string) error {
	p, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return fmt.Errorf("upstream must be an http(s) URL, got %q", raw)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.base, u.key, u.last, u.routed = p, key, Timings{}, ""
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

func (u *Upstream) URL() string { b, _ := u.get(); return b.Redacted() }

var proxied = []string{"/v1/chat/completions", "/v1/responses", "/v1/embeddings", "/v1/audio/speech", "/v1/messages",
	"/v1/models", "/props", "/slots", "/metrics", "/health", "/models", "/models/load", "/models/unload",
	"/tokenize", "/detokenize", "/apply-template", "/infill", "/rerank", "/tools"}

func (u *Upstream) Proxy(prefix string) http.Handler {
	rp := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			base, key := u.get()
			p.Out.URL.Path = strings.TrimPrefix(p.Out.URL.Path, prefix)
			p.Out.URL.RawPath = ""
			p.SetURL(base)
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Origin")
			p.Out.Header.Del("Cookie")
			if key != "" {
				p.Out.Header.Set("Authorization", "Bearer "+key)
			}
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

func (u *Upstream) do(ctx context.Context, method, path string, in any) (*http.Response, error) {
	base, key := u.get()
	var rd io.Reader
	if m, ok := in.(map[string]any); ok {
		u.addModel(path, m)
	}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base.String()+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := u.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return nil, fmt.Errorf("llama-server %s %s: %s %s", method, path, res.Status, redact(string(b)))
	}
	return res, nil
}

func (u *Upstream) JSON(ctx context.Context, method, path string, in, out any) error {
	res, err := u.do(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(out)
}

type ServerInfo struct {
	Mode    string         `json:"mode"` // single | router
	Model   string         `json:"model"`
	NCtx    int            `json:"n_ctx"`
	Slots   int            `json:"slots"`
	Vision  bool           `json:"vision"`
	Audio   bool           `json:"audio"`
	Models  []ModelEntry   `json:"models"`
	Details map[string]any `json:"details,omitempty"`
}

type ModelEntry struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Info auto-detects single vs router mode.
func (u *Upstream) Info() (ServerInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	info := ServerInfo{Mode: "single", NCtx: 4096}
	type props struct {
		Role     string `json:"role"`
		Alias    string `json:"model_alias"`
		Slots    int    `json:"total_slots"`
		Build    string `json:"build_info"`
		Defaults struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		Modalities struct{ Vision, Audio bool } `json:"modalities"`
	}
	var p props
	if err := u.JSON(ctx, "GET", "/props", nil, &p); err != nil {
		return info, err
	}
	var models struct {
		Data []struct {
			ID     string `json:"id"`
			Status *struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	loaded := ""
	if err := u.JSON(ctx, "GET", "/models", nil, &models); err == nil {
		for _, m := range models.Data {
			e := ModelEntry{ID: m.ID, Status: "loaded"}
			if m.Status != nil {
				info.Mode, e.Status = "router", m.Status.Value
				if e.Status == "loaded" {
					loaded = m.ID
				}
			}
			info.Models = append(info.Models, e)
		}
	}
	if p.Role == "router" {
		info.Mode = "router"
	}
	if info.Mode == "router" {
		u.mu.Lock()
		// With nothing loaded, keep naming the last model so the next chat loads it again.
		if loaded != "" || !slices.ContainsFunc(info.Models, func(e ModelEntry) bool { return e.ID == u.routed }) {
			u.routed = loaded
			if loaded == "" && len(info.Models) > 0 {
				u.routed = info.Models[0].ID
			}
		}
		u.mu.Unlock()
		build := p.Build
		if loaded != "" { // the router's own /props has no context size or modalities
			var m props
			if err := u.JSON(ctx, "GET", "/props"+u.query(), nil, &m); err == nil {
				p = m
			}
		}
		info.Model, p.Alias, p.Build = loaded, loaded, build
	}
	info.Model, info.Slots = p.Alias, p.Slots
	info.Vision, info.Audio = p.Modalities.Vision, p.Modalities.Audio
	if p.Defaults.NCtx > 0 {
		info.NCtx = p.Defaults.NCtx
	}
	info.Details = map[string]any{"build": p.Build}
	if info.Model == "" && info.Mode != "router" && len(info.Models) > 0 {
		info.Model = info.Models[0].ID
	}
	return info, nil
}

// readSSE calls fn for each "data:" payload until [DONE] or EOF. Multi-line data is joined.
func readSSE(r io.Reader, fn func(data []byte) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var data []byte
	flush := func() error {
		if data == nil {
			return nil
		}
		d := data
		data = nil
		if string(d) == "[DONE]" {
			return io.EOF
		}
		return fn(d)
	}
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(rest, []byte(" "))...)
			if len(data) > 16<<20 {
				return errors.New("sse event too large")
			}
		} else if len(line) == 0 {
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
	Online    bool     `json:"online"`
	Model     string   `json:"model"`
	SlotsBusy int      `json:"slots_busy"`
	Slots     int      `json:"slots"`
	Deferred  *float64 `json:"deferred"`
	PromptTPS *float64 `json:"prompt_tps"`
	GenTPS    *float64 `json:"gen_tps"`
	PromptSum *float64 `json:"prompt_total"`
	GenSum    *float64 `json:"gen_total"`
	Cache     *float64 `json:"cache_pct"`
	Spec      *float64 `json:"spec_pct"`
	NCtx      int      `json:"n_ctx"`
	CtxUsed   int      `json:"ctx_used"`
	RSS       uint64   `json:"rss"`
	Launch    string   `json:"launch"`
}

func ptr(f float64) *float64 { return &f }

// telemetry merges /slots and /metrics with the timings of our own requests, which work without --metrics.
func (u *Upstream) telemetry(info ServerInfo) Telemetry {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t := Telemetry{Model: info.Model, Slots: info.Slots, NCtx: info.NCtx, RSS: rss()}
	var slots []struct {
		Busy bool `json:"is_processing"`
	}
	if err := u.JSON(ctx, "GET", "/slots"+u.query(), nil, &slots); err == nil {
		t.Online, t.Slots = true, len(slots)
		for _, s := range slots {
			if s.Busy {
				t.SlotsBusy++
			}
		}
	}
	if !t.Online && info.Mode == "router" { // a router with nothing loaded has no slots
		t.Online = u.JSON(ctx, "GET", "/health", nil, &struct{}{}) == nil
	}
	u.mu.RLock()
	last := u.last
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
	if res, err := u.do(ctx, "GET", "/metrics"+u.query(), nil); err == nil {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		m := parseProm(string(b))
		t.Online = true
		set := func(dst **float64, k string) {
			if v, ok := m[k]; ok {
				*dst = ptr(v)
			}
		}
		if m["prompt_tokens_seconds"] > 0 {
			set(&t.PromptTPS, "prompt_tokens_seconds")
		}
		if m["predicted_tokens_seconds"] > 0 {
			set(&t.GenTPS, "predicted_tokens_seconds")
		}
		set(&t.PromptSum, "prompt_tokens_total")
		set(&t.GenSum, "tokens_predicted_total")
		set(&t.Deferred, "requests_deferred")
		if c, ok := m["prompt_tokens_cache_total"]; ok && c+m["prompt_tokens_total"] > 0 {
			t.Cache = ptr(100 * c / (c + m["prompt_tokens_total"]))
		}
		for k, v := range m {
			if strings.HasPrefix(k, "spec_decode_") && strings.Contains(k, "accept") && m["spec_decode_num_draft_tokens_total"] > 0 {
				t.Spec = ptr(100 * v / m["spec_decode_num_draft_tokens_total"])
			}
		}
	}
	return t
}

// rememberModel keeps the model the user last loaded on a server this app runs.
func (s *Server) rememberModel(name string) {
	if name == "" || !s.launch.Status().Managed {
		return
	}
	if st := loadState(s.home); st.LastModel != name {
		st.LastModel = name
		saveState(s.home, st) // only a convenience, so a failure is not worth reporting
	}
}

func (s *Server) telemetryLoop() {
	var info ServerInfo
	var at time.Time
	var from string
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-tick.C:
		}
		if s.bus.Count() == 0 {
			continue // idle: no polling, no allocations
		}
		if time.Since(at) > 10*time.Second || from != s.up.URL() {
			info, _ = s.up.Info()
			at, from = time.Now(), s.up.URL()
			if info.Mode == "router" {
				s.rememberModel(info.Model)
			}
		}
		t := s.up.telemetry(info)
		t.CtxUsed = s.agents.CtxUsed()
		t.Launch = s.launch.Status().Message
		s.bus.Emit("", "telemetry", t)
	}
}
