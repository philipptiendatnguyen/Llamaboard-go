// Ways into the app from outside its window. They are off until the user opens them, need a token of their own and
// reach only the routes listed here: the local API for scripts on this computer, and the remote page for a phone.
// What the user opened is kept in access.json, apart from the settings, so that no backup can open anything.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// apiRoutes is what a script may use: sessions, their tools and approvals, and which model answers. Keys, settings,
// hooks, MCP servers and the plain terminal stay with the window.
var apiRoutes = []string{
	"GET /api/state", "GET /api/events", "GET /api/running", "GET /api/tools", "POST /api/tools/call",
	"GET /api/sessions", "POST /api/sessions", "/api/sessions/{id}", "/api/sessions/{id}/{op}", "POST /api/sessions/{id}/agents/{agent}/{op}",
	"GET /api/search", "POST /api/approve", "POST /api/answer", "POST /api/steer", "GET /api/spill/{id}",
	"GET /api/endpoints", "GET /api/endpoints/{id}/models", "POST /api/endpoints/{id}/use", "POST /api/endpoints/{id}/load", "GET /llm/", "POST /llm/",
	"GET /api/diff", "GET /api/repos", "GET /api/skills", "GET /api/board", "POST /api/board", "GET /api/notes", "GET /api/usage", "GET /api/doctor",
}

// remoteRoutes is what a phone may use besides approvals, which have a switch of their own.
var remoteRoutes = []string{"GET /api/sessions", "GET /api/sessions/{id}", "GET /api/sessions/{id}/agents", "GET /api/running", "GET /api/events",
	"POST /api/steer", "POST /api/sessions/{id}/cancel", "GET /remote.js", "GET /remote.css", "GET /core.js", "GET /md.js", "GET /code.js", "GET /icon.svg"}

// door is a listener with its own token.
type door struct {
	port  string
	token string
	srv   *http.Server
}

type Doors struct {
	mu     sync.Mutex // held while a door opens or closes
	api    *door
	apiErr string
	remote *door
	public string // the address of a tunnel; empty for the local network

	docMu sync.Mutex
	path  string
	doc   accessFile
}

type accessFile struct {
	Schema   int                      `json:"schema"`
	API      bool                     `json:"api"`
	APIPort  int                      `json:"api_port"`
	Remote   int                      `json:"remote_port"`
	Approve  bool                     `json:"approve"` // a phone or a paired chat may answer approvals
	Channels map[string]ChannelConfig `json:"channels"`
	Browser  int                      `json:"browser_port"` // the debug port of the user's browser; 0 is off
}

func (d *Doors) load(home string) error {
	d.path = filepath.Join(home, "access.json")
	err := readDoc(d.path, &d.doc)
	d.doc.APIPort, d.doc.Remote = cmp.Or(d.doc.APIPort, 7778), cmp.Or(d.doc.Remote, 7779)
	return err
}

// clear closes everything after the file was moved aside.
func (d *Doors) clear() {
	d.closeAll()
	d.docMu.Lock()
	defer d.docMu.Unlock()
	d.doc = accessFile{APIPort: 7778, Remote: 7779}
}

func (d *Doors) settings() accessFile {
	d.docMu.Lock()
	defer d.docMu.Unlock()
	return d.doc
}

func (d *Doors) change(f func(*accessFile)) error {
	d.docMu.Lock()
	defer d.docMu.Unlock()
	next := d.doc
	next.Schema, next.Channels = schema, maps.Clone(d.doc.Channels)
	f(&next)
	b, err := json.MarshalIndent(next, "", " ")
	if err == nil {
		err = writeAtomic(d.path, b, 0o600)
	}
	if err == nil {
		d.doc = next
	}
	return err
}

func (d *Doors) approves() bool                    { return d.settings().Approve }
func (d *Doors) channel(kind string) ChannelConfig { return d.settings().Channels[kind] }
func (d *Doors) setChannel(kind string, c ChannelConfig) error {
	return d.change(func(a *accessFile) {
		if a.Channels == nil {
			a.Channels = map[string]ChannelConfig{}
		}
		a.Channels[kind] = c
	})
}

func (d *door) close() {
	if d != nil {
		d.srv.Close()
	}
}

func (s *Server) openDoor(addr, token string, host func(string) bool, h http.Handler) (*door, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	noteSecret(token)
	d := &door{token: token, srv: &http.Server{Handler: guard(h, host, token), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelDebug)}}
	_, d.port, _ = net.SplitHostPort(ln.Addr().String())
	go d.srv.Serve(ln)
	return d, nil
}

// onHost checks the Host header, which keeps web pages from reaching a door through a name of their own.
func onHost(ok func(name string) bool) func(string) bool {
	return func(hostport string) bool {
		if h, _, err := net.SplitHostPort(hostport); err == nil {
			hostport = h
		}
		return ok(hostport)
	}
}

