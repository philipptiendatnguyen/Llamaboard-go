package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---- redaction ----

var secretRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)|` +
	`\b(sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|hf_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{30,}|xox[baprs]-[A-Za-z0-9-]{10,}|eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,})`)

var assignRe = regexp.MustCompile(`(?i)((?:api[_-]?key|secret|token|passwd|password|authorization)["']?\s*[:=]\s*(?:bearer\s+)?["']?)([A-Za-z0-9_\-+/.=]{12,})`)

func redact(s string) string {
	if r := known.r.Load(); r != nil {
		s = r.Replace(s)
	}
	s = secretRe.ReplaceAllString(s, "[REDACTED]")
	return assignRe.ReplaceAllStringFunc(s, func(m string) string {
		p := assignRe.FindStringSubmatch(m)
		if !strings.ContainsAny(p[2], "0123456789") { // code such as token = readToken
			return m
		}
		return p[1] + "[REDACTED]"
	})
}

// ---- globs and permissions ----

var globCache sync.Map

// glob supports **, * and ?. Matching is case-insensitive on case-insensitive platforms.
func glob(pat, s string, pathMode bool) bool {
	key := fmt.Sprint(pathMode, pat)
	re, ok := globCache.Load(key)
	if !ok {
		var b strings.Builder
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			b.WriteString("(?i)")
		}
		b.WriteString("(?s)^")
		for i := 0; i < len(pat); i++ {
			switch c := pat[i]; {
			case strings.HasPrefix(pat[i:], "**/"):
				b.WriteString("(?:.*/)?")
				i += 2
			case strings.HasPrefix(pat[i:], "**"):
				b.WriteString(".*")
				i++
			case c == '*' && pathMode:
				b.WriteString("[^/]*")
			case c == '*':
				b.WriteString(".*")
			case c == '?':
				b.WriteString(".")
			default:
				b.WriteString(regexp.QuoteMeta(string(c)))
			}
		}
		b.WriteString("$")
		re, _ = globCache.LoadOrStore(key, regexp.MustCompile(b.String()))
	}
	return re.(*regexp.Regexp).MatchString(s)
}

func matchAny(pats []string, path string) bool {
	for _, p := range pats {
		if glob(p, path, true) {
			return true
		}
	}
	return false
}

func validMode(m string) bool { return m == "plan" || m == "ask" || m == "auto" || m == "restricted" }

type Decision int

const (
	Allow Decision = iota
	Ask
	Deny
)

var readOnly = map[string]bool{"read": true, "glob": true, "grep": true, "todo": true, "ask_user": true, "skill": true, "task": true}

// decide is the single permission gate. paths are sandbox-relative (both as given and symlink-resolved).
func decide(cfg *Config, mode, tool string, paths []string, cmd string) (Decision, string) {
	for _, p := range paths {
		if matchAny(cfg.DenyPaths, p) {
			return Deny, "path matches deny_paths: " + p
		}
	}
	for _, c := range cfg.DenyCmds {
		if cmd != "" && glob(c, cmd, false) {
			return Deny, "command matches deny_cmds"
		}
	}
	if readOnly[tool] {
		return Allow, ""
	}
	switch mode {
	case "plan":
		return Deny, "plan mode is read-only"
	case "auto":
		return Allow, ""
	}
	allowed := len(paths) > 0 && (tool == "write" || tool == "edit" || tool == "multi_edit")
	for _, p := range paths {
		allowed = allowed && matchAny(cfg.AllowPaths, p)
	}
	if cmd != "" && !strings.ContainsAny(cmd, ";&|<>`$(){}\n\r") { // a glob must not cover chained commands
		for _, c := range cfg.AllowCmds {
			allowed = allowed || glob(c, cmd, false)
		}
	}
	if allowed {
		return Allow, ""
	}
	if mode == "restricted" {
		return Deny, "restricted mode: not on the allow list"
	}
	return Ask, ""
}

// ---- processes ----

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

type proc struct {
	id   string
	cmd  *exec.Cmd
	out  ring
	done chan struct{}
	err  error
}

type Procs struct {
	mu sync.Mutex
	m  map[string]*proc
}

type sink struct {
	r    *ring
	emit func(string)
}

func (s sink) Write(p []byte) (int, error) {
	s.r.Write(p)
	if s.emit != nil {
		s.emit(string(p))
	}
	return len(p), nil
}

func shellCmd(kind, command string) *exec.Cmd {
	if kind == "" {
		kind = "bash"
		if runtime.GOOS == "windows" {
			kind = "powershell"
		}
	}
	if kind == "powershell" {
		exe := "powershell"
		if runtime.GOOS != "windows" {
			exe = "pwsh"
		}
		return exec.Command(exe, "-NoProfile", "-NonInteractive", "-Command", command)
	}
	exe, err := exec.LookPath("bash")
	if err != nil {
		exe = "sh"
	}
	return exec.Command(exe, "-c", command)
}

func (p *Procs) Start(dir, command, kind string, emit func(string)) (string, error) {
	if strings.TrimSpace(command) == "" {
		return "", errors.New("empty command")
	}
	c := shellCmd(kind, command)
	pr := &proc{id: randID(4), cmd: c, done: make(chan struct{})}
	c.Dir = dir
	for _, e := range os.Environ() { // the server token must not leak to children
		if !strings.HasPrefix(e, "ETUDE_TOKEN=") {
			c.Env = append(c.Env, e)
		}
	}
	w := sink{&pr.out, emit}
	c.Stdout, c.Stderr = w, w
	c.WaitDelay = 2 * time.Second
	setProcGroup(c)
	if err := c.Start(); err != nil {
		return "", err
	}
	p.mu.Lock()
	if p.m == nil {
		p.m = map[string]*proc{}
	}
	for id, old := range p.m { // keep only the last 16 finished processes
		select {
		case <-old.done:
			if len(p.m) >= 16 {
				delete(p.m, id)
			}
		default:
		}
	}
	p.m[pr.id] = pr
	p.mu.Unlock()
	go func() {
		pr.err = c.Wait()
		if emit != nil {
			status := "exit 0"
			if pr.err != nil {
				status = pr.err.Error()
			}
			emit("\n[" + pr.id + " " + status + "]\n")
		}
		close(pr.done)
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
		select {
		case <-pr.done:
		default:
			killTree(pr.cmd.Process)
		}
	}
}

func (p *Procs) Kill(id string) error {
	pr, err := p.get(id)
	if err != nil {
		return err
	}
	select {
	case <-pr.done:
		return nil
	default:
		return killTree(pr.cmd.Process)
	}
}

// Run executes in the foreground; timeout or ctx cancel kills the whole tree.
func (p *Procs) Run(ctx context.Context, dir, command, kind string, timeout time.Duration, emit func(string)) (string, error) {
	id, err := p.Start(dir, command, kind, emit)
	if err != nil {
		return "", err
	}
	pr, err := p.get(id)
	if err != nil {
		return "", err
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-pr.done:
		if pr.err != nil {
			return pr.out.String() + "\n" + pr.err.Error(), nil
		}
		return pr.out.String(), nil
	case <-t.C:
		killTree(pr.cmd.Process)
		<-pr.done
		return pr.out.String(), fmt.Errorf("timed out after %s", timeout)
	case <-ctx.Done():
		killTree(pr.cmd.Process)
		<-pr.done
		return pr.out.String(), ctx.Err()
	}
}

// ---- web_fetch ----

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func publicIP(s string) bool {
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !cgnat.Contains(ip) &&
		!(ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip))
}

