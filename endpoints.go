// The model servers the user has set up, and the one connection each of them gets.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// localID is the llama-server this app finds or starts itself.
const localID = "local"

// Endpoint is one model server.
type Endpoint struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	URL     string  `json:"url"`
	Kind    string  `json:"kind,omitempty"`     // empty: found out on first contact
	Key     string  `json:"key,omitempty"`      // vault:… or env:NAME, never the key itself
	Auth    string  `json:"auth,omitempty"`     // bearer: for Anthropic-style servers that want it instead of x-api-key
	Default string  `json:"default,omitempty"`  // model used until another one is picked
	NCtx    int     `json:"n_ctx,omitempty"`    // for servers that do not report one
	Vision  *bool   `json:"vision,omitempty"`   // likewise
	RateIn  float64 `json:"rate_in,omitempty"`  // price of a million prompt tokens
	RateOut float64 `json:"rate_out,omitempty"` // price of a million generated tokens
	Fixed   bool    `json:"fixed,omitempty"`    // comes from settings.json

	Models map[string]ModelSetup `json:"models,omitempty"` // what the user knows better than the server
}

// ModelSetup corrects what a server says, or fails to say, about one model.
type ModelSetup struct {
	NCtx      int      `json:"n_ctx,omitempty"`
	MaxOut    int      `json:"max_out,omitempty"`
	Tools     *bool    `json:"tools,omitempty"`
	Vision    *bool    `json:"vision,omitempty"`
	Reasoning *bool    `json:"reasoning,omitempty"`
	Cache     *bool    `json:"prompt_cache,omitempty"`
	RateIn    *float64 `json:"rate_in,omitempty"`
	RateOut   *float64 `json:"rate_out,omitempty"`
	RateCache *float64 `json:"rate_cache,omitempty"` // prompt tokens read from the server's cache
}

func (m ModelSetup) check() error {
	for _, r := range []*float64{m.RateIn, m.RateOut, m.RateCache} {
		if r != nil && !(*r >= 0 && *r < 1e6) {
			return errors.New("prices cannot be negative")
		}
	}
	if m.NCtx < 0 || m.NCtx > 1<<24 || m.MaxOut < 0 || m.MaxOut > 1<<24 {
		return errors.New("token limits cannot be negative")
	}
	return nil
}

type endpointFile struct {
	Schema int        `json:"schema"`
	Active string     `json:"active,omitempty"`
	Items  []Endpoint `json:"items"`
}

// Endpoints owns endpoints.json and hands out one Upstream per server.
type Endpoints struct {
	mu    sync.Mutex
	path  string
	doc   endpointFile
	fixed []Endpoint
	pool  map[string]*Upstream
	own   *Upstream // the entry for localID, set once
	vault *Vault
}

func newEndpoints(home string, cfg *Config, vault *Vault) (*Endpoints, error) {
	e := &Endpoints{path: filepath.Join(home, "endpoints.json"), pool: map[string]*Upstream{}, vault: vault}
	if err := readDoc(e.path, &e.doc); err != nil {
		return nil, err
	}
	for i, p := range cfg.Presets {
		e.fixed = append(e.fixed, Endpoint{ID: fmt.Sprintf("preset-%d", i+1), Name: p.Name, URL: p.URL, Key: p.Key, Fixed: true})
	}
	key, err := resolveKey(cfg.APIKey)
	if err != nil {
		return nil, fmt.Errorf("settings.json, api_key: %w", err)
	}
	up, err := NewUpstream(cfg.Upstream, key)
	if err != nil {
		return nil, err
	}
	up.ep = Endpoint{ID: localID, Name: "Local"}
	e.own, e.pool[localID] = up, up
	for _, x := range append(slices.Clone(e.doc.Items), e.fixed...) {
		noteSecret(x.Key)
	}
	noteSecret(cfg.APIKey)
	e.migrate()
	return e, nil
}

