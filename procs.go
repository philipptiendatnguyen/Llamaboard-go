// Commands the agent and the user start, in the foreground or in the background.
package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// ring keeps the start and the end of an output.
type ring struct {
	mu         sync.Mutex
	head, tail []byte
	cut        int
}

const ringMax = 32 << 10

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	if k := min(len(p), ringMax/4-len(r.head)); k > 0 {
		r.head, p = append(r.head, p[:k]...), p[k:]
	}
	r.tail = append(r.tail, p...)
	if over := len(r.tail) - ringMax*3/4; over > 0 {
		r.cut += over
		r.tail = append(r.tail[:0], r.tail[over:]...)
	}
	return n, nil
}

func (r *ring) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cut == 0 {
		return string(r.head) + string(r.tail)
	}
	return fmt.Sprintf("%s\n… %d bytes omitted …\n%s", r.head, r.cut, r.tail)
}

// job is what to run and who hears about it.
type job struct {
	sid, dir       string
	command, shell string
	argv           []string // instead of command: a program with its arguments, without a shell
	env            []string
	keep           *Store       // long output is kept there
	emit           func(string) // gets the output as it comes
	done           func()       // called once at the end
}

type proc struct {
	id, spill string
	job
	began, ended time.Time
	cmd          *exec.Cmd
	out          ring
	finished     chan struct{}
	err          error
}

func (p *proc) running() bool {
	select {
	case <-p.finished:
		return false
	default:
		return true
	}
}

// outcome says how the process ended.
func (p *proc) outcome() string {
	switch {
	case p.running():
		return "running"
	case p.err != nil:
		return p.err.Error()
	}
	return "exit status 0"
}

type Procs struct {
	mu sync.Mutex
	m  map[string]*proc
}

// sink is where the output of a process goes. Both of its streams share one, so nothing here needs a lock.
type sink struct {
	*proc
	head []byte // until it is clear that the output is too long to be shown whole
	file *spill
	rest []byte // not yet passed on
	at   time.Time
	sent int
	lost int
}

const feedMax = 32 << 10 // bytes the page gets in a tenth of a second

func (s *sink) Write(p []byte) (int, error) {
	n := len(p)
	s.out.Write(p)
	if s.emit != nil {
		s.rest = append(s.rest, p...)
		s.pass(whole(s.rest, " \t\r\n", 8<<10))
	}
	switch {
	case s.file != nil:
		s.file.Write(p)
	case s.keep != nil:
		if s.head = append(s.head, p...); len(s.head) > ringMax/2 {
			if s.file = s.keep.newSpill(); s.file == nil { // the disk is full or read-only; the ring still has both ends
				s.keep = nil
			} else {
				s.file.Write(s.head)
			}
			s.head = nil
		}
	}
	return n, nil
}

// pass hands output to the page, but no more than it can show.
func (s *sink) pass(n int) {
	if n == 0 {
		return
	}
	if now := time.Now(); now.Sub(s.at) > 100*time.Millisecond {
		s.at, s.sent = now, 0
	}
	if s.sent > feedMax {
		s.lost += n
	} else {
		if s.lost > 0 {
			s.emit(fmt.Sprintf("\n… %d bytes not shown here …\n", s.lost))
			s.lost = 0
		}
		s.sent += n
		s.emit(string(s.rest[:n]))
	}
	s.rest = append(s.rest[:0], s.rest[n:]...)
}

func (s *sink) close() {
	if s.emit != nil {
		s.pass(len(s.rest))
	}
	if s.file != nil {
		s.file.close()
		s.spill = s.file.id
	}
}

// whole says how much of a stream can be passed on without cutting a secret in two.
func whole(b []byte, stops string, most int) int {
	if len(b) > most {
		return len(b)
	}
	i := bytes.LastIndexAny(b, stops) + 1
	if k := bytes.LastIndex(b, []byte("-----BEGIN")); k >= 0 && k < i && !bytes.Contains(b[k:], []byte("-----END")) {
		i = k // a key that has not ended yet can only be recognised as a whole
	}
	return i
}

var shells = []string{"powershell", "pwsh", "bash", "zsh", "sh"}

// shellCmd prepares a command for one of the shells; an empty kind is the one people use on this system.
func shellCmd(kind, command string) (*exec.Cmd, error) {
	if kind == "" {
		kind = "bash"
		if runtime.GOOS == "windows" {
			kind = "powershell"
		}
	}
	if !slices.Contains(shells, kind) {
		return nil, errors.New("shell must be " + strings.Join(shells, ", "))
	}
	exe, err := exec.LookPath(kind)
	if kind == "bash" && runtime.GOOS == "windows" {
		exe, err = gitBash()
	}
	if err != nil {
		other := map[string]string{"powershell": "pwsh", "pwsh": "powershell", "bash": "sh", "zsh": "sh"}[kind]
		if exe, err = exec.LookPath(other); err != nil {
			return nil, fmt.Errorf("%s is not installed", kind)
		}
	}
	if strings.Contains(kind, "p") { // PowerShell writes in the old code page unless told otherwise
		return exec.Command(exe, "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[Text.UTF8Encoding]::new($false);"+command+
			"\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE } else { exit 1 } }"), nil // else every failure is a 1
	}
	return exec.Command(exe, "-c", command), nil
}

