// Servers that bring tools, files and prompts of their own, over the Model Context Protocol.
package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPConfig says how to reach one server. Secrets among the values are references to the key vault.
type MCPConfig struct {
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Type    string            `json:"type,omitempty"`  // sse for the older transport over HTTP
	Off     bool              `json:"off,omitempty"`   // set up, but not in use
	Rules   map[string]string `json:"rules,omitempty"` // by tool: allow, ask or off
}

const (
	mcpWaiting = "connecting"
	mcpReady   = "ready"
	mcpFailed  = "failed"
	mcpOff     = "off"
)

// mcpServer is one server with what it offers at the moment.
type mcpServer struct {
	name      string
	cfg       MCPConfig
	fixed     bool // from settings.json
	state     string
	err       string
	ms        int64 // how long the last answer took
	session   *mcp.ClientSession
	stop      context.CancelFunc
	log       ring // what a local server prints as errors
	tools     []mcpTool
	resources []*mcp.Resource
	prompts   []*mcp.Prompt
}

type mcpTool struct {
	raw  string // the server's own name for it
	def  ToolDef
	look bool // the server says that it changes nothing
}

type MCP struct {
	srv  *Server
	mu   sync.RWMutex
	path string
	doc  struct {
		Schema  int                  `json:"schema"`
		Servers map[string]MCPConfig `json:"servers"`
	}
	live map[string]*mcpServer
}

func newMCP(s *Server) (*MCP, error) {
	m := &MCP{srv: s, path: filepath.Join(s.home, "mcp.json"), live: map[string]*mcpServer{}}
	err := readDoc(m.path, &m.doc)
	if m.doc.Servers == nil {
		m.doc.Servers = map[string]MCPConfig{}
	}
	return m, err
}

// configs joins the servers from settings.json with those added in the app. It needs the lock.
func (m *MCP) configs() map[string]MCPConfig {
	out := maps.Clone(m.doc.Servers)
	for name, c := range m.srv.cfg.MCP {
		own := m.doc.Servers[name] // only the switches can be changed in the app
		if c.Off = c.Off || own.Off; own.Rules != nil {
			c.Rules = own.Rules
		}
		out[name] = c
	}
	return out
}

// Start connects to every server in the background.
func (m *MCP) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, c := range m.configs() {
		m.open(name, c)
	}
}

// open replaces the connection to a server. It needs the lock.
func (m *MCP) open(name string, c MCPConfig) {
	if old := m.live[name]; old != nil {
		old.close()
	}
	ctx, stop := context.WithCancel(context.Background())
	_, fixed := m.srv.cfg.MCP[name]
	x := &mcpServer{name: name, cfg: c, fixed: fixed, state: mcpWaiting, stop: stop}
	m.live[name] = x
	if c.Off {
		x.state = mcpOff
		return
	}
	go m.keep(ctx, x)
}

func (x *mcpServer) close() {
	x.stop()
	if x.session != nil {
		go x.session.Close() // a local server gets a moment to end by itself
	}
}

// Close ends every connection, and the local servers with it.
func (m *MCP) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all sync.WaitGroup
	for _, x := range m.live {
		if x.stop(); x.session != nil {
			all.Go(func() { x.session.Close() })
		}
	}
	all.Wait()
	clear(m.live)
}

// settled waits until no server is still connecting.
func (m *MCP) settled(ctx context.Context) {
	for ctx.Err() == nil {
		m.mu.RLock()
		busy := false
		for _, x := range m.live {
			busy = busy || x.state == mcpWaiting
		}
		m.mu.RUnlock()
		if !busy {
			return
		}
		sleep(ctx, 50*time.Millisecond)
	}
}

func (m *MCP) set(x *mcpServer, f func()) {
	m.mu.Lock()
	f()
	m.mu.Unlock()
	m.srv.bus.Emit("", "mcp", map[string]string{"name": x.name})
}