// Control runs on the resolved address of every connection, including redirects, so DNS tricks fail.
var fetchClient = &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: (&net.Dialer{
	Timeout: 15 * time.Second,
	Control: func(_, address string, _ syscall.RawConn) error {
		h, _, err := net.SplitHostPort(address)
		if err != nil || !publicIP(h) {
			return fmt.Errorf("blocked non-public address %s", address)
		}
		return nil
	}}).DialContext}}

var (
	dropRe  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|head)\b.*?</(script|style|noscript|svg|head)>`)
	tagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
	blankRe = regexp.MustCompile(`\n\s*\n\s*`)
)

func webFetch(ctx context.Context, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.User != nil {
		return "", errors.New("only http(s) URLs without credentials")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "etude-cc")
	res, err := fetchClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil {
		return "", err
	}
	s := string(b)
	if strings.Contains(res.Header.Get("Content-Type"), "html") {
		s = html.UnescapeString(tagRe.ReplaceAllString(dropRe.ReplaceAllString(s, " "), " "))
		s = blankRe.ReplaceAllString(s, "\n")
	}
	return res.Status + "\n" + s, nil
}

// ---- search ----

var skipDirs = map[string]bool{".git": true, "node_modules": true, "vendor": true, "target": true, "dist": true, ".venv": true}

func walk(ctx context.Context, root string, fn func(fsys fs.FS, p string) bool) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	fsys := r.FS()
	return fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && !fn(fsys, p) {
			return fs.SkipAll
		}
		return nil
	})
}

func globFiles(ctx context.Context, cfg *Config, root, pat string) (string, error) {
	var out []string
	err := walk(ctx, root, func(_ fs.FS, p string) bool {
		if (glob(pat, p, true) || !strings.Contains(pat, "/") && glob("**/"+pat, p, true)) && !matchAny(cfg.DenyPaths, p) {
			out = append(out, p)
		}
		return len(out) < 500
	})
	if len(out) == 0 {
		return "no matches", err
	}
	return strings.Join(out, "\n"), err
}

// grepFiles uses ripgrep when present, else a native scan. Denied files are filtered either way.
func grepFiles(ctx context.Context, cfg *Config, root, pattern, include string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	var out []string
	if rg, err := exec.LookPath("rg"); err == nil {
		args := []string{"-n", "--no-heading", "--color=never", "-M", "300", "--max-count=50", "--path-separator=/"}
		if include != "" {
			args = append(args, "-g", include)
		}
		c := exec.CommandContext(ctx, rg, append(args, "-e", pattern, "--", ".")...)
		hideWindow(c)
		c.Dir = root
		b, err := c.Output()
		var ee *exec.ExitError
		if err != nil && !(errors.As(err, &ee) && ee.ExitCode() == 1) {
			return "", fmt.Errorf("rg: %w", err)
		}
		for _, l := range strings.Split(string(b), "\n") {
			l = strings.TrimPrefix(l, "./")
			if p, _, ok := strings.Cut(l, ":"); ok && !matchAny(cfg.DenyPaths, p) && len(out) < 200 {
				out = append(out, strings.TrimRight(l, "\r"))
			}
		}
	} else {
		err = walk(ctx, root, func(fsys fs.FS, p string) bool {
			if matchAny(cfg.DenyPaths, p) || include != "" && !glob("**/"+include, p, true) {
				return true
			}
			if st, err := fs.Stat(fsys, p); err != nil || st.Size() > 1<<20 {
				return true
			}
			b, err := fs.ReadFile(fsys, p)
			if err != nil || strings.ContainsRune(string(b[:min(len(b), 4000)]), 0) {
				return true
			}
			for i, l := range strings.Split(string(b), "\n") {
				if re.MatchString(l) {
					out = append(out, fmt.Sprintf("%s:%d:%s", p, i+1, strings.TrimRight(l[:min(len(l), 300)], "\r")))
				}
				if len(out) >= 200 {
					return false
				}
			}
			return true
		})
		if err != nil {
			return "", err
		}
	}
	if len(out) == 0 {
		return "no matches", nil
	}
	return strings.Join(out, "\n"), nil
}

// ---- tool registry ----

type ToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// def builds a compact schema from "name:type" fields; a trailing ? marks optional. Small contexts matter.
func def(name, desc string, fields ...string) ToolDef {
	props, req := map[string]any{}, []string{}
	for _, f := range fields {
		n, t, _ := strings.Cut(f, ":")
		t, optional := strings.CutSuffix(t, "?")
		p := map[string]any{"type": t}
		if t == "array" {
			p["items"] = map[string]any{}
		}
		props[n] = p
		if !optional {
			req = append(req, n)
		}
	}
	b, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": req})
	d := ToolDef{Type: "function"}
	d.Function.Name, d.Function.Description, d.Function.Parameters = name, desc, b
	return d
}

var builtinTools = []ToolDef{
	def("read", "Read a file with line numbers", "path:string", "offset:integer?", "limit:integer?"),
	def("write", "Create or overwrite a file", "path:string", "content:string"),
	def("edit", "Edit a file: unified diff in patch, or replace old with new", "path:string", "patch:string?", "old:string?", "new:string?"),
	def("multi_edit", "Several {old,new} replacements, all or nothing", "path:string", "edits:array"),
	def("glob", "Find files by glob", "pattern:string"),
	def("grep", "Search file contents by regex", "pattern:string", "include:string?"),
	def("shell", "Run a command", "command:string", "shell:string?", "timeout:integer?", "background:boolean?"),
	def("proc", "Read or kill a background process", "id:string", "kill:boolean?"),
	def("web_fetch", "Fetch a public URL as text", "url:string"),
	def("todo", "Replace the todo list of {text,status}", "todos:array"),
	def("ask_user", "Ask the user a question", "question:string", "options:array?"),
	def("remember", "Save a durable project fact", "note:string"),
	def("skill", "Load a skill's instructions", "name:string"),
	def("task", "Run a subagent with its own context", "prompt:string", "description:string?", "tools:array?", "fork:boolean?"),
}

type Args struct {
	Path, Content, Patch, Old, New, Pattern, Include, Command, Shell, ID, URL, Question, Note, Name, Prompt, Description string
	Offset, Limit, Timeout                                                                                               int
	Background, Kill, Fork                                                                                               bool
	Edits                                                                                                                []struct{ Old, New string }
	Options, Tools                                                                                                       []string
	Todos                                                                                                                []Todo
}

type Todo struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

func replaceOnce(content, old, new string) (string, error) {
	if old == "" {
		return "", errors.New("old is empty")
	}
	if strings.Contains(content, "\r\n") {
		old, new = strings.ReplaceAll(lf(old), "\n", "\r\n"), strings.ReplaceAll(lf(new), "\n", "\r\n")
	}
	switch strings.Count(content, old) {
	case 1:
		return strings.Replace(content, old, new, 1), nil
	case 0:
		return "", errors.New("old text not found; read the file again")
	}
	return "", errors.New("old text occurs more than once; include more context")
}

// planEdit computes the new content for write, edit and multi_edit without touching disk.
func planEdit(tool string, a Args, cur string) (next string, err error) {
	switch {
	case tool == "write":
		next = a.Content
	case tool == "edit" && a.Old == "": // small models fill both; old/new is the reliable one
		next, err = applyPatch(cur, a.Patch)
	case tool == "edit":
		next, err = replaceOnce(cur, a.Old, a.New)
	default:
		if len(a.Edits) == 0 {
			return "", errors.New("no edits")
		}
		next = cur
		for i, e := range a.Edits {
			if next, err = replaceOnce(next, e.Old, e.New); err != nil {
				return "", fmt.Errorf("edit %d: %w", i+1, err)
			}
		}
	}
	if err == nil && strings.Count(next, "[REDACTED]") > strings.Count(cur, "[REDACTED]") {
		return "", errors.New("refusing to write a [REDACTED] placeholder over a real secret; edit around it")
	}
	return next, err
}

func numbered(s string, offset, limit int) string {
	ls := lines(s)
	if offset < 1 {
		offset = 1
	}
	if limit < 1 {
		limit = 2000
	}
	var b strings.Builder
	for i := offset - 1; i < len(ls) && i < offset-1+limit; i++ {
		fmt.Fprintf(&b, "%d\t%s", i+1, ls[i])
	}
	if b.Len() == 0 {
		return "(empty)"
	}
	return b.String()
}

// argsOf reads a call's arguments; broken JSON gives empty ones.
func argsOf(c ToolCall) (a Args) {
	json.Unmarshal([]byte(c.Function.Arguments), &a)
	return
}
