// Launcher attaches to a running llama-server or starts and owns one.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// appState is what the app itself remembers; settings.json stays hand-edited.
type appState struct {
	Upstream    string   `json:"upstream,omitempty"`
	LlamaServer string   `json:"llama_server,omitempty"`
	ModelDirs   []string `json:"model_dirs,omitempty"`
	LastModel   string   `json:"last_model,omitempty"`
	Project     string   `json:"project,omitempty"`
	Recent      []string `json:"recent,omitempty"`    // projects opened lately, the newest first
	UpdateTS    int64    `json:"update_ts,omitempty"` // last look for a new release

	Trust map[string]string `json:"trust,omitempty"` // hook files the user has allowed, by path, with their hash
}

func loadState(home string) (st appState) {
	if b, err := os.ReadFile(filepath.Join(home, "state.json")); err == nil {
		json.Unmarshal(b, &st) // a damaged file only loses conveniences
	}
	return
}

func saveState(home string, st appState) error {
	b, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(home, "state.json"), b, 0o600)
}

type LaunchStatus struct {
	Phase   string `json:"phase"` // probing | scanning | starting | ready | setup
	Message string `json:"message"`
	Managed bool   `json:"managed"`
	Binary  string `json:"binary"`
	Models  int    `json:"models"`
}

type Launcher struct {
	connect sync.Mutex // one connect at a time
	mu      sync.Mutex
	status  LaunchStatus
	cmd     *exec.Cmd
	done    chan struct{}
	closed  bool
	log     ring
	notify  func(LaunchStatus)
	probes  []string // overridden by tests
	asked   string   // the address on the command line, which comes before a saved one
}

var defaultProbes = []string{"http://127.0.0.1:9931", "http://127.0.0.1:8080", "http://127.0.0.1:1234"}

func (l *Launcher) Status() LaunchStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.status
}

// connected reports that a server was found or started.
func (l *Launcher) connected() bool { return l.Status().Phase == "ready" }

func (l *Launcher) set(phase, msg string, f ...func(*LaunchStatus)) {
	l.mu.Lock()
	l.status.Phase, l.status.Message = phase, msg
	for _, fn := range f {
		fn(&l.status)
	}
	st, notify := l.status, l.notify
	l.mu.Unlock()
	if notify != nil {
		notify(st)
	}
}

// Connect probes for a server and otherwise starts one. It blocks; call it from a goroutine.
func (l *Launcher) Connect(s *Server) {
	l.connect.Lock()
	defer l.connect.Unlock()
	st := loadState(s.home)
	if l.Status().Managed && l.alive() {
		l.set("ready", "managed llama-server running")
		return
	}
	l.set("probing", "looking for llama-server")
	probes := l.probes
	if probes == nil {
		probes = defaultProbes
	}
	urls := []string{}
	for _, u := range append([]string{l.asked, st.Upstream, s.cfg.Upstream}, probes...) {
		if u != "" && !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	if u := probe(context.Background(), urls, s.cfg.APIKey); u != "" {
		if err := s.eps.local().Set(u, s.cfg.APIKey); err != nil {
			l.set("setup", err.Error())
			return
		}
		l.set("ready", "attached to "+u)
		return
	}

	l.set("scanning", "searching for models")
	exe, _ := os.Executable()
	cwd, _ := os.Getwd()
	home, _ := os.UserHomeDir()
	models := scanGGUF(modelDirs(runtime.GOOS, home, filepath.Dir(exe), cwd, os.Getenv, st.ModelDirs))
	bin := findServerBin(st.LlamaServer, filepath.Dir(exe), home, os.Getenv, exec.LookPath)
	found := func(x *LaunchStatus) { x.Binary, x.Models = bin, len(models) }
	switch {
	case bin == "":
		l.set("setup", "llama-server not found", found)
		return
	case len(models) == 0:
		l.set("setup", "no .gguf models found", found)
		return
	}
	if err := l.start(s, st, bin, models, found); err != nil {
		l.set("setup", redact(err.Error()), found)
	}
}

func (l *Launcher) start(s *Server, st appState, bin string, models []GGUF, found func(*LaunchStatus)) error {
	help, hw, idle := runOutput(bin, "--help"), hardware(), s.prefs.num("idle_min", 10, 0, 1440)
	cache := filepath.Join(s.home, "prompt-cache")
	os.RemoveAll(cache) // what the last server left
	if idle == 0 || offered(help, "--cache-disk") == nil || offered(help, "--sleep-idle-seconds") == nil {
		cache = ""
	}
	preset := filepath.Join(s.home, "models.ini")
	if err := writeAtomic(preset, []byte(presetINI(models, cache)), 0o600); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:9931")
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return err
		}
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	url := "http://127.0.0.1:" + port
	args := serverArgs(bin, port, preset, help, runOutput(bin, "--list-devices"), hw)

	l.set("starting", "starting llama-server", found)
	if err := l.run(url, bin, append(slices.Clone(args), frugalArgs(help, hw, idle)...)); err != nil {
		logger.Warn("llama-server did not start with the flags that save memory", "error", err)
		if err := writeAtomic(preset, []byte(presetINI(models, "")), 0o600); err != nil {
			return err
		}
		if err := l.run(url, bin, args); err != nil {
			return err
		}
	}
	if err := s.eps.local().Set(url, ""); err != nil {
		return err
	}
	model := pickModel(models, st.LastModel)
	l.set("starting", "loading "+model, func(x *LaunchStatus) { x.Managed = true })
	if err := s.loadModel(model); err != nil {
		l.set("ready", "server started; loading "+model+" failed: "+redact(err.Error()))
		return nil
	}
	l.set("ready", "running "+model)
	return nil
}