// ---- local API ----

// openAPI opens or closes the API. A new token replaces the old one everywhere.
func (s *Server) openAPI(on bool, port int, renew bool) (err error) {
	d := &s.doors
	d.mu.Lock()
	defer d.mu.Unlock()
	defer func() {
		if d.apiErr = ""; err != nil {
			d.apiErr = redact(err.Error())
		}
	}()
	d.api.close()
	if d.api = nil; !on {
		return nil
	}
	token := ""
	if !renew && s.vault.has("api") {
		if token, err = s.vault.get("api"); err != nil {
			return err
		}
	}
	if token == "" {
		token = randID(20)
		if err = s.vault.put("api", token); err != nil {
			return err
		}
	}
	m, app := http.NewServeMux(), s.routes()
	for _, p := range apiRoutes {
		m.Handle(p, app)
	}
	m.HandleFunc("POST /api/rpc", rpc(m))
	d.api, err = s.openDoor(fmt.Sprintf("127.0.0.1:%d", port), token, onHost(isLoopbackHost), m)
	return err
}

// openSavedAPI opens the API again after a start when the user left it on.
func (s *Server) openSavedAPI() {
	if a := s.doors.settings(); a.API {
		if err := s.openAPI(true, a.APIPort, false); err != nil {
			logger.Warn("the local API is not available", "error", err)
		}
	}
}