// migrate moves keys that earlier versions kept in endpoints.json into the vault. Without a place for them they
// stay and keep working; the page asks for a passphrase.
func (e *Endpoints) migrate() {
	e.mu.Lock()
	defer e.mu.Unlock()
	moved := false
	for i, x := range e.doc.Items {
		if !plainKey(x.Key) {
			continue
		}
		ref, err := e.vault.protect(x.ID, x.Key)
		if err != nil {
			logger.Warn("a key is still in endpoints.json", "server", x.ID, "error", err)
			return
		}
		e.doc.Items[i].Key, moved = ref, true
		e.drop(x.ID)
	}
	if moved {
		if err := e.save(); err != nil {
			logger.Warn("endpoints.json could not be rewritten without its keys", "error", err)
		}
	}
}

// plainKey reports a stored key that is not a reference.
func plainKey(k string) bool {
	return k != "" && !envRef.MatchString(k) && !strings.HasPrefix(k, vaultRef)
}

func (e *Endpoints) local() *Upstream { return e.own }

// lookup needs the lock.
func (e *Endpoints) lookup(id string) (Endpoint, bool) {
	for _, x := range append(slices.Clone(e.doc.Items), e.fixed...) {
		if x.ID == id {
			return x, true
		}
	}
	return Endpoint{}, false
}

// active is the endpoint shown in the window and used by chats that have not picked one.
func (e *Endpoints) active() *Upstream {
	e.mu.Lock()
	id := e.doc.Active
	e.mu.Unlock()
	if id != "" { // get would ask back here for an empty one
		if u, err := e.get(id); err == nil {
			return u
		}
	}
	return e.local()
}

// get returns the connection to an endpoint; an empty id means the active one.
func (e *Endpoints) get(id string) (*Upstream, error) {
	if id == "" {
		return e.active(), nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if u := e.pool[id]; u != nil {
		return u, nil
	}
	x, ok := e.lookup(id)
	if !ok {
		return nil, errors.New("this chat used a server that is no longer set up; pick a model from another one")
	}
	key, err := e.vault.reveal(x.ID, x.Key)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", x.Name, err)
	}
	u, err := NewUpstream(x.URL, key)
	if err != nil {
		return nil, err
	}
	u.kind, u.ep, u.routed = x.Kind, x, x.Default
	e.pool[id] = u
	return u, nil
}

// pick understands "model", "server:model" and "server:", with the server's id or name.
func (e *Endpoints) pick(spec string) (id, model string, err error) {
	for _, x := range e.list() {
		for _, n := range []string{x.ID, x.Name} {
			if len(spec) > len(n) && spec[len(n)] == ':' && strings.EqualFold(spec[:len(n)], n) {
				return x.ID, spec[len(n)+1:], nil
			}
		}
	}
	return "", spec, nil // some model names have a colon of their own
}

var envRef = regexp.MustCompile(`^env:([A-Za-z_][A-Za-z0-9_]*)$`)

// resolveKey turns env:NAME or $NAME into the variable's value, so the file need not hold the key.
func resolveKey(key string) (string, error) {
	m := envRef.FindStringSubmatch(key)
	if m == nil {
		m = dollarRef.FindStringSubmatch(key)
	}
	if m == nil {
		return key, nil
	}
	v := strings.TrimSpace(os.Getenv(m[1]))
	if v == "" {
		return "", fmt.Errorf("the environment variable %s is not set", m[1])
	}
	noteSecret(v)
	return v, nil
}

// maskKey shows enough of a key to recognise it.
func maskKey(key string) string {
	switch {
	case key == "" || envRef.MatchString(key):
		return key
	case strings.HasPrefix(key, vaultRef):
		return "••••" + key[len(vaultRef):]
	case len(key) < 12:
		return "••••"
	}
	return "••••" + key[len(key)-4:]
}