// keep holds a connection. One that breaks is opened again; one that never worked waits for the user.
func (m *MCP) keep(ctx context.Context, x *mcpServer) {
	for tries := 0; tries < 6; tries++ {
		if tries > 0 && sleep(ctx, min(time.Minute, time.Second<<tries)) != nil {
			return
		}
		began := time.Now()
		cs, err := m.connect(ctx, x)
		if ctx.Err() != nil {
			if cs != nil {
				cs.Close()
			}
			return
		}
		if err != nil {
			why := err.Error()
			if out := strings.TrimSpace(plain(x.log.String())); out != "" {
				why += "\n" + clip(out, 1500)
			}
			m.set(x, func() { x.state, x.err = mcpFailed, redact(why) })
			if tries == 0 {
				return
			}
			continue
		}
		m.set(x, func() {
			x.session, x.state, x.err, x.ms = cs, mcpReady, "", time.Since(began).Milliseconds()
		})
		m.list(ctx, x, cs)
		up := time.Now()
		err = cs.Wait()
		if ctx.Err() != nil {
			return
		}
		if time.Since(up) > 5*time.Minute {
			tries = 0
		}
		m.set(x, func() {
			x.session, x.state, x.err = nil, mcpFailed, "the connection was closed"
			if err != nil {
				x.err += ": " + redact(err.Error())
			}
		})
	}
}

func (m *MCP) connect(ctx context.Context, x *mcpServer) (*mcp.ClientSession, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second) // npx downloads the server the first time
	defer cancel()
	env, headers := map[string]string{}, map[string]string{}
	for _, part := range []struct{ from, to map[string]string }{{x.cfg.Env, env}, {x.cfg.Headers, headers}} {
		for k, ref := range part.from {
			v, err := m.srv.vault.reveal(mcpKey(x.name, k), ref)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			part.to[k] = v
		}
	}
	again := func(what string) func() {
		return func() {
			go func() {
				m.mu.RLock()
				cs := x.session
				m.mu.RUnlock()
				if cs != nil {
					logger.Info("an MCP server changed what it offers", "server", x.name, "what", what)
					m.list(context.Background(), x, cs)
				}
			}()
		}
	}
	tools, prompts, resources := again("tools"), again("prompts"), again("resources")
	client := mcp.NewClient(&mcp.Implementation{Name: "llamaboard-go", Version: Version}, &mcp.ClientOptions{
		Capabilities:               &mcp.ClientCapabilities{}, // it offers the servers nothing in return
		ToolListChangedHandler:     func(context.Context, *mcp.ToolListChangedRequest) { tools() },
		PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) { prompts() },
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) { resources() },
	})
	if x.cfg.URL == "" {
		cmd := exec.Command(x.cfg.Command, x.cfg.Args...)
		hideWindow(cmd)
		cmd.Env = cleanEnv(m.srv.cfg)
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		cmd.Stderr = &x.log
		return client.Connect(ctx, overhear{&mcp.CommandTransport{Command: cmd, TerminateDuration: 2 * time.Second},
			func(p json.RawMessage) { go m.srv.channels.bridged(x.name, p) }}, nil)
	}
	u, err := url.Parse(x.cfg.URL)
	if err != nil {
		return nil, errors.New("the address is not a URL")
	}
	web := &http.Client{Transport: headed{u.Scheme + u.Host, headers}}
	if x.cfg.Type != "sse" {
		cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: x.cfg.URL, HTTPClient: web}, nil)
		if err == nil || x.cfg.Type == "http" || ctx.Err() != nil || !strings.HasSuffix(strings.TrimRight(x.cfg.URL, "/"), "/sse") {
			return cs, err
		}
	}
	return client.Connect(ctx, &mcp.SSEClientTransport{Endpoint: x.cfg.URL, HTTPClient: web}, nil)
}

// headed adds the user's headers, but only for the server they are meant for and not where it redirects to.
type headed struct {
	origin string
	add    map[string]string
}

