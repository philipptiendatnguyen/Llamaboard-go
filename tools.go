package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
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

// ---- globs ----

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

// hidden reports a file the search tools leave out.
func hidden(cfg *Config, at place, rel string) bool {
	p := place{root: at.root, rel: path.Join(at.rel, rel)}
	return matchAny(cfg.DenyPaths, p.rel) || isSealed(p.abs()) || cfg.home != "" && ownFile(cfg.home, p.abs())
}

// below names a file under a place for the model.
func (p place) below(s *Session, rel string) string {
	p.rel = path.Join(p.rel, rel)
	return p.show(s)
}

func globFiles(ctx context.Context, cfg *Config, s *Session, at place, pat string) (string, error) {
	var out []string
	err := walk(ctx, at.abs(), func(_ fs.FS, p string) bool {
		if (glob(pat, p, true) || !strings.Contains(pat, "/") && glob("**/"+pat, p, true)) && !hidden(cfg, at, p) {
			out = append(out, at.below(s, p))
		}
		return len(out) < 500
	})
	if len(out) == 0 {
		return "no matches", err
	}
	if len(out) == 500 {
		out = append(out, "… only the first 500")
	}
	return strings.Join(out, "\n"), err
}

const maxMatches = 200

// grepFiles uses ripgrep when present, else a native scan. Denied files are filtered either way.
func grepFiles(ctx context.Context, cfg *Config, s *Session, at place, pattern, include string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	only := "."
	if fi, err := os.Stat(at.abs()); err != nil {
		return "", err
	} else if !fi.IsDir() {
		at.rel, only = path.Dir(at.rel), path.Base(at.rel)
	}
	var out []string
	if rg, err := exec.LookPath("rg"); err == nil {
		args := []string{"-n", "--no-heading", "--with-filename", "--color=never", "--hidden", "-g", "!.git", "-M", "300", "--max-columns-preview", "--max-count=50", "--path-separator=/"}
		if include != "" {
			args = append(args, "-g", include)
		}
		c := exec.CommandContext(ctx, rg, append(args, "-e", pattern, "--", only)...)
		hideWindow(c)
		c.Dir = at.abs()
		b, err := c.Output()
		var ee *exec.ExitError
		if err != nil && !(errors.As(err, &ee) && ee.ExitCode() == 1) && len(b) == 0 {
			return "", fmt.Errorf("rg: %w", err)
		}
		for l := range strings.SplitSeq(string(b), "\n") {
			l = strings.TrimPrefix(l, "./")
			if p, rest, ok := strings.Cut(l, ":"); ok && !hidden(cfg, at, p) && len(out) < maxMatches {
				out = append(out, at.below(s, p)+":"+strings.TrimRight(rest, "\r"))
			}
		}
	} else {
		err = walk(ctx, at.abs(), func(fsys fs.FS, p string) bool {
			if only != "." && p != only || include != "" && !glob("**/"+include, p, true) || hidden(cfg, at, p) {
				return true
			}
			if st, err := fs.Stat(fsys, p); err != nil || st.Size() > 1<<20 {
				return true
			}
			b, err := fs.ReadFile(fsys, p)
			if err != nil || isBinary(b) {
				return true
			}
			n := 0
			for l := range strings.SplitSeq(string(b), "\n") {
				if n++; re.MatchString(l) {
					out = append(out, fmt.Sprintf("%s:%d:%s", at.below(s, p), n, strings.TrimRight(l[:min(len(l), 300)], "\r")))
				}
				if len(out) >= maxMatches {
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
	if len(out) == maxMatches {
		out = append(out, "… only the first matches; narrow it down with path or include")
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
	def("read", "Read a text file with line numbers", "path:string", "offset:integer?", "limit:integer?"),
	def("ls", "List a folder and its subfolders", "path:string?", "depth:integer?"),
	def("write", "Create or overwrite a file", "path:string", "content:string"),
	def("edit", "Edit a file: unified diff in patch, or replace old with new", "path:string", "patch:string?", "old:string?", "new:string?"),
	def("multi_edit", "Several {old,new} replacements in one file, all or nothing", "path:string", "edits:array"),
	def("patch", "Apply a unified diff to several files, all or nothing. New files come from /dev/null", "patch:string"),
	def("replace_all", "Replace a text everywhere below path, for renames across files", "old:string", "new:string", "path:string?", "include:string?", "regex:boolean?"),
	def("move", "Move or rename a file or folder", "path:string", "to:string"),
	def("delete", "Delete a file or folder", "path:string"),
	def("glob", "Find files by glob", "pattern:string", "path:string?"),
	def("grep", "Search file contents by regex", "pattern:string", "include:string?", "path:string?"),
	def("shell", "Run a command", "command:string", "shell:string?", "timeout:integer?", "background:boolean?"),
	def("proc", "List background processes, or read or kill the one named by id", "id:string?", "kill:boolean?"),
	def("git", "Run git in the project, such as status, diff, log -5 or commit -m \"text\"", "args:string"),
	def("pr", "Pull requests and CI. op: view, list, diff, checks, logs, create, comment, review", "op:string", "number:integer?", "title:string?", "body:string?"),
	def("web_fetch", "Fetch a public URL as Markdown", "url:string"),
	def("web_search", "Search the web", "query:string"),
	def("todo", "Replace the todo list of {text,status}", "todos:array"),
	def("plan", "Save the plan as Markdown for the user to approve", "text:string"),
	def("ask_user", "Ask the user a question", "question:string", "options:array?"),
	def("remember", "Save a durable project fact", "note:string"),
	def("recall", "Search the notes and earlier sessions of this project", "query:string"),
	def("tool_search", "Load more tools by name or by keywords", "query:string"),
	def("skill", "Load a skill's instructions, or with path a file that belongs to it", "name:string", "args:string?", "path:string?"),
	def("task", "Give a task to an agent with its own context. It reads only, unless tools names more. worktree=true: it gets all tools and its own copy of the project. background=true: go on meanwhile. fork=true: it knows this conversation",
		"prompt:string", "description:string?", "tools:array?", "worktree:boolean?", "background:boolean?", "fork:boolean?"),
	def("agents", "Your agents. op: list, wait (one, or all without id), read, send (text), stop, merge or discard the changes of its copy", "op:string", "id:string?", "text:string?"),
	def("browser", "Look into the user's browser. op: tabs, text or dom (query: CSS selector), console, network (query: a request's id shows its answer), eval (text: JavaScript), reload",
		"op:string", "id:string?", "query:string?", "text:string?"),
	def("board", "The project's shared task board. op: list, add (text), take, done, drop, edit, remove", "op:string", "id:string?", "text:string?", "note:string?"),
}

// offered says whether a tool makes sense in this session at all.
func (r *run) offered(s *Session, name string) bool {
	switch name {
	case "task", "agents":
		if r.lead != "" {
			return false
		}
	case "plan":
		return s.Mode == modePlan && r.lead == ""
	case "web_search":
		return r.rt.srv.searcher().engine != ""
	case "browser":
		return r.rt.srv.doors.settings().Browser != 0 && s.Mode != modePlan
	case "git": // some of its commands only look
		return true
	case "skill":
		return slices.ContainsFunc(r.skills(s), func(k Skill) bool { return k.Auto || k.Name == r.skill && k.base != "" })
	}
	if s.Mode == modePlan && strings.HasPrefix(name, mcpPrefix) {
		rule, look := r.rt.srv.mcp.rule(name)
		return look && rule == "allow"
	}
	return s.Mode != modePlan || readOnly[name]
}

type Args struct {
	Path, To, Content, Patch, Old, New, Pattern, Include, Command, Shell, ID, URL, Question, Note, Name, Prompt, Description string
	Args, Op, Title, Body, Query, Text                                                                                       string
	Offset, Limit, Timeout, Depth, Number                                                                                    int
	Background, Kill, Fork, Regex, Worktree                                                                                  bool
	Edits                                                                                                                    []struct{ Old, New string }
	Options, Tools                                                                                                           []string
	Todos                                                                                                                    []Todo
	skill                                                                                                                    string // the one a helper carries out
}

type Todo struct {
	Text   string `json:"text"`
	Status string `json:"status"`
}

var errPlaceholder = errors.New("refusing to write a [REDACTED] placeholder over a real secret; edit around it")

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
		next, n := replaceLines(content, old, new)
		if n == 1 {
			return next, nil
		} else if n == 0 {
			return "", errors.New("old text not found. Copy whole lines exactly as they are in the file, or use write with the complete new text of the file")
		}
	}
	return "", errors.New("old text occurs more than once; include more context")
}

var numbered = regexp.MustCompile(`(?m)^ *\d+(?:\t|$)`)

// replaceLines is for models that copy a text almost right. It takes whole lines that differ only by spaces at their
// ends, blank lines around them, or the line numbers read shows. It also returns how many places fit.
func replaceLines(content, old, new string) (string, int) {
	lines := func(s string) []string { return strings.Split(strings.TrimSpace(lf(s)), "\n") }
	if want := lines(old); len(numbered.FindAllString(strings.Join(want, "\n"), -1)) == len(want) {
		old, new = numbered.ReplaceAllString(old, ""), numbered.ReplaceAllString(new, "")
	}
	old = strings.Trim(lf(old), "\n")
	if strings.TrimSpace(old) == "" {
		return "", 0
	}
	want, have, at, n := strings.Split(strings.TrimRight(old, " \t\n"), "\n"), strings.SplitAfter(content, "\n"), 0, 0
	for i := range len(have) - len(want) + 1 {
		if slices.EqualFunc(want, have[i:i+len(want)], func(w, h string) bool { return strings.TrimRight(w, " \t") == strings.TrimRight(h, " \t\r\n") }) {
			at, n = i, n+1
		}
	}
	if n != 1 {
		return "", n
	}
	last, end := have[at+len(want)-1], ""
	if new = strings.Trim(new, "\r\n"); new != "" {
		end = last[len(strings.TrimRight(last, "\r\n")):]
	}
	return strings.Join(have[:at], "") + new + end + strings.Join(have[at+len(want):], ""), 1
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
		return "", errPlaceholder
	}
	return next, err
}

// argsOf reads a call's arguments; broken JSON gives empty ones.
func argsOf(c ToolCall) (a Args) {
	json.Unmarshal([]byte(c.Function.Arguments), &a)
	return
}
