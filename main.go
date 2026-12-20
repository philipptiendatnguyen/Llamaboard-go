// Command etude is a local LLM workbench and agentic coding studio for llama-server.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

type Server struct {
	cfg     *Config
	home    string // ~/.obsidian-cc
	project string
	token   string
	lan     bool
	port    string
	up      *Upstream
	bus     *Bus
	store   *Store
	agents  *Runtime
	mcp     *MCP
	launch  *Launcher
	shell   Shell         // nil in --headless mode
	quit    chan struct{} // ends the telemetry loop when the project changes
}

// Shell is what the native window provides to the HTTP handlers.
type Shell interface {
	Pick(kind string) (string, error)
	Save(name string, data []byte) error
	OpenURL(url string) error
}

const csp = "default-src 'self'; img-src 'self' data: blob:; media-src 'self' data: blob:; " +
	"object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func main() {
	headless := flag.Bool("headless", false, "serve the web UI over HTTP without opening a window")
	addr := flag.String("addr", "127.0.0.1:7777", "listen address; non-loopback requires --token")
	token := flag.String("token", os.Getenv("ETUDE_TOKEN"), "bearer token (env ETUDE_TOKEN)")
	upstream := flag.String("upstream", "", "llama-server URL (default from settings, else http://127.0.0.1:9931)")
	project := flag.String("project", "", "project directory the agent works in")
	flag.Parse()
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(80 << 20)
	if !*headless {
		runDesktop(*upstream, *project)
		return
	}
	attachConsole()
	if *project == "" {
		*project = "."
	}

	s, err := newServer(*addr, *token, *upstream, *project)
	if err != nil {
		log.Fatal(err)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	_, s.port, _ = net.SplitHostPort(ln.Addr().String())
	s.mcp.Start(s.cfg.MCP)
	go s.telemetryLoop()
	show := "127.0.0.1"
	if s.lan {
		if ips := lanIPs(); len(ips) > 0 {
			show = ips[0]
		}
		log.Print("LAN mode is plain HTTP: the token can be sniffed. Use it only on a trusted network or over a VPN.")
	}
	fmt.Printf("Llamaboard-go  http://%s/#token=%s\nproject   %s\nupstream  %s\n",
		net.JoinHostPort(show, s.port), s.token, s.project, s.up.URL())
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Fatal(srv.Serve(ln))
}