func (h headed) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme+r.URL.Host == h.origin {
		r = r.Clone(r.Context())
		for k, v := range h.add {
			r.Header.Set(k, v)
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// maxListed keeps a server from filling the memory with an endless list.
const maxListed = 1000

func collect[T any](seq iter.Seq2[T, error]) (out []T, err error) {
	for v, err := range seq {
		if err != nil {
			return out, err
		}
		if out = append(out, v); len(out) >= maxListed {
			break
		}
	}
	return out, nil
}

// list asks a server what it offers.
func (m *MCP) list(ctx context.Context, x *mcpServer, cs *mcp.ClientSession) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var tools []mcpTool
	var resources []*mcp.Resource
	var prompts []*mcp.Prompt
	var err error
	if caps := cs.InitializeResult().Capabilities; caps != nil {
		if caps.Tools != nil {
			var list []*mcp.Tool
			list, err = collect(cs.Tools(ctx, nil))
			for _, t := range list {
				tools = append(tools, newTool(x.name, t))
			}
		}
		if caps.Resources != nil {
			resources, _ = collect(cs.Resources(ctx, nil))
		}
		if caps.Prompts != nil {
			prompts, _ = collect(cs.Prompts(ctx, nil))
		}
	}
	if len(resources) > 0 && !slices.ContainsFunc(tools, func(t mcpTool) bool { return t.raw == readResource }) {
		uris := []string{}
		for _, r := range resources {
			uris = append(uris, r.URI)
		}
		tools = append(tools, mcpTool{raw: "", look: true, def: def(toolID(x.name, readResource), "Read a resource: "+clip(strings.Join(uris, " "), 300), "uri:string")})
	}
	slices.SortFunc(tools, func(a, b mcpTool) int { return cmp.Compare(a.def.Function.Name, b.def.Function.Name) }) // for the server's prompt cache
	m.set(x, func() {
		if err != nil {
			x.err = redact("the list of tools did not arrive: " + err.Error())
		}
		x.tools, x.resources, x.prompts = tools, resources, prompts
	})
}

const (
	mcpPrefix    = "mcp__"
	readResource = "read_resource"
)

var notInName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// toolID names a tool for the model. Servers of models take up to 64 characters.
func toolID(server, tool string) string {
	id := mcpPrefix + notInName.ReplaceAllString(server, "_") + "__" + notInName.ReplaceAllString(tool, "_")
	if len(id) > 64 {
		id = id[:55] + "_" + sha([]byte(id))[:8]
	}
	return id
}

func newTool(server string, t *mcp.Tool) mcpTool {
	d := ToolDef{Type: "function"}
	d.Function.Name, d.Function.Description = toolID(server, t.Name), clip(t.Description, 1000)
	d.Function.Parameters, _ = json.Marshal(t.InputSchema)
	if t.InputSchema == nil {
		d.Function.Parameters = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return mcpTool{raw: t.Name, def: d, look: t.Annotations != nil && t.Annotations.ReadOnlyHint}
}

// Tools are those of all connected servers that the user has not switched off.
func (m *MCP) Tools() (out []ToolDef) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, name := range slices.Sorted(maps.Keys(m.live)) {
		x := m.live[name]
		for _, t := range x.tools {
			if x.state == mcpReady && x.cfg.Rules[t.name()] != "off" {
				out = append(out, t.def)
			}
		}
	}
	return
}

func (t mcpTool) name() string { return cmp.Or(t.raw, readResource) }

// find returns the server and the tool behind a name the model used.
func (m *MCP) find(id string) (x *mcpServer, t mcpTool, cs *mcp.ClientSession) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, x := range m.live {
		for _, t := range x.tools {
			if t.def.Function.Name == id {
				return x, t, x.session
			}
		}
	}
	return nil, t, nil
}