// rpcMethods are the names of routes in the JSON-RPC interface. Parameters fill the {parts} of the path first; the
// others become the query of a GET, or the body.
var rpcMethods = map[string]string{
	"state": "GET /api/state", "running": "GET /api/running", "search": "GET /api/search",
	"sessions.list": "GET /api/sessions", "sessions.create": "POST /api/sessions", "sessions.get": "GET /api/sessions/{id}", "sessions.update": "PATCH /api/sessions/{id}",
	"sessions.archive": "DELETE /api/sessions/{id}", "sessions.send": "POST /api/sessions/{id}/send", "sessions.cancel": "POST /api/sessions/{id}/cancel",
	"sessions.fork": "POST /api/sessions/{id}/fork", "sessions.compact": "POST /api/sessions/{id}/compact", "sessions.context": "GET /api/sessions/{id}/context",
	"sessions.checkpoints": "GET /api/sessions/{id}/checkpoints", "sessions.rewind": "POST /api/sessions/{id}/rewind", "steer": "POST /api/steer",
	"agents.list": "GET /api/sessions/{id}/agents", "agents.do": "POST /api/sessions/{id}/agents/{agent}/{op}",
	"tools.list": "GET /api/tools", "tools.call": "POST /api/tools/call", "approve": "POST /api/approve", "answer": "POST /api/answer",
	"endpoints.list": "GET /api/endpoints", "endpoints.models": "GET /api/endpoints/{id}/models", "endpoints.use": "POST /api/endpoints/{id}/use",
	"board.list": "GET /api/board", "board.do": "POST /api/board", "diff": "GET /api/diff", "skills.list": "GET /api/skills", "usage": "GET /api/usage",
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcReply struct {
	V      string          `json:"jsonrpc"`
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

var pathPart = regexp.MustCompile(`\{(\w+)\}`)

// kept is a response that stays in memory.
type kept struct {
	bytes.Buffer
	head http.Header
	code int
}

func (k *kept) Header() http.Header  { return k.head }
func (k *kept) WriteHeader(code int) { k.code = cmp.Or(k.code, code) }

// rpc serves JSON-RPC 2.0, single or in batches, by calling the routes of a mux.
func rpc(m *http.ServeMux) http.HandlerFunc {
	one := func(r *http.Request, raw json.RawMessage) *rpcReply {
		var in struct {
			Jsonrpc, Method string
			ID              json.RawMessage
			Params          map[string]json.RawMessage
		}
		out := &rpcReply{V: "2.0", ID: json.RawMessage("null")}
		bad := func(code int, text string) *rpcReply { out.Error = &rpcError{code, redact(text)}; return out }
		if err := json.Unmarshal(raw, &in); err != nil || in.Jsonrpc != "2.0" || in.Method == "" {
			return bad(-32600, `send {"jsonrpc":"2.0","id":1,"method":"...","params":{...}}`)
		}
		if in.ID != nil {
			out.ID = in.ID
		}
		route, ok := rpcMethods[in.Method]
		if !ok {
			return bad(-32601, "unknown method "+clip(in.Method, 60))
		}
		verb, path, _ := strings.Cut(route, " ")
		missing := ""
		path = pathPart.ReplaceAllStringFunc(path, func(p string) string {
			name := p[1 : len(p)-1]
			var v string
			if json.Unmarshal(in.Params[name], &v) != nil || v == "" {
				missing = name
			}
			delete(in.Params, name)
			return url.PathEscape(v)
		})
		if missing != "" {
			return bad(-32602, "the parameter "+missing+" is missing")
		}
		var body []byte
		if verb == "GET" {
			q := url.Values{}
			for k, v := range in.Params {
				var text string
				if json.Unmarshal(v, &text) != nil {
					text = string(v)
				}
				q.Set(k, text)
			}
			path += "?" + q.Encode()
		} else if in.Params != nil {
			body, _ = json.Marshal(in.Params)
		}
		q, err := http.NewRequestWithContext(r.Context(), verb, path, bytes.NewReader(body))
		if err != nil {
			return bad(-32602, err.Error())
		}
		w := &kept{head: http.Header{}}
		m.ServeHTTP(w, q)
		if cmp.Or(w.code, 200) != 200 {
			var e struct{ Error string }
			json.Unmarshal(w.Bytes(), &e)
			return bad(-32000, cmp.Or(e.Error, http.StatusText(w.code)))
		}
		out.Result = bytes.TrimSpace(w.Bytes())
		if in.ID == nil { // a notification gets no answer
			return nil
		}
		return out
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			writeJSON(w, rpcReply{V: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "this is not JSON"}})
			return
		}
		var batch []json.RawMessage
		if json.Unmarshal(raw, &batch) != nil {
			if out := one(r, raw); out != nil {
				writeJSON(w, out)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		out := []*rpcReply{}
		for _, x := range batch[:min(len(batch), 100)] {
			if a := one(r, x); a != nil {
				out = append(out, a)
			}
		}
		if len(batch) == 0 || len(batch) > 100 {
			out = append(out, &rpcReply{V: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "a batch holds 1 to 100 calls"}})
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, out)
	}
}

// Tool runs one tool in a session for a script, through the same gate, hooks and checkpoints as a call of the model.
func (rt *Runtime) Tool(ctx context.Context, sid, name string, args json.RawMessage) (out *Msg, err error) {
	s, err := rt.worker(sid)
	if err != nil {
		return nil, err
	}
	ended := make(chan error, 1)
	err = rt.start(sid, func(err error) { ended <- err }, func(ctx context.Context) error {
		r := rt.newRun(s, SendReq{Agent: true})
		for _, m := range s.path(s.Head) { // what it changes belongs to the last message
			if m.Role == "user" && !m.Auto {
				r.turn = m.ID
			}
		}
		c := ToolCall{ID: "api-" + randID(4), Type: "function"}
		c.Function.Name, c.Function.Arguments = name, cmp.Or(string(args), "{}")
		out = r.call(ctx, s, c)
		out.Name, out.CallID = c.Function.Name, c.ID
		return nil
	})
	if err != nil {
		return nil, err
	}
	select {
	case err = <-ended:
	case <-ctx.Done():
		rt.Cancel(sid)
		<-ended
		err = ctx.Err()
	}
	return out, err
}

// ---- remote control ----

// openRemote opens or closes the page for a phone. The token is new every time, so closing it ends every pairing.
// With a tunnel the door stays on this computer and only answers to the tunnel's address.
func (s *Server) openRemote(on bool, port int, public string) error {
	d := &s.doors
	d.mu.Lock()
	defer d.mu.Unlock()
	d.remote.close()
	if d.remote, d.public = nil, ""; !on {
		return nil
	}
	addr, host := fmt.Sprintf(":%d", port), func(name string) bool {
		self, _ := os.Hostname()
		return isLoopbackHost(name) || slices.Contains(lanIPs(), name) || self != "" && strings.EqualFold(name, self)
	}
	if public = strings.TrimRight(strings.TrimSpace(public), "/"); public != "" {
		u, err := url.Parse(public)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Path != "" {
			return errors.New("give the tunnel's address as https://name")
		}
		addr, host = "127.0.0.1"+addr, func(name string) bool { return isLoopbackHost(name) || strings.EqualFold(name, u.Hostname()) }
	}
	m, app := http.NewServeMux(), s.routes()
	for _, p := range remoteRoutes {
		m.Handle(p, app)
	}
	web, _ := fs.Sub(webFS, "web")
	m.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, web, "remote.html") })
	m.HandleFunc("GET /api/remote", api(func(r *http.Request) (any, error) {
		return map[string]any{"approve": d.approves(), "project": s.project()}, nil
	}))
	m.HandleFunc("POST /api/approve", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			ID    string
			Allow bool // a phone cannot allow something for good
		}](r)
		if err == nil && !d.approves() {
			err = errors.New("approving from the phone is switched off in the app")
		}
		if err != nil {
			return nil, err
		}
		return nil, s.agents.Reply(in.ID, Reply{Allow: in.Allow})
	}))
	m.HandleFunc("POST /api/answer", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ ID, Text string }](r)
		if err != nil {
			return nil, err
		}
		return nil, s.agents.Reply(in.ID, Reply{Text: in.Text}) // without Allow, so it cannot stand in for an approval
	}))
	var err error
	if d.remote, err = s.openDoor(addr, randID(16), onHost(host), m); err == nil {
		d.public = public
	}
	return err
}