func (e *Endpoints) save() error { // needs the lock
	e.doc.Schema = 1
	b, err := json.MarshalIndent(e.doc, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(e.path, b, 0o600)
}

// EndpointView is what the page gets to see: never a key.
type EndpointView struct {
	Endpoint
	Active bool `json:"active"`
	Local  bool `json:"local"` // runs on this computer
	HasKey bool `json:"has_key"`
	Plain  bool `json:"plain_key,omitempty"` // still in the file, because there is no key store
}

func (e *Endpoints) list() []EndpointView {
	active := e.active().ep.ID
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []EndpointView{{Endpoint: Endpoint{ID: localID, Name: "Local", URL: e.own.URL()}, Local: isLocalHost(e.own.host())}}
	for _, x := range append(slices.Clone(e.doc.Items), e.fixed...) {
		p, err := url.Parse(x.URL)
		plain := plainKey(x.Key) && !x.Fixed
		x.HideKey()
		out = append(out, EndpointView{Endpoint: x, Local: err == nil && isLocalHost(p.Hostname()), HasKey: x.Key != "", Plain: plain})
	}
	for i := range out {
		out[i].Active = out[i].ID == active
	}
	return out
}

// HideKey replaces the key by its masked form and drops credentials from the URL.
func (x *Endpoint) HideKey() {
	x.Key = maskKey(x.Key)
	if p, err := url.Parse(x.URL); err == nil {
		x.URL = p.Redacted()
	}
}

// isLocalHost covers this computer and private networks, where running a model costs nothing per token.
func isLocalHost(h string) bool {
	if isLoopbackHost(h) || strings.HasSuffix(h, ".local") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// check tidies an entry and says what is wrong with it.
func (x *Endpoint) check() error {
	x.Name, x.URL, x.Key, x.Fixed = strings.TrimSpace(x.Name), strings.TrimSpace(x.URL), strings.TrimSpace(x.Key), false
	if x.Name == "" || len(x.Name) > 60 {
		return errors.New("give the server a name of up to 60 characters")
	}
	if !validKind(x.Kind) {
		return errors.New("kind must be " + strings.Join(kinds, ", "))
	}
	if x.Auth != "" && x.Auth != "bearer" {
		return errors.New("auth must be empty or bearer")
	}
	if len(x.Models) > 500 || len(x.Default) > 300 {
		return errors.New("too many model settings")
	}
	for id, m := range x.Models {
		if err := m.check(); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
	}
	if x.RateIn < 0 || x.RateOut < 0 || math.IsNaN(x.RateIn+x.RateOut) || x.NCtx < 0 || x.NCtx > 1<<24 {
		return errors.New("prices and context size cannot be negative")
	}
	if _, err := NewUpstream(x.URL, ""); err != nil {
		return err
	}
	p, _ := url.Parse(x.URL)
	if p.User != nil {
		return errors.New("put the credentials in the key field, not in the address")
	}
	x.Kind = cmp.Or(x.Kind, kindOf(p))
	return nil
}

var endpointID = regexp.MustCompile(`^ep-[a-z0-9]{1,32}$`)

// saved copies the entries added in the app, keys included.
func (e *Endpoints) saved() []Endpoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Endpoint{}, e.doc.Items...)
}

// replace swaps all entries for those of a backup. A backup holds no keys, so an entry that is still set up
// here for the same address keeps its own.
func (e *Endpoints) replace(items []Endpoint) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	next := []Endpoint{}
	for _, x := range items {
		if err := x.check(); err != nil {
			return fmt.Errorf("server %q: %w", x.Name, err)
		}
		if !endpointID.MatchString(x.ID) || slices.ContainsFunc(next, func(o Endpoint) bool { return o.ID == x.ID }) {
			x.ID = "ep-" + randID(4)
		}
		if strings.HasPrefix(x.Key, vaultRef) || envRef.MatchString(x.Key) && !usualKey(x) {
			x.Key = "" // it belongs to another computer, or a file from somewhere else wants a variable of this one
		}
		for _, o := range e.doc.Items {
			if x.Key == "" && o.ID == x.ID && hostOf(o.URL) == hostOf(x.URL) {
				x.Key = o.Key
			}
		}
		if plainKey(x.Key) { // someone wrote it in by hand
			ref, err := e.vault.protect(x.ID, x.Key)
			if err != nil {
				return fmt.Errorf("server %q: %w", x.Name, err)
			}
			x.Key = ref
		}
		next = append(next, x)
	}
	before := e.doc
	e.doc.Items = next
	if _, ok := e.lookup(before.Active); !ok && before.Active != localID {
		e.doc.Active = ""
	}
	if err := e.save(); err != nil {
		e.doc = before
		return err
	}
	for _, x := range before.Items {
		e.drop(x.ID)
	}
	return nil
}