// rule is what the user decided about a tool, and whether its server says that it only reads.
func (m *MCP) rule(id string) (rule string, look bool) {
	x, t, _ := m.find(id)
	if x == nil {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return x.cfg.Rules[t.name()], t.look
}

func (m *MCP) Call(ctx context.Context, id string, args json.RawMessage) (string, []Attachment, error) {
	x, t, cs := m.find(id)
	if cs == nil {
		return "", nil, fmt.Errorf("the server of %s is not connected", id)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	began := time.Now()
	defer func() {
		m.mu.Lock()
		x.ms = time.Since(began).Milliseconds()
		m.mu.Unlock()
	}()
	if t.raw == "" {
		var in struct{ URI string }
		if err := json.Unmarshal(args, &in); err != nil {
			return "", nil, err
		}
		return readMCP(ctx, cs, in.URI)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: t.raw, Arguments: args})
	if err != nil {
		return "", nil, err
	}
	text, files := told(res.Content)
	if text == "" && res.StructuredContent != nil {
		text = string(jsonOf(res.StructuredContent))
	}
	if res.IsError {
		err = errors.New("the tool reported an error")
	}
	return text, files, err
}

func readMCP(ctx context.Context, cs *mcp.ClientSession, uri string) (string, []Attachment, error) {
	res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return "", nil, err
	}
	list := []mcp.Content{}
	for _, c := range res.Contents {
		list = append(list, &mcp.EmbeddedResource{Resource: c})
	}
	text, files := told(list)
	return text, files, nil
}

// told turns the parts of an answer into text and pictures.
func told(parts []mcp.Content) (string, []Attachment) {
	var text []string
	var files []Attachment
	picture := func(mime string, data []byte) {
		if a, ok := decodeImage(mime, base64.StdEncoding.EncodeToString(data)); ok {
			files, text = append(files, a), append(text, "[image shown to user]")
		} else {
			text = append(text, fmt.Sprintf("[%s, %d bytes]", cmp.Or(mime, "binary data"), len(data)))
		}
	}
	for _, p := range parts {
		switch p := p.(type) {
		case *mcp.TextContent:
			text = append(text, p.Text)
		case *mcp.ImageContent:
			picture(p.MIMEType, p.Data)
		case *mcp.AudioContent:
			text = append(text, fmt.Sprintf("[%s, %d bytes]", p.MIMEType, len(p.Data)))
		case *mcp.ResourceLink:
			text = append(text, "[resource "+p.URI+"] "+p.Name)
		case *mcp.EmbeddedResource:
			if p.Resource == nil {
				continue
			}
			if p.Resource.Text != "" || len(p.Resource.Blob) == 0 {
				text = append(text, p.Resource.Text)
			} else {
				picture(p.Resource.MIMEType, p.Resource.Blob)
			}
		}
	}
	return strings.Join(text, "\n"), files
}

// prompt fetches a prompt of a server. A single text fills the prompt's arguments in their order.
func (m *MCP) prompt(ctx context.Context, server, name string, args map[string]string, rest string) (string, error) {
	m.mu.RLock()
	var cs *mcp.ClientSession
	var known *mcp.Prompt
	if x := m.live[server]; x != nil && x.session != nil {
		cs = x.session
		for _, p := range x.prompts {
			if p.Name == name {
				known = p
			}
		}
	}
	m.mu.RUnlock()
	if known == nil {
		return "", fmt.Errorf("the server %s offers no prompt %q at the moment", server, name)
	}
	if args == nil {
		args = map[string]string{}
	}
	words := strings.Fields(rest)
	for i, a := range known.Arguments {
		if _, given := args[a.Name]; given || len(words) == 0 {
			continue
		}
		if i == len(known.Arguments)-1 {
			args[a.Name], words = strings.Join(words, " "), nil
		} else {
			args[a.Name], words = words[0], words[1:]
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: args})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, msg := range res.Messages {
		text, _ := told([]mcp.Content{msg.Content})
		b.WriteString(text + "\n")
	}
	return strings.TrimSpace(b.String()), nil
}

// ---- setting servers up ----

func mcpKey(server, field string) string { return "mcp/" + server + "/" + field }

var mcpName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

