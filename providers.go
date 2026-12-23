// The services the app knows by name, their model lists, and how each of them wants its key.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Provider is a template for a server entry. Everything in it can be changed afterwards.
type Provider struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Kind  string `json:"kind"`
	Env   string `json:"env,omitempty"` // where its key usually is
	Local bool   `json:"local,omitempty"`
}

var providers = []Provider{
	{Name: "llama.cpp", URL: "http://127.0.0.1:8080", Kind: kindLlama, Local: true},
	{Name: "Ollama", URL: "http://localhost:11434/v1", Kind: kindOllama, Local: true},
	{Name: "LM Studio", URL: "http://localhost:1234/v1", Kind: kindOpenAI, Local: true},
	{Name: "vLLM", URL: "http://localhost:8000/v1", Kind: kindOpenAI, Local: true},
	{Name: "Anthropic", URL: "https://api.anthropic.com", Kind: kindAnthropic, Env: "ANTHROPIC_API_KEY"},
	{Name: "OpenAI", URL: "https://api.openai.com/v1", Kind: kindResponses, Env: "OPENAI_API_KEY"},
	{Name: "OpenAI, chat completions", URL: "https://api.openai.com/v1", Kind: kindOpenAI, Env: "OPENAI_API_KEY"},
	{Name: "Google Gemini", URL: "https://generativelanguage.googleapis.com", Kind: kindGemini, Env: "GEMINI_API_KEY"},
	{Name: "Google Gemini, OpenAI format", URL: "https://generativelanguage.googleapis.com/v1beta/openai/", Kind: kindOpenAI, Env: "GEMINI_API_KEY"},
	{Name: "DeepSeek", URL: "https://api.deepseek.com", Kind: kindOpenAI, Env: "DEEPSEEK_API_KEY"},
	{Name: "DeepSeek, Anthropic format", URL: "https://api.deepseek.com/anthropic", Kind: kindAnthropic, Env: "DEEPSEEK_API_KEY"},
	{Name: "OpenRouter", URL: "https://openrouter.ai/api/v1", Kind: kindOpenAI, Env: "OPENROUTER_API_KEY"},
	{Name: "xAI", URL: "https://api.x.ai/v1", Kind: kindOpenAI, Env: "XAI_API_KEY"},
	{Name: "Mistral", URL: "https://api.mistral.ai/v1", Kind: kindOpenAI, Env: "MISTRAL_API_KEY"},
	{Name: "Moonshot (Kimi)", URL: "https://api.moonshot.ai/v1", Kind: kindOpenAI, Env: "MOONSHOT_API_KEY"},
}

// usualKey reports a variable that goes to the service it is named after.
func usualKey(x Endpoint) bool {
	return slices.ContainsFunc(providers, func(p Provider) bool { return p.Env != "" && x.Key == "env:"+p.Env && hostOf(p.URL) == hostOf(x.URL) })
}

// kindOf knows the services whose native format cannot be found out by asking.
func kindOf(u *url.URL) string {
	switch h := strings.ToLower(u.Hostname()); {
	case h == "api.anthropic.com", strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/anthropic"):
		return kindAnthropic
	case h == "generativelanguage.googleapis.com" && !strings.Contains(u.Path, "/openai"):
		return kindGemini
	case h == "api.openai.com":
		return kindResponses
	}
	return ""
}

// first tells the service that made the Anthropic format from others that copy it.
func (u *Upstream) first() bool { return strings.EqualFold(u.host(), "api.anthropic.com") }

// sign adds the key the way the server wants it.
func (u *Upstream) sign(h http.Header, key string) {
	u.mu.RLock()
	kind := u.kind
	u.mu.RUnlock()
	if kind == kindAnthropic {
		version := "2023-06-01" // what servers that copy the API know
		if u.first() {
			version = "2026-10-21"
		}
		h.Set("anthropic-version", version)
	}
	switch {
	case key == "":
	case kind == kindAnthropic && u.ep.Auth != "bearer":
		h.Set("x-api-key", key)
	case kind == kindGemini:
		h.Set("x-goog-api-key", key)
	default:
		h.Set("Authorization", "Bearer "+key)
	}
}

// ---- model lists ----