// clear forgets all entries after the file was moved aside.
func (e *Endpoints) clear() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, x := range e.doc.Items {
		e.drop(x.ID)
		e.vault.drop(x.ID)
	}
	e.doc = endpointFile{}
}

// put adds or changes an endpoint. A masked key means the stored one stays.
func (e *Endpoints) put(x Endpoint) (string, error) {
	if err := x.check(); err != nil {
		return "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	at := slices.IndexFunc(e.doc.Items, func(o Endpoint) bool { return o.ID == x.ID })
	if x.ID != "" && at < 0 {
		return "", errors.New("unknown server")
	}
	if at >= 0 && strings.HasPrefix(x.Key, "••••") {
		old := e.doc.Items[at]
		if a, b := hostOf(old.URL), hostOf(x.URL); a != b { // a key must not follow an address someone else typed in
			return "", errors.New("enter the key again when you change the address")
		}
		x.Key = old.Key
	} else if strings.HasPrefix(x.Key, vaultRef) {
		return "", errors.New("enter the key itself")
	}
	if at < 0 {
		x.ID = "ep-" + randID(4)
	}
	if plainKey(x.Key) && (at < 0 || x.Key != e.doc.Items[at].Key) {
		ref, err := e.vault.protect(x.ID, x.Key)
		if err != nil {
			return "", err
		}
		x.Key = ref
	}
	before := slices.Clone(e.doc.Items)
	if at < 0 {
		e.doc.Items = append(e.doc.Items, x)
	} else {
		e.doc.Items[at] = x
	}
	if err := e.save(); err != nil {
		e.doc.Items = before
		return "", err
	}
	e.drop(x.ID)
	return x.ID, nil
}

func hostOf(raw string) string {
	p, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return p.Scheme + "://" + p.Host
}

func (e *Endpoints) remove(id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	at := slices.IndexFunc(e.doc.Items, func(o Endpoint) bool { return o.ID == id })
	if at < 0 {
		return errors.New("only servers added here can be removed")
	}
	before := e.doc
	e.doc.Items = slices.Delete(slices.Clone(e.doc.Items), at, at+1)
	if e.doc.Active == id {
		e.doc.Active = ""
	}
	if err := e.save(); err != nil {
		e.doc = before
		return err
	}
	e.drop(id)
	e.vault.drop(id)
	return nil
}

// drop closes a connection so the next use starts with the new settings. It needs the lock.
func (e *Endpoints) drop(id string) {
	if u := e.pool[id]; u != nil {
		u.http.CloseIdleConnections()
		delete(e.pool, id)
	}
}

// use makes an endpoint the active one.
func (e *Endpoints) use(id string) (*Upstream, error) {
	u, err := e.get(id)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if want := u.ep.ID; e.doc.Active != want {
		e.doc.Active = want
		return u, e.save()
	}
	return u, nil
}

// ---- what a connection learns about its server ----

// refuse notes a parameter the server turned down for a model, so it is not sent again.
func (u *Upstream) refuse(model, what string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.refused == nil {
		u.refused = map[string][]string{}
	}
	if !slices.Contains(u.refused[model], what) {
		u.refused[model] = append(u.refused[model], what)
	}
	u.info.Think = u.learned(u.info.Model, u.info.Think)
}

func (u *Upstream) refuses(model, what string) bool {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return slices.Contains(u.refused[model], what)
}

// Notes among the refused parameters that say more than a name.
const (
	effortPrefix = "reasoning_effort="
	capPrefix    = "largest limit for the reasoning="
	looseCap     = "a limit for the reasoning that is not kept"
)

// learned corrects what a server says about a model by what it did when asked. It needs the lock.
func (u *Upstream) learned(model string, t ThinkCaps) ThinkCaps {
	t.Refused = slices.Clone(t.Refused)
	for _, r := range u.refused[model] {
		if l, ok := strings.CutPrefix(r, effortPrefix); ok && !slices.Contains(t.Refused, l) {
			t.Refused = append(t.Refused, l)
		}
		if n, ok := strings.CutPrefix(r, capPrefix); ok {
			t.Most, _ = strconv.Atoi(n)
		}
		if t.Cap != "" && (r == t.Cap || r == looseCap || t.Cap == capQwen && r == "enable_thinking") {
			t.Cap, t.Loose = "", r == looseCap
		}
		if r == "reasoning_effort" { // not one value but the parameter itself
			t.Refused = slices.Clone(effortLevels)
		}
	}
	t.Levels = slices.DeleteFunc(slices.Clone(t.Levels), func(l string) bool { return slices.Contains(t.Refused, l) })
	t.Switch = t.Switch && !slices.Contains(t.Refused, "none")
	return t
}

// corrected is learned for callers without the lock.
func (u *Upstream) corrected(model string, t ThinkCaps) ThinkCaps {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.learned(model, t)
}

// counter is the token estimate for a model, better after its first reply.
func (u *Upstream) counter(model string) counter {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return counter(u.ratio[model])
}

// learn compares the bytes that were sent with the tokens the server counted. Small changes are ignored, because
// every change can move the point where history is cut and cost the prompt cache. With cut it has to move anyway.
func (u *Upstream) learn(model string, bytes, tokens int, cut bool) {
	if tokens < 60 || bytes < 200 {
		return
	}
	r := min(8, max(1.2, float64(bytes)/float64(tokens)))
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ratio == nil {
		u.ratio = map[string]float64{}
	}
	if old := u.ratio[model]; old == 0 || cut || math.Abs(r/old-1) > .08 {
		u.ratio[model] = r
	}
}

const countLimit = 400 << 10 // longer texts are estimated instead of sent to the tokenizer

// awake reports whether a model can be asked something without being loaded or woken for it. A server that has
// just failed to answer is not asked again at once.
func (u *Upstream) awake(model string) bool {
	const fresh = 15 * time.Second
	u.mu.Lock()
	i, old, tried := u.info, time.Since(u.infoAt) > fresh, time.Since(u.asked) < fresh
	if old && !tried {
		u.asked = time.Now()
	}
	u.mu.Unlock()
	if old && !tried {
		var err error
		if i, err = u.Info(); err != nil {
			return false
		}
	} else if old {
		return false
	}
	switch {
	case i.Mode == "single":
		return !i.Asleep
	case model == "" || model == i.Model:
		return i.Model != "" && !i.Asleep
	}
	return find(i.Models, model).Status == "loaded"
}

// woke notes that a request has brought a sleeping model back.
func (u *Upstream) woke(model string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.info.Asleep && (u.info.Mode == "single" || model == u.info.Model) {
		u.info.Asleep, u.infoAt, u.asked = false, time.Time{}, time.Time{} // the next look at the server renews the rest
	}
}

// count asks the server's tokenizer. ok is false when it has none, or when the model would have to be woken.
func (u *Upstream) count(ctx context.Context, model, text string) (n int, ok bool) {
	exact := u.last().Caps.Tokenize && u.awake(model)
	if text == "" {
		return 0, exact
	}
	if !exact || len(text) > countLimit {
		return u.counter(model).of(text), false
	}
	body := map[string]any{"content": text}
	if model != "" {
		body["model"] = model
	}
	var out struct {
		Tokens listLen `json:"tokens"`
	}
	if err := u.JSON(ctx, "POST", "/tokenize", body, &out); err != nil || out.Tokens == 0 {
		return u.counter(model).of(text), false
	}
	return int(out.Tokens), true
}

const countPath = "/v1/chat/completions/input_tokens"

// counts reports whether the server can count a whole request, template and tools included.
func (u *Upstream) counts(kind string) bool { return kind == kindLlama && !u.refuses("", countPath) }

// measure works out what a request leaves of the context. A server that cannot count whole requests may still
// have a tokenizer, but what its template adds stays a guess. Counting loads or wakes the model, as the request
// itself would; without ask the server is left alone.
func (u *Upstream) measure(ctx context.Context, q request, ask bool) Room {
	nctx, media := q.info.budget(), 0
	for _, m := range q.msgs {
		if parts, ok := m["content"].([]map[string]any); ok {
			media += len(parts) - 1 // the first one is the text
		}
	}
	if ask && media == 0 && u.counts(q.info.Kind) {
		in := map[string]any{"model": q.model, "messages": q.msgs}
		if len(q.tools) > 0 {
			in["tools"] = q.tools
		}
		var out struct {
			N int `json:"input_tokens"`
		}
		err := u.JSON(ctx, "POST", countPath, in, &out)
		if err == nil && out.N > 0 {
			u.woke(q.model)
			return roomFor(nctx, out.N, true)
		}
		if c := statusOf(err); c == http.StatusNotFound || c == http.StatusNotImplemented {
			u.refuse("", countPath) // an older build
		}
	}
	text := flat(q.msgs) + schemas(q.tools)
	n := u.counter(q.model).of(text)
	if ask {
		n, _ = u.count(ctx, q.model, text)
	}
	return roomFor(nctx, n+8*len(q.msgs)+media*imageTokens, false)
}

// listLen is the length of a JSON array of numbers. A long chat has a hundred thousand, and nobody needs them.
type listLen int

func (n *listLen) UnmarshalJSON(b []byte) error {
	if bytes.ContainsAny(b, "0123456789") {
		*n = listLen(1 + bytes.Count(b, []byte{','}))
	}
	return nil
}

// rates are the prices of a million tokens: what the user entered for the model, for the server, or what the
// server itself lists. A cached prompt token costs the full price unless someone says otherwise.
func (u *Upstream) rates(model string) (in, out, cached float64) {
	listed := find(u.last().Models, model)
	in, out, cached = cmp.Or(u.ep.RateIn, listed.RateIn), cmp.Or(u.ep.RateOut, listed.RateOut), listed.RateCache
	m := u.ep.Models[model]
	for _, r := range []struct{ to, from *float64 }{{&in, m.RateIn}, {&out, m.RateOut}, {&cached, m.RateCache}} {
		if r.from != nil {
			*r.to = *r.from
		}
	}
	if cached == 0 && m.RateCache == nil {
		cached = in
	}
	return
}

// price is what a reply cost, zero without a rate.
func (u *Upstream) price(model string, s *Stats) float64 {
	in, out, cached := u.rates(model)
	return (float64(s.PromptN)*in + float64(s.CacheN)*cached + float64(s.GenN)*out) / 1e6
}

// ---- getting a model ready ----

const retries = 4

// backoff is the pause before another try: 0.5 s, then twice as long each time.
func backoff(try int) time.Duration { return 500 * time.Millisecond << min(try, 6) }

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-t.C:
		return nil
	}
}