// check looks at what the user entered and moves secrets into the vault.
func (m *MCP) check(name string, c *MCPConfig, old MCPConfig) error {
	c.Command, c.URL = strings.TrimSpace(c.Command), strings.TrimSpace(c.URL)
	switch {
	case !mcpName.MatchString(name) || strings.Contains(name, "__"):
		return errors.New("a name needs 1 to 40 letters, digits, dots, spaces or dashes")
	case (c.Command == "") == (c.URL == ""):
		return errors.New("give either a command or an address")
	case !slices.Contains([]string{"", "stdio", "http", "sse"}, c.Type):
		return errors.New("type must be stdio, http or sse")
	case slices.ContainsFunc(append([]string{c.Command, c.URL}, c.Args...), func(s string) bool { return redact(s) != s }):
		return errors.New("this holds what looks like a key; put it under environment or headers, where it goes into the key store")
	}
	if c.URL != "" {
		u, err := url.Parse(c.URL)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil {
			return errors.New("the address must be an http(s) URL without a password")
		}
		if u.Scheme == "http" && len(c.Headers) > 0 && !isLocalHost(u.Hostname()) {
			return errors.New("headers would cross the network unencrypted; use https")
		}
	}
	for _, r := range c.Rules {
		if r != "allow" && r != "ask" && r != "off" {
			return errors.New("a rule must be allow, ask or off")
		}
	}
	for i, part := range []struct{ now, was map[string]string }{{c.Env, old.Env}, {c.Headers, old.Headers}} {
		for k, v := range part.now {
			if was := part.was[k]; was != "" && v == maskKey(was) {
				part.now[k] = was
				continue
			}
			if i == 0 && !secretName.MatchString(k) && redact(v) == v && !dollarRef.MatchString(v) {
				continue // an ordinary setting
			}
			ref, err := m.srv.vault.protect(mcpKey(name, k), v)
			if err != nil {
				return err
			}
			part.now[k] = ref
		}
		for k, was := range part.was {
			if _, still := part.now[k]; !still && strings.HasPrefix(was, vaultRef) {
				m.srv.vault.drop(mcpKey(name, k))
			}
		}
	}
	return nil
}

func (m *MCP) save() error { // needs the lock
	m.doc.Schema = schema
	b, err := json.MarshalIndent(m.doc, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(m.path, b, 0o600)
}

// change edits the settings of a server and connects again where that matters.
func (m *MCP) change(name string, reopen bool, f func(c *MCPConfig) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, there := m.configs()[name]
	if !there {
		return errors.New("no such server")
	}
	if err := f(&now); err != nil {
		return err
	}
	keep := now
	if _, fixed := m.srv.cfg.MCP[name]; fixed {
		keep = MCPConfig{Off: now.Off, Rules: now.Rules}
	}
	was, had := m.doc.Servers[name]
	m.doc.Servers[name] = keep
	if err := m.save(); err != nil {
		if delete(m.doc.Servers, name); had {
			m.doc.Servers[name] = was
		}
		return err
	}
	if x := m.live[name]; x != nil && !reopen {
		x.cfg = now
	} else {
		m.open(name, now)
	}
	return nil
}

func (m *MCP) put(name string, c MCPConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, fixed := m.srv.cfg.MCP[name]; fixed {
		return errors.New("this server is set up in settings.json; change it there")
	}
	if err := m.check(name, &c, m.doc.Servers[name]); err != nil {
		return err
	}
	m.doc.Servers[name] = c
	if err := m.save(); err != nil {
		return err
	}
	m.open(name, c)
	return nil
}

func (m *MCP) remove(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, fixed := m.srv.cfg.MCP[name]; fixed {
		return errors.New("this server is set up in settings.json; remove it there")
	}
	c, ok := m.doc.Servers[name]
	if !ok {
		return errors.New("no such server")
	}
	delete(m.doc.Servers, name)
	if err := m.save(); err != nil {
		m.doc.Servers[name] = c
		return err
	}
	for _, part := range []map[string]string{c.Env, c.Headers} {
		for k, ref := range part {
			if strings.HasPrefix(ref, vaultRef) {
				m.srv.vault.drop(mcpKey(name, k))
			}
		}
	}
	if x := m.live[name]; x != nil {
		x.close()
		delete(m.live, name)
	}
	return nil
}

// Status is what the page shows about each server. Keys are masked.
func (m *MCP) Status() []map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(m.live)) {
		x := m.live[name]
		tools, resources, prompts := []map[string]any{}, []map[string]string{}, []map[string]any{}
		for _, t := range x.tools {
			tools = append(tools, map[string]any{"name": t.name(), "id": t.def.Function.Name, "description": clip(t.def.Function.Description, 300), "look": t.look,
				"rule": x.cfg.Rules[t.name()]})
		}
		for _, r := range x.resources {
			resources = append(resources, map[string]string{"uri": r.URI, "name": cmp.Or(r.Title, r.Name)})
		}
		for _, p := range x.prompts {
			args := []map[string]any{}
			for _, a := range p.Arguments {
				args = append(args, map[string]any{"name": a.Name, "description": a.Description, "required": a.Required})
			}
			prompts = append(prompts, map[string]any{"name": p.Name, "description": p.Description, "args": args})
		}
		shown := x.cfg
		shown.Env, shown.Headers = masked(shown.Env), masked(shown.Headers)
		out = append(out, map[string]any{"name": name, "state": x.state, "error": x.err, "ms": x.ms, "fixed": x.fixed, "config": shown,
			"target": redact(cmp.Or(x.cfg.URL, strings.Join(append([]string{x.cfg.Command}, x.cfg.Args...), " "))), "tools": tools, "resources": resources, "prompts": prompts})
	}
	return out
}