// access describes both doors for the settings page of the window.
func (s *Server) access() map[string]any {
	d := &s.doors
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.settings()
	local := map[string]any{"on": d.api != nil, "error": d.apiErr, "port": a.APIPort}
	if d.api != nil {
		local["url"], local["token"] = "http://127.0.0.1:"+d.api.port, d.api.token
	}
	remote := map[string]any{"on": d.remote != nil, "public": d.public, "port": a.Remote}
	if d.remote != nil {
		urls := []string{}
		if d.public != "" {
			urls = append(urls, d.public+"/#token="+d.remote.token)
		} else {
			for _, ip := range lanIPs() {
				urls = append(urls, "http://"+net.JoinHostPort(ip, d.remote.port)+"/#token="+d.remote.token)
			}
		}
		if remote["urls"] = urls; len(urls) > 0 {
			if q, err := qrSVG(urls[0]); err == nil {
				remote["qr"] = q
			}
		}
	}
	return map[string]any{"api": local, "remote": remote, "approve": a.Approve, "browser": a.Browser}
}

func (d *Doors) closeAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.api.close()
	d.remote.close()
	d.api, d.remote = nil, nil
}

func (s *Server) doorRoutes(m *http.ServeMux) {
	port := func(n, def int) (int, error) {
		if n != 0 && (n < 1024 || n > 65535) {
			return 0, errors.New("the port must be between 1024 and 65535")
		}
		return cmp.Or(n, def), nil
	}
	m.HandleFunc("GET /api/access", api(func(r *http.Request) (any, error) { return s.access(), nil }))
	m.HandleFunc("POST /api/access/api", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			On, Renew bool
			Port      int
		}](r)
		if err != nil {
			return nil, err
		}
		n, err := port(in.Port, s.doors.settings().APIPort)
		if err != nil {
			return nil, err
		}
		if err := s.openAPI(in.On, n, in.Renew); err != nil {
			return nil, err
		}
		if err := s.doors.change(func(a *accessFile) { a.API, a.APIPort = in.On, n }); err != nil {
			return nil, err
		}
		return s.access(), nil
	}))
	m.HandleFunc("POST /api/access/remote", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			On     bool
			Port   int
			Public string
		}](r)
		if err != nil {
			return nil, err
		}
		n, err := port(in.Port, s.doors.settings().Remote)
		if err != nil {
			return nil, err
		}
		if err := s.openRemote(in.On, n, in.Public); err != nil {
			return nil, err
		}
		if err := s.doors.change(func(a *accessFile) { a.Remote = n }); err != nil {
			return nil, err
		}
		return s.access(), nil
	}))
	m.HandleFunc("POST /api/access/approve", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ On bool }](r)
		if err != nil {
			return nil, err
		}
		if err := s.doors.change(func(a *accessFile) { a.Approve = in.On }); err != nil {
			return nil, err
		}
		return s.access(), nil
	}))
	m.HandleFunc("POST /api/access/browser", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Port int }](r)
		if err != nil {
			return nil, err
		}
		n, err := port(in.Port, 0)
		if err != nil {
			return nil, err
		}
		s.browser.close()
		if err := s.doors.change(func(a *accessFile) { a.Browser = n }); err != nil {
			return nil, err
		}
		if n == 0 {
			return map[string]any{"port": 0}, nil
		}
		tabs, err := s.browser.tabs(r.Context(), n)
		return map[string]any{"port": n, "tabs": len(tabs)}, err
	}))
	m.HandleFunc("POST /api/steer", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ S, Text string }](r)
		if err != nil {
			return nil, err
		}
		return nil, s.agents.steer(in.S, note{"", in.Text}, false)
	}))
	m.HandleFunc("GET /api/tools", api(func(r *http.Request) (any, error) {
		sess := &Session{Meta: Meta{Root: s.project(), Mode: s.cfg.Mode}}
		if id := r.URL.Query().Get("s"); id != "" {
			var err error
			if sess, err = s.store().Load(id); err != nil {
				return nil, err
			}
		}
		return s.agents.newRun(sess, SendReq{Agent: true}).offer(sess), nil
	}))
	m.HandleFunc("POST /api/tools/call", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			S, Name string
			Args    json.RawMessage
		}](r)
		if err != nil {
			return nil, err
		}
		return s.agents.Tool(r.Context(), in.S, in.Name, in.Args)
	}))
}