// models reads the list of a server other than llama-server and Ollama, and what to assume about one not on it.
func (u *Upstream) models(ctx context.Context, kind string) ([]ModelEntry, ThinkCaps, error) {
	switch kind {
	case kindAnthropic:
		return u.anthropicModels(ctx)
	case kindGemini:
		return u.geminiModels(ctx)
	}
	var list modelList
	err := u.JSON(ctx, "GET", "/v1/models", nil, &list)
	out := []ModelEntry{}
	states := map[string]ModelEntry{}
	if err == nil {
		states = u.lmStates(ctx)
	}
	for _, m := range list.Data {
		if kind == kindResponses && notChat.MatchString(m.ID) {
			continue
		}
		e := m.entry("available")
		e.think = m.think(u.host())
		if s, ok := states[m.ID]; ok {
			e.Status, e.Quant, e.NCtx = s.Status, s.Quant, cmp.Or(s.NCtx, e.NCtx)
			e.Vision, e.Tools = cmp.Or(s.Vision, e.Vision), cmp.Or(s.Tools, e.Tools)
		}
		out = append(out, e)
	}
	return out, modelItem{}.think(u.host()), err
}

// OpenAI lists everything it serves; these cannot hold a conversation.
var notChat = regexp.MustCompile(`embedding|whisper|tts|dall-e|image|moderation|transcribe|realtime|audio|sora|babbage|davinci`)

const lmPath = "/api/v0/models"

// lmStates asks LM Studio which models are in memory. Other servers do not have the address.
func (u *Upstream) lmStates(ctx context.Context) map[string]ModelEntry {
	if !isLocalHost(u.host()) || u.refuses("", lmPath) {
		return nil
	}
	var list struct {
		Data []struct {
			ID, Type, State, Quantization string
			Loaded                        flexInt  `json:"loaded_context_length"`
			Max                           flexInt  `json:"max_context_length"`
			Can                           []string `json:"capabilities"`
		}
	}
	if err := u.JSON(ctx, "GET", lmPath, nil, &list); err != nil || len(list.Data) == 0 || list.Data[0].State == "" {
		if ctx.Err() == nil {
			u.refuse("", lmPath)
		}
		return nil
	}
	out := map[string]ModelEntry{}
	for _, m := range list.Data {
		e := ModelEntry{Status: "unloaded", Quant: m.Quantization, NCtx: int(cmp.Or(m.Loaded, m.Max))}
		if m.State == "loaded" {
			e.Status = "loaded"
		}
		if v := m.Type == "vlm"; m.Type != "" {
			e.Vision = &v
		}
		if t := slices.Contains(m.Can, "tool_use"); m.Can != nil {
			e.Tools = &t
		}
		out[m.ID] = e
	}
	return out
}

type supported struct {
	Supported bool `json:"supported"`
}