// ready makes sure the wanted model will answer and returns what the server says about it.
func (u *Upstream) ready(ctx context.Context, model string, note func(string)) (ServerInfo, error) {
	info, err := u.Recent()
	for try := 0; err != nil && isDial(err) && try < retries; try++ {
		note("Reconnecting to the server…")
		if e := sleep(ctx, backoff(try)); e != nil {
			return info, e
		}
		info, err = u.Info()
	}
	if err != nil {
		return info, fmt.Errorf("no answer from the server: %w", err)
	}
	if info.Mode == "single" {
		return info, nil
	}
	if model = cmp.Or(model, info.Model, u.routedModel()); model == "" {
		return info, errors.New("this server lists no models")
	}
	if info.Model == model && (info.Kind != kindLlama || find(info.Models, model).inMemory()) {
		return info, nil
	}
	e := find(info.Models, model)
	if e.ID == "" && !remoteKind(info.Kind) {
		return info, fmt.Errorf("%s is not on this server; pick another model", shortModel(model))
	}
	if info.Caps.Load && !e.inMemory() {
		note("Loading " + shortModel(model) + "…")
		if err := u.load(ctx, model); err != nil {
			return info, err
		}
	}
	u.use(model)
	return u.Info()
}

// load brings a model into memory and waits for it.
func (u *Upstream) load(ctx context.Context, model string) error {
	if err := u.SetLoaded(ctx, model, true); err != nil {
		return err
	}
	kind, err := u.Kind(ctx)
	if err != nil || kind != kindLlama { // Ollama answers when the model is in memory
		return err
	}
	for {
		var list modelList
		if err := u.JSON(ctx, "GET", "/models", nil, &list); err != nil {
			return err
		}
		at := slices.IndexFunc(list.Data, func(m modelItem) bool { return m.ID == model })
		if at < 0 || list.Data[at].Status == nil {
			return fmt.Errorf("%s disappeared from the server's list", shortModel(model))
		}
		switch st := list.Data[at].Status; {
		case st.Value == "loaded" || st.Value == "sleeping":
			return nil
		case st.Failed:
			return fmt.Errorf("%s could not be loaded (exit code %d): it may need more memory than is free", shortModel(model), st.Exit)
		case st.Value == "unloaded":
			return fmt.Errorf("%s was unloaded again before it was ready", shortModel(model))
		}
		if err := sleep(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

// ---- routes ----

// EndpointModels is one server's part of the model list.
type EndpointModels struct {
	EndpointView
	Online bool       `json:"online"`
	Error  string     `json:"error,omitempty"`
	Ping   float64    `json:"ping_ms"`
	Info   ServerInfo `json:"info"`
}

// look asks an endpoint for its models and times a light request to it.
func (s *Server) look(ctx context.Context, id string) (EndpointModels, error) {
	var out EndpointModels
	views := s.eps.list()
	at := slices.IndexFunc(views, func(v EndpointView) bool { return v.ID == id })
	if at < 0 {
		return out, errors.New("unknown server")
	}
	out.EndpointView = views[at]
	up, err := s.eps.get(id)
	if err == nil {
		out.Info, err = up.Info()
	}
	if err == nil {
		var took time.Duration
		took, _, err = up.ping(ctx)
		out.Ping = float64(took.Microseconds()) / 1000
	}
	if out.Online = err == nil; err != nil {
		out.Error = redact(err.Error())
	}
	return out, nil
}

func (s *Server) endpointRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/endpoints", api(func(r *http.Request) (any, error) { return s.eps.list(), nil }))
	m.HandleFunc("POST /api/endpoints", api(func(r *http.Request) (any, error) {
		in, err := body[Endpoint](r)
		if err != nil {
			return nil, err
		}
		id, err := s.eps.put(in)
		return map[string]string{"id": id}, err
	}))
	m.HandleFunc("DELETE /api/endpoints/{id}", api(func(r *http.Request) (any, error) {
		err := s.eps.remove(r.PathValue("id"))
		s.Poke()
		return nil, err
	}))
	m.HandleFunc("GET /api/endpoints/{id}/models", api(func(r *http.Request) (any, error) {
		return s.look(r.Context(), r.PathValue("id"))
	}))
	m.HandleFunc("POST /api/endpoints/{id}/use", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Model string }](r)
		if err != nil {
			return nil, err
		}
		up, err := s.eps.use(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if in.Model != "" {
			up.use(in.Model)
		}
		if up == s.eps.local() && s.shell != nil && !s.launch.connected() {
			go s.launch.Connect(s)
		}
		s.Poke()
		return nil, nil
	}))
	m.HandleFunc("POST /api/endpoints/{id}/load", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			Model string
			On    bool
		}](r)
		if err != nil {
			return nil, err
		}
		up, err := s.eps.get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		if in.On {
			up.use(in.Model)
		}
		err = up.SetLoaded(ctx, in.Model, in.On)
		if err == nil && in.On && up == s.eps.local() {
			s.rememberModel(in.Model)
		}
		s.Poke()
		return nil, err
	}))
}