func masked(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		if secretName.MatchString(k) || strings.HasPrefix(v, vaultRef) || redact(v) != v {
			v = maskKey(v)
		}
		out[k] = v
	}
	return out
}

func (s *Server) mcpRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/mcp", api(func(r *http.Request) (any, error) { return s.mcp.Status(), nil }))
	m.HandleFunc("PUT /api/mcp/{name}", api(func(r *http.Request) (any, error) {
		in, err := body[MCPConfig](r)
		if err != nil {
			return nil, err
		}
		return nil, s.mcp.put(r.PathValue("name"), in)
	}))
	m.HandleFunc("DELETE /api/mcp/{name}", api(func(r *http.Request) (any, error) { return nil, s.mcp.remove(r.PathValue("name")) }))
	m.HandleFunc("POST /api/mcp/{name}/{op}", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			Tool, Rule, URI, Prompt string
			Args                    map[string]string
		}](r)
		if err != nil {
			return nil, err
		}
		name := r.PathValue("name")
		switch r.PathValue("op") {
		case "reconnect":
			return nil, s.mcp.change(name, true, func(c *MCPConfig) error { c.Off = false; return nil })
		case "off":
			return nil, s.mcp.change(name, true, func(c *MCPConfig) error { c.Off = true; return nil })
		case "rule":
			if !slices.Contains([]string{"", "allow", "ask", "off"}, in.Rule) {
				return nil, errors.New("a rule must be allow, ask or off, or empty")
			}
			return nil, s.mcp.change(name, false, func(c *MCPConfig) error {
				if c.Rules = maps.Clone(c.Rules); c.Rules == nil {
					c.Rules = map[string]string{}
				}
				if c.Rules[in.Tool] = in.Rule; in.Rule == "" {
					delete(c.Rules, in.Tool)
				}
				return nil
			})
		case "prompt":
			text, err := s.mcp.prompt(r.Context(), name, in.Prompt, in.Args, "")
			return map[string]string{"text": text}, err
		case "read":
			s.mcp.mu.RLock()
			var cs *mcp.ClientSession
			if x := s.mcp.live[name]; x != nil {
				cs = x.session
			}
			s.mcp.mu.RUnlock()
			if cs == nil {
				return nil, errors.New("this server is not connected")
			}
			ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
			defer cancel()
			text, _, err := readMCP(ctx, cs, in.URI)
			return map[string]string{"text": redact(text)}, err
		}
		return nil, errors.New("unknown operation")
	}))
}