func (u *Upstream) anthropicModels(ctx context.Context) ([]ModelEntry, ThinkCaps, error) {
	unlisted := ThinkCaps{Try: true, Adapt: u.first()}
	var list struct {
		Data []struct {
			ID   string
			Name string `json:"display_name"`
			In   int    `json:"max_input_tokens"`
			Out  int    `json:"max_tokens"`
			Can  *struct {
				Image    supported                  `json:"image_input"`
				Effort   map[string]json.RawMessage `json:"effort"`
				Thinking struct {
					supported
					Types map[string]supported `json:"types"`
				} `json:"thinking"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	err := u.JSON(ctx, "GET", "/v1/models?limit=1000", nil, &list)
	if statusOf(err) == http.StatusNotFound { // DeepSeek has its list next to the Anthropic address, not under it
		base, key := u.get()
		if head, ok := strings.CutSuffix(base.String(), "/anthropic"); ok {
			side, e := NewUpstream(head, key)
			if e != nil {
				return nil, unlisted, err
			}
			defer side.http.CloseIdleConnections()
			var other modelList
			if side.JSON(ctx, "GET", "/models", nil, &other) == nil {
				out := []ModelEntry{}
				for _, m := range other.Data {
					e := m.entry("available")
					e.think = m.think(u.host())
					out = append(out, e)
				}
				return out, unlisted, nil
			}
		}
	}
	yes := true
	out := []ModelEntry{}
	for _, m := range list.Data {
		e := ModelEntry{ID: m.ID, Name: m.Name, Status: "available", NCtx: m.In, MaxOut: m.Out, Tools: &yes, think: unlisted}
		if c := m.Can; c != nil {
			e.Vision = &c.Image.Supported
			t := ThinkCaps{Known: true, Thinks: c.Thinking.Supported, Switch: c.Thinking.Types["disabled"].Supported, Adapt: c.Thinking.Types["adaptive"].Supported}
			for _, l := range effortLevels {
				var s supported
				if json.Unmarshal(c.Effort[l], &s) == nil && s.Supported {
					t.Levels = append(t.Levels, l)
				}
			}
			if t.Thinks && !t.Adapt && c.Thinking.Types["enabled"].Supported {
				t.Cap = capAnthropic
			}
			e.think = t
		}
		out = append(out, e)
	}
	return out, unlisted, err
}

func (u *Upstream) geminiModels(ctx context.Context) ([]ModelEntry, ThinkCaps, error) {
	out, yes := []ModelEntry{}, true
	for page := ""; ; {
		var list struct {
			Models []struct {
				Name     string
				Display  string `json:"displayName"`
				In       int    `json:"inputTokenLimit"`
				Out      int    `json:"outputTokenLimit"`
				Thinking bool
				Methods  []string `json:"supportedGenerationMethods"`
			}
			Next string `json:"nextPageToken"`
		}
		if err := u.JSON(ctx, "GET", "/v1beta/models?pageSize=1000&pageToken="+url.QueryEscape(page), nil, &list); err != nil {
			return out, ThinkCaps{Try: true}, err
		}
		for _, m := range list.Models {
			if id := strings.TrimPrefix(m.Name, "models/"); slices.Contains(m.Methods, "generateContent") {
				out = append(out, ModelEntry{ID: id, Name: m.Display, Status: "available", NCtx: m.In, MaxOut: m.Out, Vision: &yes, Tools: &yes, think: geminiThink(id, m.Thinking)})
			}
		}
		if page = list.Next; page == "" || len(out) > 2000 {
			return out, ThinkCaps{Try: true}, nil
		}
	}
}

func geminiThink(id string, thinks bool) ThinkCaps {
	t := ThinkCaps{Known: true, Thinks: thinks}
	switch {
	case !thinks:
	case strings.Contains(id, "2.5"): // the only family that takes a number of tokens
		t.Cap, t.Switch = capGemini, !strings.Contains(id, "pro")
	default:
		t.Levels = []string{"low", "medium", "high"}
	}
	return t
}

// ---- routes ----

// Found is a model server that answers on this computer.
type Found struct {
	Provider
	Models []string `json:"models"`
	Loaded []string `json:"loaded,omitempty"`
}

// detectLocal looks for model servers at their usual ports.
func detectLocal(ctx context.Context, places []Provider) []Found {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := []Found{}
	for _, p := range places {
		if !p.Local {
			continue
		}
		wg.Go(func() {
			u, err := NewUpstream(p.URL, "")
			if err != nil {
				return
			}
			defer u.http.CloseIdleConnections()
			f := Found{Provider: p, Models: []string{}}
			if f.Kind, err = u.Kind(ctx); err != nil {
				return
			}
			info, err := u.Info()
			if err != nil {
				return
			}
			for _, m := range info.Models {
				if f.Models = append(f.Models, m.ID); m.inMemory() {
					f.Loaded = append(f.Loaded, m.ID)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			out = append(out, f)
		})
	}
	wg.Wait()
	slices.SortFunc(out, func(a, b Found) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (s *Server) providerRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/providers", api(func(r *http.Request) (any, error) { return providers, nil }))
	m.HandleFunc("GET /api/providers/local", api(func(r *http.Request) (any, error) { return detectLocal(r.Context(), providers), nil }))
	m.HandleFunc("POST /api/providers/test", api(func(r *http.Request) (any, error) {
		x, err := body[Endpoint](r)
		if err != nil {
			return nil, err
		}
		return s.tryEndpoint(r.Context(), x)
	}))
}

// tryEndpoint checks an entry before it is saved: does it answer, how fast, and with which models.
func (s *Server) tryEndpoint(ctx context.Context, x Endpoint) (map[string]any, error) {
	if err := x.check(); err != nil {
		return nil, err
	}
	if strings.HasPrefix(x.Key, "••••") { // the stored one, if it still goes to the same address
		s.eps.mu.Lock()
		old, ok := s.eps.lookup(x.ID)
		s.eps.mu.Unlock()
		if !ok || hostOf(old.URL) != hostOf(x.URL) {
			return nil, errors.New("enter the key again when you change the address")
		}
		x.Key = old.Key
	}
	noteSecret(x.Key)
	key, err := s.vault.reveal(x.ID, x.Key)
	if err != nil {
		return nil, err
	}
	u, err := NewUpstream(x.URL, key)
	if err != nil {
		return nil, err
	}
	defer u.http.CloseIdleConnections()
	u.kind, u.ep, u.routed = x.Kind, x, x.Default
	info, err := u.Info()
	if err != nil {
		return nil, err
	}
	took, _, err := u.ping(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ping_ms": float64(took.Microseconds()) / 1000, "info": info}, nil
}
