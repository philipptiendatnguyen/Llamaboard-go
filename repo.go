// Git and pull requests: the agent's two tools, and what the Changes pane needs to commit and publish.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// splitArgs takes a command line apart the way a shell does, without running anything.
func splitArgs(s string) (out []string, err error) {
	var cur strings.Builder
	quote, started := rune(0), false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch c := rs[i]; {
		case quote == 0 && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			if started {
				out, started = append(out, cur.String()), false
				cur.Reset()
			}
		case quote == 0 && (c == '"' || c == '\''):
			quote, started = c, true
		case c == quote:
			quote = 0
		case c == '\\' && quote != '\'' && i+1 < len(rs) && strings.ContainsRune(`"'\ `, rs[i+1]):
			i++
			started = true
			cur.WriteRune(rs[i])
		default:
			started = true
			cur.WriteRune(c)
		}
	}
	if quote != 0 {
		return nil, errors.New("a quote is not closed")
	}
	if started {
		out = append(out, cur.String())
	}
	return out, nil
}

// looks are the git commands that change nothing.
var looks = map[string]bool{"status": true, "diff": true, "log": true, "show": true, "blame": true, "shortlog": true, "describe": true,
	"rev-parse": true, "rev-list": true, "ls-files": true, "ls-tree": true, "merge-base": true, "whatchanged": true, "name-rev": true}

// gitLooks reports a git command that only reads. Options that write a file or start a program do not count, and
// neither does a protected file named in it.
func gitLooks(cfg *Config, args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args[1:] {
		opt, _, _ := strings.Cut(a, "=")
		_, file, named := strings.Cut(a, ":") // HEAD:path
		if slices.Contains([]string{"--output", "-o", "--ext-diff", "--textconv", "--no-index", "--contents"}, opt) || args[0] == "blame" && strings.HasPrefix(a, "-S") || matchAny(cfg.DenyPaths, a) || named && matchAny(cfg.DenyPaths, file) {
			return false
		}
	}
	rest := strings.Join(args[1:], " ")
	switch args[0] {
	case "branch":
		return regexp.MustCompile(`^(?:-a|-r|-v|-vv|--all|--list|--show-current| )*$`).MatchString(rest)
	case "remote":
		return rest == "" || rest == "-v"
	case "stash", "worktree", "tag":
		return rest == "list" || args[0] == "tag" && (rest == "" || rest == "-l")
	}
	return looks[args[0]]
}

func gitJob(root string, args []string) []string {
	return slices.Concat([]string{"git", "--no-pager", "-C", root}, safeGit, []string{"-c", "color.ui=false"}, args)
}

// host is the service behind the remote of a repository.
type host struct {
	cli, name, web string // web is the address of the repository's page
}

var remoteURL = regexp.MustCompile(`^(?:[a-z+]+://(?:[^@/]*@)?|[^@/]+@)([^/:]+)(?::\d+)?[/:](.+?)(?:\.git)?/?$`)

func codeHost(root string) host {
	m := remoteURL.FindStringSubmatch(strings.TrimSpace(mustGit(root, "remote", "get-url", "origin")))
	if m == nil {
		return host{}
	}
	h := host{web: "https://" + m[1] + "/" + m[2]}
	switch {
	case strings.Contains(m[1], "github"):
		h.cli, h.name = "gh", "GitHub"
	case strings.Contains(m[1], "gitlab"):
		h.cli, h.name = "glab", "GitLab"
	}
	return h
}