func newServer(addr, token, upstream, project string) (*Server, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("bad --addr: %w", err)
	}
	lan := !isLoopbackHost(host)
	if lan && token == "" {
		return nil, errors.New("refusing to bind " + addr + " without --token (or ETUDE_TOKEN)")
	}
	if lan && len(token) < 16 {
		return nil, errors.New("--token must be at least 16 characters for a LAN bind")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if h := os.Getenv("ETUDE_HOME"); h != "" {
		home = h
	} else {
		home = filepath.Join(home, ".obsidian-cc")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	if token == "" {
		tf := filepath.Join(home, "token")
		b, _ := os.ReadFile(tf)
		if token = strings.TrimSpace(string(b)); token == "" {
			token = randID(16)
			if err := os.WriteFile(tf, []byte(token), 0o600); err != nil {
				return nil, err
			}
		}
	}
	cfg, err := loadConfig(filepath.Join(home, "settings.json"))
	if err != nil {
		return nil, err
	}
	if upstream != "" {
		cfg.Upstream = upstream
	}
	up, err := NewUpstream(cfg.Upstream, cfg.APIKey)
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(project)
	if err != nil {
		return nil, err
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	s := &Server{cfg: cfg, home: home, project: abs, token: token, lan: lan, port: port, up: up, bus: NewBus(), launch: &Launcher{}, quit: make(chan struct{})}
	s.store = NewStore(filepath.Join(home, "projects", slug(abs)), abs)
	s.mcp = NewMCP()
	s.agents = NewRuntime(s)
	return s, nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func lanIPs() (out []string) {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
			out = append(out, n.IP.String())
		}
	}
	return
}

func randID(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// hostAllowed blocks DNS rebinding: only literal loopback names, or our own IPs in LAN mode.
func (s *Server) hostAllowed(hostport string) bool {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil || p != s.port {
		return false
	}
	if isLoopbackHost(h) {
		return true
	}
	if s.lan {
		for _, ip := range lanIPs() {
			if h == ip {
				return true
			}
		}
		if name, _ := os.Hostname(); strings.EqualFold(h, name) {
			return true
		}
	}
	return false
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if s.shell != nil {
			// The window's requests never touch the network; the token check below still applies.
			if r.Host != "wails.localhost" && r.Host != "wails" && r.Host != "localhost" {
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
		} else if !s.hostAllowed(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			if err != nil || u.Host != r.Host {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/llm/") {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h.Set("Cache-Control", "no-store")
			r.Body = http.MaxBytesReader(w, r.Body, 48<<20)
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": redact(err.Error())})
}

// api adapts a func returning (value, error) into a handler.
func api(f func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := f(r)
		switch {
		case errors.Is(err, errBusy):
			fail(w, http.StatusConflict, err)
		case errors.Is(err, fs.ErrNotExist):
			fail(w, http.StatusNotFound, err)
		case err != nil:
			fail(w, http.StatusBadRequest, err)
		case v == nil:
			writeJSON(w, map[string]bool{"ok": true})
		default:
			writeJSON(w, v)
		}
	}
}

func body[T any](r *http.Request) (v T, err error) {
	err = json.NewDecoder(r.Body).Decode(&v)
	if err == io.EOF {
		err = nil
	}
	return
}

var slashCommands = []string{"help", "model", "plan", "diff", "rewind", "resume", "fork", "context", "compact",
	"worktree", "hooks", "skills", "skill-doctor", "mcp", "code-review", "init", "memory", "export"}

func (s *Server) state() map[string]any {
	names := []map[string]string{}
	for _, p := range s.cfg.Presets {
		names = append(names, map[string]string{"name": p.Name, "url": p.URL})
	}
	info, err := s.up.Info()
	st := map[string]any{"project": s.project, "upstream": s.up.URL(), "presets": names,
		"mode": s.cfg.Mode, "server": info, "slash": slashCommands, "online": err == nil, "lan": s.lan}
	if err != nil {
		st["error"] = redact(err.Error())
	}
	return st
}

// sessionRoot resolves the working directory of a session id (empty id means the project).
func (s *Server) sessionRoot(id string) (string, error) {
	if id == "" {
		return s.project, nil
	}
	sess, err := s.store.Load(id)
	if err != nil {
		return "", err
	}
	return sess.Root, nil
}

func (s *Server) handler() http.Handler {
	m := http.NewServeMux()
	web, _ := fs.Sub(webFS, "web")
	mime.AddExtensionType(".js", "text/javascript; charset=utf-8") // Windows registry can say otherwise
	mime.AddExtensionType(".json", "application/json")
	mime.AddExtensionType(".svg", "image/svg+xml")
	m.Handle("GET /", http.FileServerFS(web))
	proxy := s.up.Proxy("/llm")
	m.Handle("GET /llm/", proxy)
	m.Handle("POST /llm/", proxy)

	m.HandleFunc("GET /api/state", api(func(r *http.Request) (any, error) { return s.state(), nil }))
	m.HandleFunc("POST /api/upstream", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Name, URL, Key string }](r)
		if err != nil {
			return nil, err
		}
		for _, p := range s.cfg.Presets {
			if p.Name == in.Name && in.Name != "" {
				in.URL, in.Key = p.URL, p.Key
			}
		}
		if err := s.up.Set(in.URL, in.Key); err != nil {
			return nil, err
		}
		return s.state(), nil
	}))
	m.HandleFunc("GET /api/events", s.bus.ServeSSE)

	m.HandleFunc("GET /api/sessions", api(func(r *http.Request) (any, error) { return s.store.List() }))
	m.HandleFunc("POST /api/sessions", api(func(r *http.Request) (any, error) {
		in, err := body[Meta](r)
		if err != nil {
			return nil, err
		}
		if in.Root != "" {
			if in.Root, err = s.allowedRoot(in.Root); err != nil {
				return nil, err
			}
		}
		if in.Mode == "" {
			in.Mode = s.cfg.Mode
		}
		return s.agents.NewSession(in)
	}))
	m.HandleFunc("GET /api/sessions/{id}", api(func(r *http.Request) (any, error) {
		sess, err := s.store.Load(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		sess.Running = s.agents.Running(sess.ID)
		sess.Pending = s.agents.Pending(sess.ID)
		return sess, nil
	}))
	m.HandleFunc("PATCH /api/sessions/{id}", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Title, Folder, Mode *string }](r)
		if err != nil {
			return nil, err
		}
		if in.Mode != nil && !validMode(*in.Mode) {
			return nil, errors.New("mode must be plan, ask, auto or restricted")
		}
		return nil, s.store.Update(r.PathValue("id"), func(m *Meta) {
			if in.Title != nil {
				m.Title = *in.Title
			}
			if in.Folder != nil {
				m.Folder = *in.Folder
			}
			if in.Mode != nil {
				m.Mode = *in.Mode
			}
		})
	}))
	m.HandleFunc("DELETE /api/sessions/{id}", api(func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		if s.agents.Running(id) {
			return nil, errBusy
		}
		return nil, s.store.Archive(id)
	}))
	m.HandleFunc("POST /api/sessions/{id}/send", api(func(r *http.Request) (any, error) {
		in, err := body[SendReq](r)
		if err != nil {
			return nil, err
		}
		return nil, s.agents.Send(r.PathValue("id"), in)
	}))
	m.HandleFunc("POST /api/sessions/{id}/cancel", api(func(r *http.Request) (any, error) {
		s.agents.Cancel(r.PathValue("id"))
		return nil, nil
	}))
	type idReq struct{ ID string }
	m.HandleFunc("POST /api/sessions/{id}/head", api(func(r *http.Request) (any, error) {
		in, err := body[idReq](r)
		if err != nil {
			return nil, err
		}
		if s.agents.Running(r.PathValue("id")) {
			return nil, errBusy
		}
		return nil, s.store.SetHead(r.PathValue("id"), in.ID)
	}))
	m.HandleFunc("POST /api/sessions/{id}/delete", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ ID string }](r)
		if err != nil {
			return nil, err
		}
		if s.agents.Running(r.PathValue("id")) {
			return nil, errBusy
		}
		return nil, s.store.Delete(r.PathValue("id"), in.ID)
	}))
	m.HandleFunc("POST /api/sessions/{id}/edit", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ ID, Content string }](r)
		if err != nil {
			return nil, err
		}
		if s.agents.Running(r.PathValue("id")) {
			return nil, errBusy
		}
		return nil, s.store.Revise(r.PathValue("id"), in.ID, in.Content)
	}))
	m.HandleFunc("POST /api/sessions/{id}/fork", api(func(r *http.Request) (any, error) {
		in, err := body[idReq](r)
		if err != nil {
			return nil, err
		}
		return s.store.Fork(r.PathValue("id"), in.ID)
	}))
	m.HandleFunc("POST /api/sessions/{id}/compact", api(func(r *http.Request) (any, error) {
		return nil, s.agents.Compact(r.PathValue("id"))
	}))
	m.HandleFunc("GET /api/sessions/{id}/context", api(func(r *http.Request) (any, error) {
		return s.agents.Context(r.PathValue("id"))
	}))
	m.HandleFunc("GET /api/sessions/{id}/checkpoints", api(func(r *http.Request) (any, error) {
		sess, err := s.store.Load(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		return sess.Checkpoints(), nil
	}))
	m.HandleFunc("POST /api/sessions/{id}/rewind", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			Msg string
			Dry bool
		}](r)
		if err != nil {
			return nil, err
		}
		id := r.PathValue("id")
		if s.agents.Running(id) {
			return nil, errBusy
		}
		files, err := s.store.Rewind(id, in.Msg, in.Dry)
		if err == nil && !in.Dry {
			s.bus.Emit(id, "diff", nil)
		}
		return files, err
	}))
	m.HandleFunc("GET /api/sessions/{id}/export", func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.store.Load(r.PathValue("id"))
		if err != nil {
			fail(w, http.StatusNotFound, err)
			return
		}
		if r.URL.Query().Get("format") == "md" {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			io.WriteString(w, sess.Markdown())
			return
		}
		writeJSON(w, sess)
	})
	m.HandleFunc("POST /api/import", api(func(r *http.Request) (any, error) {
		in, err := body[Session](r)
		if err != nil {
			return nil, err
		}
		return s.store.Import(in)
	}))

	m.HandleFunc("POST /api/approve", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			ID            string
			Allow, Always bool
		}](r)
		if err != nil {
			return nil, err
		}
		return nil, s.agents.Reply(in.ID, Reply{Allow: in.Allow, Always: in.Always})
	}))
	m.HandleFunc("POST /api/answer", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ ID, Text string }](r)
		if err != nil {
			return nil, err
		}
		return nil, s.agents.Reply(in.ID, Reply{Allow: true, Text: in.Text})
	}))
	m.HandleFunc("POST /api/bus", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ To, Text string }](r)
		if err != nil {
			return nil, err
		}
		if _, err := s.store.Load(in.To); err != nil {
			return nil, err
		}
		s.agents.Post(in.To, in.Text)
		return nil, nil
	}))

	s.fileRoutes(m)
	s.launchRoutes(m)
	s.shellRoutes(m)

	m.HandleFunc("GET /api/skills", api(func(r *http.Request) (any, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		return loadSkills(s.home, root), err
	}))
	m.HandleFunc("GET /api/hooks", api(func(r *http.Request) (any, error) { return s.cfg.Hooks, nil }))
	m.HandleFunc("GET /api/mcp", api(func(r *http.Request) (any, error) { return s.mcp.Status(), nil }))
	m.HandleFunc("GET /api/memory", api(func(r *http.Request) (any, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		auto, _ := os.ReadFile(s.store.MemoryPath())
		return map[string]any{"auto": string(auto), "loaded": s.agents.Memory(root)}, nil
	}))
	m.HandleFunc("PUT /api/memory", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Text string }](r)
		if err != nil {
			return nil, err
		}
		return nil, writeAtomic(s.store.MemoryPath(), []byte(in.Text), 0o600)
	}))
	m.HandleFunc("GET /api/remote", api(func(r *http.Request) (any, error) {
		if !s.lan {
			return map[string]any{"enabled": false,
				"hint": "Restart with --addr 0.0.0.0:" + s.port + " --token <16+ chars> to pair a phone."}, nil
		}
		urls := []string{}
		for _, ip := range lanIPs() {
			urls = append(urls, "http://"+net.JoinHostPort(ip, s.port)+"/#token="+url.QueryEscape(s.token))
		}
		out := map[string]any{"enabled": true, "urls": urls}
		if len(urls) > 0 {
			if q, err := qrSVG(urls[0]); err == nil {
				out["qr"] = q
			}
		}
		return out, nil
	}))
	return s.guard(m)
}

func atoiOr(s string, d int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return d
	}
	return n
}