// run starts the server and waits until it answers.
func (l *Launcher) run(url, bin string, args []string) error {
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = &l.log, &l.log
	cmd.WaitDelay = 2 * time.Second
	if err := l.spawn(cmd); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	for !isLlama(ctx, url, "") {
		if !l.alive() {
			return fmt.Errorf("llama-server exited: %s", l.tail())
		}
		if ctx.Err() != nil {
			l.Stop()
			return errors.New("llama-server did not become healthy in 90 s")
		}
		time.Sleep(300 * time.Millisecond)
	}
	return nil
}

// spawn starts the child tied to this process so it cannot outlive it.
func (l *Launcher) spawn(cmd *exec.Cmd) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return errors.New("shutting down")
	}
	done, started := make(chan struct{}), make(chan error, 1)
	go func() {
		// Linux ties the parent-death signal to the starting thread, so keep it until the child exits.
		runtime.LockOSThread()
		release, err := startTied(cmd)
		started <- err
		if err != nil {
			return
		}
		cmd.Wait()
		release()
		close(done)
		l.mu.Lock()
		unexpected := l.cmd == cmd && !l.closed
		if unexpected {
			l.cmd, l.status.Managed = nil, false
		}
		ready := l.status.Phase == "ready"
		l.mu.Unlock()
		if unexpected && ready {
			l.set("setup", "llama-server stopped: "+l.tail())
		}
	}()
	if err := <-started; err != nil {
		return err
	}
	l.cmd, l.done = cmd, done
	return nil
}

func (l *Launcher) alive() bool {
	l.mu.Lock()
	cmd, done := l.cmd, l.done
	l.mu.Unlock()
	if cmd == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (l *Launcher) tail() string {
	out := strings.TrimSpace(l.log.String())
	return redact(out[max(0, len(out)-600):])
}

// Stop ends only a server this app started; an attached one is never touched.
func (l *Launcher) Stop() {
	l.mu.Lock()
	cmd, done := l.cmd, l.done
	l.cmd, l.status.Managed = nil, false
	l.mu.Unlock()
	if cmd == nil {
		return
	}
	killTree(cmd.Process)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// Close stops the child and refuses later starts.
func (l *Launcher) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.Stop()
}

// loadModel asks a router to load a model and remembers the choice.
func (s *Server) loadModel(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.eps.local().SetLoaded(ctx, name, true); err != nil {
		return err
	}
	return updateState(s.home, func(st *appState) { st.LastModel = name })
}

func (s *Server) launchRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/launch", api(func(r *http.Request) (any, error) {
		return map[string]any{"status": s.launch.Status(), "desktop": s.shell != nil, "project": s.project()}, nil
	}))
	m.HandleFunc("POST /api/launch", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ URL, Binary, Dir string }](r)
		if err != nil {
			return nil, err
		}
		if in.URL != "" {
			if err := s.eps.local().Set(in.URL, s.cfg.APIKey); err != nil {
				return nil, err
			}
		}
		if err := updateState(s.home, func(st *appState) {
			if in.URL != "" {
				st.Upstream = in.URL
			}
			if in.Binary != "" {
				st.LlamaServer = in.Binary
			}
			if in.Dir != "" && !slices.Contains(st.ModelDirs, in.Dir) {
				st.ModelDirs = append(st.ModelDirs, in.Dir)
			}
		}); err != nil {
			return nil, err
		}
		go s.launch.Connect(s)
		return nil, nil
	}))
	m.HandleFunc("POST /api/launch/stop", api(func(r *http.Request) (any, error) {
		s.launch.Stop()
		s.launch.set("setup", "server stopped")
		return nil, nil
	}))
}