// baseBranch is what a pull request goes into.
func baseBranch(root string) string {
	if b, ok := strings.CutPrefix(strings.TrimSpace(mustGit(root, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")), "origin/"); ok {
		return b
	}
	for _, b := range []string{"main", "master"} {
		if mustGit(root, "rev-parse", "--verify", "--quiet", b) != "" {
			return b
		}
	}
	return ""
}

var prOps = map[string][2][]string{ // for gh and for glab; $n, $title and $body are filled in, and left out when empty
	"view":    {{"pr", "view", "$n", "--comments"}, {"mr", "view", "$n", "--comments"}},
	"list":    {{"pr", "list"}, {"mr", "list"}},
	"diff":    {{"pr", "diff", "$n"}, {"mr", "diff", "$n"}},
	"checks":  {{"pr", "checks", "$n"}, {"ci", "status"}},
	"logs":    {{"run", "view", "$n", "--log-failed"}, {"ci", "trace", "$n"}},
	"create":  {{"pr", "create", "--title", "$title", "--body", "$body"}, {"mr", "create", "--yes", "--title", "$title", "--description", "$body"}},
	"comment": {{"pr", "comment", "$n", "--body", "$body"}, {"mr", "note", "$n", "-m", "$body"}},
	"review":  {{"pr", "review", "$n", "--comment", "--body", "$body"}, {"mr", "note", "$n", "-m", "$body"}},
}

// prCommand is the command line for a pull request. Without gh or glab there is none, and text says what can be
// done instead.
func prCommand(root string, a Args) (argv []string, text string, err error) {
	op, ok := prOps[a.Op]
	if !ok {
		return nil, "", errors.New("op must be view, list, diff, checks, logs, create, comment or review")
	}
	if !isRepo(root) {
		return nil, "", errors.New("this folder is not a git repository")
	}
	if a.Op == "create" && a.Title == "" || (a.Op == "comment" || a.Op == "review") && a.Body == "" {
		return nil, "", errors.New("create needs a title, comment and review need a body")
	}
	h := codeHost(root)
	branch := strings.TrimSpace(mustGit(root, "branch", "--show-current"))
	if _, err := exec.LookPath(cmp.Or(h.cli, "gh")); h.cli == "" || err != nil {
		base := baseBranch(root)
		switch {
		case a.Op == "diff" && a.Number == 0 && base != "":
			return gitJob(root, []string{"diff", base + "...HEAD"}), "", nil
		case a.Op == "create" && h.web != "":
			page := fmt.Sprintf("%s/compare/%s...%s?expand=1", h.web, base, branch)
			if h.cli == "glab" {
				page = h.web + "/-/merge_requests/new?merge_request%5Bsource_branch%5D=" + branch
			}
			return nil, fmt.Sprintf("%s is not installed, so the request was not opened. Once the branch is pushed, it can be opened at %s", h.cli, page), nil
		}
		return nil, "", errors.New(cmp.Or(h.cli, "gh or glab") + " is not installed, and this cannot be done without it")
	}
	side := 0
	if h.cli == "glab" {
		side = 1
	}
	n := ""
	if a.Number > 0 {
		n = strconv.Itoa(a.Number)
	}
	argv = []string{h.cli}
	fill := map[string]string{"$n": n, "$title": a.Title, "$body": cmp.Or(a.Body, a.Title)}
	for _, x := range op[side] {
		if v, ok := fill[x]; ok {
			x = v
		}
		if x != "" {
			argv = append(argv, x)
		}
	}
	return argv, "", nil
}

// ---- the Changes pane ----

// RepoState sums up one repository of a session.
type RepoState struct {
	Root   string `json:"root"`
	Name   string `json:"name"`
	Repo   bool   `json:"repo"`
	Branch string `json:"branch,omitempty"`
	Remote string `json:"remote,omitempty"` // GitHub, GitLab or its address
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	Track  bool   `json:"track"` // the branch exists on the remote
	Add    int    `json:"add"`
	Del    int    `json:"del"`
	Files  int    `json:"files"`
	Staged int    `json:"staged"`
}

func repoState(root string) RepoState {
	st := RepoState{Root: root, Name: filepath.Base(root)}
	text, err := git(root, "", "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all")
	if err != nil {
		return st
	}
	st.Repo = true
	fresh := []string{}
	fields := strings.Split(text, "\x00")
	for i := 0; i < len(fields); i++ {
		switch f := fields[i]; {
		case strings.HasPrefix(f, "# branch.head "):
			st.Branch = f[len("# branch.head "):]
		case strings.HasPrefix(f, "# branch.ab "):
			fmt.Sscanf(f, "# branch.ab +%d -%d", &st.Ahead, &st.Behind)
			st.Track = true
		case strings.HasPrefix(f, "1 "), strings.HasPrefix(f, "2 "), strings.HasPrefix(f, "u "):
			st.Files++
			if f[2] != '.' {
				st.Staged++
			}
			if f[0] == '2' { // a renamed file is followed by its old name
				i++
			}
		case strings.HasPrefix(f, "? "):
			st.Files++
			fresh = append(fresh, f[2:])
		}
	}
	var all sync.WaitGroup
	all.Go(func() {
		against := "HEAD"
		if mustGit(root, "rev-parse", "--verify", "--quiet", "HEAD") == "" {
			against = "--cached"
		}
		for _, l := range strings.Split(mustGit(root, "diff", "--numstat", against, "--", "."), "\n") {
			add, del := 0, 0
			fmt.Sscanf(l, "%d\t%d", &add, &del)
			st.Add, st.Del = st.Add+add, st.Del+del
		}
	})
	all.Go(func() {
		h := codeHost(root)
		st.Remote = cmp.Or(h.name, h.web)
	})
	all.Wait()
	for _, p := range fresh[:min(len(fresh), 200)] {
		if b, err := readFile(root, filepath.ToSlash(p)); err == nil && !isBinary(b) {
			st.Add += len(lines(string(b)))
		}
	}
	return st
}

// repos are the repositories among the folders of a session, the project first.
func (s *Server) repos(id string) ([]RepoState, error) {
	roots := []string{s.project()}
	if id != "" {
		sess, err := s.store().Load(id)
		if err != nil {
			return nil, err
		}
		roots = sess.roots()
	}
	out := make([]RepoState, len(roots))
	var all sync.WaitGroup
	for i, root := range roots {
		all.Go(func() { out[i] = repoState(root) })
	}
	all.Wait()
	return out, nil
}

// repoRoot checks that a folder is one of the session's.
func (s *Server) repoRoot(id, root string) (string, error) {
	roots := []string{s.project()}
	if id != "" {
		sess, err := s.store().Load(id)
		if err != nil {
			return "", err
		}
		roots = sess.roots()
	}
	if root == "" {
		return roots[0], nil
	}
	if !slices.Contains(roots, root) {
		return "", errors.New("this folder does not belong to the session")
	}
	return root, nil
}

// commit records the staged changes, or everything when nothing is staged.
func (s *Server) commit(root, message string) error {
	if strings.TrimSpace(message) == "" {
		return errors.New("a commit needs a message")
	}
	st := repoState(root)
	switch {
	case !st.Repo:
		return errors.New("this folder is not a git repository")
	case st.Files == 0:
		return errors.New("there is nothing to commit")
	case st.Staged == 0:
		if _, err := git(root, "", "add", "-A", "--", "."); err != nil {
			return err
		}
	}
	_, err := git(root, message, "commit", "-F", "-")
	return err
}

// publish pushes the branch; the first time it also creates it on the remote. The user's own git sign-in is used.
func (s *Server) publish(root string) (string, error) {
	st := repoState(root)
	switch {
	case !st.Repo:
		return "", errors.New("this folder is not a git repository")
	case st.Branch == "" || strings.HasPrefix(st.Branch, "("):
		return "", errors.New("no branch is checked out")
	case st.Remote == "":
		return "", errors.New("this repository has no remote named origin; add one with: git remote add origin <address>")
	}
	cmd := gitCmd(root, "push", "--set-upstream", "origin", st.Branch)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	text := redact(strings.TrimSpace(plain(string(out))))
	if err != nil {
		return "", errors.New("git push: " + cmp.Or(text, err.Error()))
	}
	return text, nil
}

func (s *Server) repoRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/repos", api(func(r *http.Request) (any, error) { return s.repos(r.URL.Query().Get("s")) }))
	m.HandleFunc("GET /api/git/diff", api(func(r *http.Request) (any, error) {
		root, err := s.repoRoot(r.URL.Query().Get("s"), r.URL.Query().Get("root"))
		if err != nil {
			return nil, err
		}
		against := "HEAD"
		if mustGit(root, "rev-parse", "--verify", "--quiet", "HEAD") == "" {
			against = "--cached"
		}
		text, err := git(root, "", "diff", "--no-ext-diff", "--no-textconv", against, "--", ".")
		return map[string]string{"diff": redact(clip(text, 200_000)), "new": mustGit(root, "ls-files", "--others", "--exclude-standard")}, err
	}))
	type req struct{ S, Root, Message, Branch string }
	op := func(path string, f func(ctx context.Context, in req, root string) (any, error)) {
		m.HandleFunc("POST "+path, api(func(r *http.Request) (any, error) {
			in, err := body[req](r)
			if err != nil {
				return nil, err
			}
			root, err := s.repoRoot(in.S, in.Root)
			if err != nil {
				return nil, err
			}
			defer s.bus.Emit(in.S, "diff", nil)
			return f(r.Context(), in, root)
		}))
	}
	op("/api/git/commit", func(ctx context.Context, in req, root string) (any, error) {
		if v := s.agents.hook(ctx, onCommit, "", &Session{Meta: Meta{Root: root}}, map[string]any{"message": in.Message}); v.Block != "" {
			return nil, errors.New("a PreCommit hook stopped the commit: " + v.Block)
		}
		return nil, s.commit(root, in.Message)
	})
	op("/api/git/push", func(_ context.Context, _ req, root string) (any, error) {
		text, err := s.publish(root)
		return map[string]string{"text": text}, err
	})
	op("/api/git/branch", func(_ context.Context, in req, root string) (any, error) {
		if !branchName.MatchString(in.Branch) || strings.Contains(in.Branch, "..") {
			return nil, errors.New("invalid branch name")
		}
		if s.agents.Running(in.S) {
			return nil, errBusy
		}
		args := []string{"switch", in.Branch}
		if _, err := git(root, "", "rev-parse", "--verify", "--quiet", "refs/heads/"+in.Branch); err != nil {
			args = []string{"switch", "-c", in.Branch}
		}
		_, err := git(root, "", args...)
		return nil, err
	})
	m.HandleFunc("POST /api/sessions/{id}/dirs", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			Path   string
			Remove bool
		}](r)
		if err != nil {
			return nil, err
		}
		id := r.PathValue("id")
		if in.Remove {
			return nil, s.store().Update(id, func(m *Meta) {
				m.Dirs = slices.DeleteFunc(m.Dirs, func(d string) bool { return d == in.Path })
			})
		}
		return nil, s.grant(id, in.Path)
	}))
}

// grant lets a session use another folder.
func (s *Server) grant(id, dir string) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(real); err != nil {
		return err
	} else if !fi.IsDir() {
		return &fs.PathError{Op: "open folder", Path: dir, Err: errors.New("not a folder")}
	}
	if !filepath.IsAbs(real) {
		return errors.New("the path must be absolute")
	}
	if isSealed(real) || ownFile(s.home, real) {
		return errors.New("this folder is protected")
	}
	return s.store().Update(id, func(m *Meta) {
		if !slices.Contains(m.Dirs, real) && real != m.Root {
			m.Dirs = append(m.Dirs, real)
		}
	})
}