// gitBash is the bash that comes with Git. The one Windows has itself belongs to Linux and sees other paths.
func gitBash() (string, error) {
	exe, err := exec.LookPath("bash")
	if err == nil && !strings.Contains(strings.ToLower(exe), `\windows`) {
		return exe, nil
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return "", err
	}
	for dir := filepath.Dir(git); filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if p, err := exec.LookPath(filepath.Join(dir, "bin", "bash.exe")); err == nil {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

func (p *Procs) Start(j job) (string, error) {
	var c *exec.Cmd
	var err error
	switch {
	case j.argv != nil:
		c = exec.Command(j.argv[0], j.argv[1:]...)
	case strings.TrimSpace(j.command) == "":
		return "", errors.New("empty command")
	default:
		if c, err = shellCmd(j.shell, j.command); err != nil {
			return "", err
		}
	}
	pr := &proc{id: randID(4), job: j, cmd: c, began: time.Now(), finished: make(chan struct{})}
	w := &sink{proc: pr}
	c.Dir, c.Env, c.Stdout, c.Stderr, c.WaitDelay = j.dir, j.env, w, w, 2*time.Second
	setProcGroup(c)
	if err := c.Start(); err != nil {
		return "", err
	}
	p.mu.Lock()
	if p.m == nil {
		p.m = map[string]*proc{}
	}
	for id, old := range p.m { // keep only the last 16 finished processes
		if len(p.m) >= 16 && !old.running() {
			delete(p.m, id)
		}
	}
	p.m[pr.id] = pr
	p.mu.Unlock()
	go func() {
		pr.err = c.Wait()
		pr.ended = time.Now()
		w.close()
		close(pr.finished)
		if j.emit != nil {
			j.emit("\n[" + pr.id + " " + pr.outcome() + "]\n")
		}
		if j.done != nil {
			j.done()
		}
	}()
	return pr.id, nil
}

func (p *Procs) get(id string) (*proc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if pr, ok := p.m[id]; ok {
		return pr, nil
	}
	return nil, fmt.Errorf("no process %q", id)
}

// KillAll ends every process still running, on app exit.
func (p *Procs) KillAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pr := range p.m {
		if pr.running() {
			killTree(pr.cmd.Process)
		}
	}
}

func (p *Procs) Kill(id string) error {
	pr, err := p.get(id)
	if err != nil || !pr.running() {
		return err
	}
	return killTree(pr.cmd.Process)
}

// Run executes in the foreground; timeout or ctx cancel kills the whole tree. A command that fails is an error, so
// that a model and the session's memory see it as one. id names the complete output when it was long.
func (p *Procs) Run(ctx context.Context, j job, timeout time.Duration) (text, id string, err error) {
	name, err := p.Start(j)
	if err != nil {
		return "", "", err
	}
	pr, err := p.get(name)
	if err != nil {
		return "", "", err
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-pr.finished:
		err = pr.err
	case <-t.C:
		killTree(pr.cmd.Process)
		<-pr.finished
		err = fmt.Errorf("timed out after %s", timeout)
	case <-ctx.Done():
		killTree(pr.cmd.Process)
		<-pr.finished
		err = ctx.Err()
	}
	return pr.out.String(), pr.spill, err
}

// List shows what is running and what ran lately, newest first. An empty sid lists all sessions.
func (p *Procs) List(sid string) []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := []*proc{}
	for _, pr := range p.m {
		if sid == "" || pr.sid == sid {
			list = append(list, pr)
		}
	}
	slices.SortFunc(list, func(a, b *proc) int { return b.began.Compare(a.began) })
	out := []map[string]any{}
	for _, pr := range list {
		end := time.Now()
		if !pr.running() {
			end = pr.ended
		}
		out = append(out, map[string]any{"id": pr.id, "session": pr.sid, "command": redact(cmp.Or(pr.command, strings.Join(pr.argv, " "))), "dir": filepath.ToSlash(pr.dir),
			"running": pr.running(), "outcome": pr.outcome(), "began": pr.began.Unix(), "seconds": int(end.Sub(pr.began).Seconds())})
	}
	return out
}

func (s *Server) procRoutes(m *http.ServeMux) {
	p := &s.agents.procs
	m.HandleFunc("GET /api/procs", api(func(r *http.Request) (any, error) { return p.List(r.URL.Query().Get("s")), nil }))
	m.HandleFunc("GET /api/procs/{id}", api(func(r *http.Request) (any, error) {
		pr, err := p.get(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"text": redact(plain(pr.out.String())), "running": pr.running(), "outcome": pr.outcome()}, nil
	}))
	m.HandleFunc("POST /api/term", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ S, Cmd string }](r)
		if err != nil {
			return nil, err
		}
		root, err := s.sessionRoot(in.S)
		if err != nil {
			return nil, err
		}
		id, err := p.Start(job{sid: in.S, dir: root, command: in.Cmd, env: cleanEnv(nil), emit: s.terminal(in.S)})
		return map[string]string{"id": id}, err
	}))
	m.HandleFunc("POST /api/term/kill", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ ID string }](r)
		if err != nil {
			return nil, err
		}
		return nil, p.Kill(in.ID)
	}))
}

// terminal passes output on to the terminal pane of a session.
func (s *Server) terminal(sid string) func(string) {
	return func(text string) {
		s.bus.Emit(sid, "term", map[string]string{"text": redact(ansi.ReplaceAllString(text, ""))})
	}
}
