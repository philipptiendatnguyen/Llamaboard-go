// Agents: a session can hand work to helpers. Each helper is a session of its own, so what it reads does not fill the
// lead's context. One that changes files beside others works in a copy of the project, a git worktree, and the lead
// or the user merges the result.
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
	"slices"
	"strconv"
	"strings"
	"time"
)

// Job makes a session the helper of another one.
type Job struct {
	Lead   string   `json:"lead"`             // the session that gave it
	Turn   string   `json:"turn,omitempty"`   // the lead's message it belongs to
	Tools  []string `json:"tools,omitempty"`  // the only ones it may use
	Base   string   `json:"base,omitempty"`   // the commit its worktree started from; empty when it shares the lead's folder
	Origin string   `json:"origin,omitempty"` // the folder the worktree is a copy of
	Skill  string   `json:"skill,omitempty"`  // the skill it carries out
	Began  int64    `json:"began"`
}

const maxAgents = 8 // of one session at the same time

// lookers are the tools of a helper that was not given any.
var lookers = []string{"read", "ls", "glob", "grep", "web_fetch", "web_search", "recall"}

// source is the folder a session's hooks and skills come from. A worktree lacks what git ignores, and the user has
// allowed the hooks of the original.
func (m *Meta) source() string {
	if m.Job != nil && m.Job.Origin != "" {
		return m.Job.Origin
	}
	return m.Root
}

// owner names the session and the message that changes are recorded under, so that rewinding the lead also takes back
// what its helpers did in the same folder.
func (r *run) owner(s *Session) (sid, turn string) {
	if j := s.Job; j != nil && j.Base == "" {
		return j.Lead, j.Turn
	}
	return r.sid, r.turn
}

// strictness lists the modes, the one that allows least first.
var strictness = []string{modePlan, modeRestricted, modeAsk, modeEdits, modeAuto}

// worker loads a session for work. A helper never may do more than its lead may at this moment.
func (rt *Runtime) worker(sid string) (*Session, error) {
	st := rt.srv.store()
	s, err := st.Load(sid)
	if err != nil || s.Job == nil {
		return s, err
	}
	mode := modePlan // a lead that is gone allows nothing
	if lead, err := st.Load(s.Job.Lead); err == nil {
		mode = lead.Mode
	}
	if slices.Index(strictness, mode) < slices.Index(strictness, s.Mode) {
		s.Mode = mode
	}
	return s, nil
}

// boss is the session whose user is asked: a helper's questions appear with its lead.
func (r *run) boss() string { return cmp.Or(r.lead, r.sid) }

// helpers lists the sessions that work for another one, the newest first.
func (st *Store) helpers(lead, dir string) []Meta {
	all, _ := st.list(dir)
	return slices.DeleteFunc(all, func(m Meta) bool { return m.Job == nil || m.Job.Lead != lead })
}

func shortID(id string) string { return id[strings.LastIndexByte(id, '-')+1:] }

// helper finds one of a session's helpers by its id, the end of it or its name.
func (rt *Runtime) helper(lead, name string) (*Session, error) {
	st := rt.srv.store()
	list := st.helpers(lead, st.dir)
	for _, m := range list {
		if name != "" && (m.ID == name || shortID(m.ID) == name || strings.EqualFold(m.Title, name)) {
			return st.Load(m.ID)
		}
	}
	names := []string{}
	for _, m := range list {
		names = append(names, shortID(m.ID)+" "+m.Title)
	}
	if len(names) == 0 {
		return nil, errors.New("this session has no agents")
	}
	return nil, fmt.Errorf("no agent %q; there are: %s", name, clip(strings.Join(names, ", "), 1000))
}

// hire sets up the session for a task.
func (r *run) hire(s *Session, a Args) (*Session, error) {
	rt, st := r.rt, r.rt.srv.store()
	busy := 0
	for _, m := range st.helpers(s.ID, st.dir) {
		if rt.Running(m.ID) {
			busy++
		}
	}
	if busy >= maxAgents {
		return nil, fmt.Errorf("%d agents are at work already; wait for one of them", busy)
	}
	known, wanted, tools := r.offer(s), a.Tools, []string{}
	if len(wanted) == 0 && a.Worktree {
		wanted = r.allow
	}
	for _, n := range wanted {
		if t := toolNamed(known, n); t != nil && t.Function.Name != "task" && t.Function.Name != "agents" { // helpers have no helpers
			tools = append(tools, t.Function.Name)
		}
	}
	if len(tools) == 0 && (!a.Worktree || len(wanted) > 0) { // an empty list would mean all of them
		tools = lookers
	}
	writes := s.Mode != modePlan && (len(tools) == 0 || slices.ContainsFunc(tools, func(n string) bool {
		return n != "web_fetch" && n != "web_search" && !readOnly[n]
	}))
	title := strings.Join(strings.Fields(cmp.Or(a.Description, SendReq{Content: a.Prompt}.title())), " ")
	m := Meta{Title: clip(title, 80), Root: s.Root, Dirs: s.Dirs, Mode: s.Mode, System: r.prompt, Choice: r.choice, Job: &Job{Lead: s.ID, Turn: r.turn, Tools: tools, Skill: a.skill, Began: time.Now().Unix()}}
	m.Choice.Ultra = false
	if writes && (a.Worktree || a.Background) {
		if !isRepo(s.Root) {
			return nil, errors.New("this folder is not a git repository, so the agent cannot get a copy of its own. Run it without worktree and background, or give it only tools that read")
		}
		var err error
		if m.Root, m.Job.Base, err = rt.srv.split(s.Root); err != nil {
			return nil, err
		}
		m.Job.Origin, m.Dirs = s.Root, nil // other folders are shared, so using them needs the user's word
	}
	child, err := st.create(m)
	if err == nil && a.Fork {
		recs := []rec{}
		for _, x := range s.path(s.Head) {
			known := *x
			known.Stats = nil // counted with the lead
			recs = append(recs, rec{T: "msg", Msg: &known})
		}
		err = st.append(child.ID, recs...)
	}
	if err == nil {
		child, err = st.Load(child.ID)
	}
	if err != nil {
		return nil, errors.Join(err, rt.srv.unsplit(m.Job, m.Root))
	}
	return child, nil
}

// subagent has a helper do a task. In the foreground it returns the answer, in the background only a name.
func (r *run) subagent(ctx context.Context, s *Session, a Args) (string, error) {
	rt := r.rt
	if strings.TrimSpace(a.Prompt) == "" {
		return "", errors.New("the prompt is empty")
	}
	child, err := r.hire(s, a)
	if err != nil {
		return "", err
	}
	ended := make(chan error, 1)
	err = rt.employ(child, SendReq{Content: a.Prompt, Agent: true, Params: r.in.Params, unattended: r.in.unattended}, func(err error) {
		if ended <- err; a.Background {
			text, _ := rt.report(child.ID)
			rt.post(s.ID, note{"agent " + shortID(child.ID) + " (" + child.Title + ") has finished", text})
		}
	})
	if err != nil {
		return "", errors.Join(err, rt.srv.unsplit(child.Job, child.Root))
	}
	if a.Background {
		return fmt.Sprintf("Agent %s works in the background. Go on with something else; agents with op=wait waits for it and returns its answer.", shortID(child.ID)), nil
	}
	select {
	case err = <-ended:
	case <-ctx.Done():
		rt.Cancel(child.ID)
		<-ended
		return "", ctx.Err()
	}
	text, e := rt.report(child.ID)
	return text, cmp.Or(e, err)
}

// employ gives a helper something to do. after runs when it has finished.
func (rt *Runtime) employ(child *Session, in SendReq, after func(error)) error {
	over := make(chan struct{})
	in.done = func(err error) {
		defer close(over)
		rt.ended(child, err)
		if after != nil {
			after(err)
		}
	}
	rt.mu.Lock()
	if rt.runs[child.ID] != nil {
		rt.mu.Unlock()
		return errBusy
	}
	was, why := rt.over[child.ID], rt.outcome[child.ID]
	rt.over[child.ID] = over
	delete(rt.outcome, child.ID)
	rt.mu.Unlock()
	rt.tell(child, "start", in.Content)
	err := rt.send(child, in)
	if err != nil {
		rt.mu.Lock()
		rt.over[child.ID], rt.outcome[child.ID] = was, why
		rt.mu.Unlock()
		close(over)
		rt.tell(child, "failed", err.Error())
	}
	return err
}

// tell shows the state of a helper in the lead's chat.
func (rt *Runtime) tell(child *Session, state, text string) {
	rt.srv.bus.Emit(child.Job.Lead, "agent", map[string]any{"id": child.ID, "name": child.Title, "state": state, "text": redact(clip(text, 500)), "worktree": child.Job.Base != ""})
}

// ended keeps how a helper's work ended, and removes a worktree nothing was changed in.
func (rt *Runtime) ended(child *Session, err error) {
	state, text := "done", ""
	if err != nil {
		if state, text = "failed", redact(err.Error()); errors.Is(err, context.Canceled) {
			state, text = "stopped", "stopped"
		}
	}
	rt.mu.Lock()
	rt.outcome[child.ID] = text
	rt.mu.Unlock()
	if c, err := rt.srv.changesOf(child); err == nil && c.Files == 0 {
		err = rt.srv.unsplit(child.Job, child.Root)
		if err != nil {
			logger.Warn("a worktree could not be removed", "error", err)
		}
	}
	rt.tell(child, state, text)
}

// lastWords is what a session answered last. ok is false while it was still using tools.
func (s *Session) lastWords() (text string, ok bool) {
	p := s.path(s.Head)
	for _, m := range slices.Backward(p) {
		if m.Role == "assistant" {
			if _, text = cutThink(m.Content); strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text), m == p[len(p)-1] && len(m.Calls) == 0
			}
		}
	}
	return "", false
}

// report is what the lead reads about a helper.
func (rt *Runtime) report(id string) (string, error) {
	s, err := rt.srv.store().Load(id)
	if err != nil {
		return "", err
	}
	text, complete := s.lastWords()
	rt.mu.Lock()
	why := rt.outcome[id]
	rt.mu.Unlock()
	switch {
	case rt.Running(id):
		return "still working. Last words: " + cmp.Or(clip(text, 500), "none"), nil
	case text == "":
		text = "(no answer)"
	}
	if why != "" {
		text += "\n\nIt did not finish: " + why
	} else if !complete {
		text += "\n\nIt did not finish."
	}
	c, err := rt.srv.changesOf(s)
	if c.Files > 0 {
		text += fmt.Sprintf("\n\nIt changed %d files in its own copy (+%d -%d): %s\nagents with op=merge and id=%s brings them into the project, op=discard drops them.",
			c.Files, c.Add, c.Del, clip(strings.Join(c.paths, ", "), 1000), shortID(id))
	}
	return text, err
}

// manage is the agents tool, for what changes nothing in the project.
func (r *run) manage(ctx context.Context, s *Session, a Args) (string, error) {
	rt := r.rt
	if a.Op == "list" || a.Op == "" {
		var b strings.Builder
		for _, x := range rt.staff(s.ID) {
			fmt.Fprintf(&b, "%s  %s  %s", shortID(x.ID), x.State, x.Name)
			if x.Files > 0 {
				fmt.Fprintf(&b, "  +%d -%d not merged", x.Add, x.Del)
			}
			b.WriteByte('\n')
		}
		return cmp.Or(b.String(), "no agents"), nil
	}
	if a.Op == "wait" && a.ID == "" {
		return r.waitAll(ctx, s)
	}
	child, err := rt.helper(s.ID, a.ID)
	if err != nil {
		return "", err
	}
	switch a.Op {
	case "wait":
		if err := rt.rest(ctx, child.ID); err != nil {
			return "", err
		}
		rt.unpost(s.ID, child.ID)
		return rt.report(child.ID)
	case "read":
		return rt.report(child.ID)
	case "send":
		if strings.TrimSpace(a.Text) == "" {
			return "", errors.New("text is empty")
		}
		return "sent", rt.steer(child.ID, note{"the lead", a.Text}, r.in.unattended)
	case "stop":
		rt.Cancel(child.ID)
		return "stopped", rt.rest(ctx, child.ID)
	case "discard":
		return "its copy is gone", rt.discard(child)
	}
	return "", errors.New("op must be list, wait, read, send, stop, merge or discard")
}

// waitAll waits for every helper that is at work and returns what they say.
func (r *run) waitAll(ctx context.Context, s *Session) (string, error) {
	var b strings.Builder
	for _, x := range r.rt.staff(s.ID) {
		if x.State != "running" && x.State != "waiting" {
			continue
		}
		if err := r.rt.rest(ctx, x.ID); err != nil {
			return "", err
		}
		r.rt.unpost(s.ID, x.ID)
		text, err := r.rt.report(x.ID)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "## %s %s\n%s\n\n", shortID(x.ID), x.Name, text)
	}
	return cmp.Or(b.String(), "no agent is at work"), nil
}

// rest waits until a helper does nothing.
func (rt *Runtime) rest(ctx context.Context, id string) error {
	rt.mu.Lock()
	over := rt.over[id]
	rt.mu.Unlock()
	if over != nil {
		select {
		case <-over:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// restAll waits until none of a session's helpers is at work.
func (rt *Runtime) restAll(ctx context.Context, lead string) (err error) {
	st := rt.srv.store()
	for _, m := range st.helpers(lead, st.dir) {
		err = cmp.Or(err, rt.rest(ctx, m.ID))
	}
	return
}

// unpost takes back the news about a helper that the lead has just read.
func (rt *Runtime) unpost(lead, child string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.inbox[lead] = slices.DeleteFunc(rt.inbox[lead], func(n note) bool { return strings.HasPrefix(n.from, "agent "+shortID(child)+" ") })
}

// discard drops a helper's copy of the project with everything that was not merged.
func (rt *Runtime) discard(child *Session) error {
	if rt.Running(child.ID) {
		return errBusy
	}
	if err := rt.srv.unsplit(child.Job, child.Root); err != nil {
		return err
	}
	rt.tell(child, "discarded", "")
	return nil
}

// Helper is one line of the agents panel.
type Helper struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	State    string  `json:"state"` // running, waiting, done, failed or stopped
	Text     string  `json:"text"`
	Worktree bool    `json:"worktree"`
	Began    int64   `json:"began"`
	Ended    int64   `json:"ended,omitempty"`
	Tokens   int     `json:"tokens"`
	Cost     float64 `json:"cost"`
	changes
}

// staff describes a session's helpers.
func (rt *Runtime) staff(lead string) []Helper {
	st := rt.srv.store()
	out := []Helper{}
	for _, m := range st.helpers(lead, st.dir) {
		s, err := st.Load(m.ID)
		if err != nil {
			continue
		}
		var sum CLIResult
		sum.sum(s)
		h := Helper{ID: s.ID, Name: s.Title, Worktree: s.Job.Base != "", Began: s.Job.Began, Ended: s.Updated, Tokens: sum.Prompt + sum.Output, Cost: sum.Cost}
		text, complete := s.lastWords()
		rt.mu.Lock()
		why := rt.outcome[s.ID]
		rt.mu.Unlock()
		switch h.Text = clip(cmp.Or(why, text), 300); {
		case rt.Running(s.ID):
			h.State, h.Ended = "running", 0
			if len(rt.Pending(s.ID)) > 0 {
				h.State = "waiting"
			}
		case why != "" && why != "stopped":
			h.State = "failed"
		case complete:
			h.State = "done"
		default:
			h.State = "stopped"
		}
		if h.State != "running" && h.State != "waiting" {
			h.changes, _ = rt.srv.changesOf(s)
		}
		out = append(out, h)
	}
	return out
}

// ---- a session goes with its helpers ----

func (rt *Runtime) archive(id string) error {
	st := rt.srv.store()
	team := st.helpers(id, st.dir)
	if rt.Running(id) || slices.ContainsFunc(team, func(m Meta) bool { return rt.Running(m.ID) }) {
		return errBusy
	}
	err := st.Archive(id)
	if err == nil {
		for _, m := range team {
			err = errors.Join(err, st.Archive(m.ID))
		}
	}
	return err
}

func (rt *Runtime) restore(id string) error {
	st := rt.srv.store()
	err := st.Restore(id)
	if err == nil {
		for _, m := range st.helpers(id, filepath.Join(st.dir, "archive")) {
			err = errors.Join(err, st.Restore(m.ID))
		}
	}
	return err
}

func (rt *Runtime) purge(id string) error {
	st := rt.srv.store()
	for _, m := range st.helpers(id, filepath.Join(st.dir, "archive")) {
		if err := errors.Join(rt.srv.unsplit(m.Job, m.Root), st.Purge(m.ID)); err != nil {
			return err
		}
	}
	return st.Purge(id)
}

// busy lists what is at work, by session: since when, and how many questions wait for the user.
func (rt *Runtime) busy() map[string]any {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out := map[string]any{}
	for id := range rt.runs {
		n := 0
		for _, p := range rt.pend {
			if p.sid == id || p.from == id {
				n++
			}
		}
		out[id] = map[string]any{"since": rt.since[id], "pending": n}
	}
	return out
}

// ---- worktrees ----

// snapshot commits the project as it is now, with what is not committed yet, and touches neither the user's index nor
// any branch.
func (s *Server) snapshot(root string) (string, error) {
	tmp, err := os.MkdirTemp(s.store().dir, "index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	was := strings.TrimSpace(mustGit(root, "rev-parse", "--git-path", "index"))
	if !filepath.IsAbs(was) {
		was = filepath.Join(root, was)
	}
	if b, err := os.ReadFile(was); err == nil { // its file times save git from reading every file again
		if err := os.WriteFile(index, b, 0o600); err != nil {
			return "", err
		}
	}
	run := func(args ...string) (string, error) {
		cmd := gitCmd(root, args...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME=Llamaboard", "GIT_AUTHOR_EMAIL=llamaboard@localhost",
			"GIT_COMMITTER_NAME=Llamaboard", "GIT_COMMITTER_EMAIL=llamaboard@localhost")
		var errb strings.Builder
		cmd.Stderr = &errb
		out, err := cmd.Output()
		if err != nil {
			err = fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(errb.String()+" "+err.Error()))
		}
		return strings.TrimSpace(string(out)), err
	}
	if _, err := run(append([]string{"add", "-A", "--", ":/"}, s.withoutSecrets()...)...); err != nil {
		return "", err
	}
	tree, err := run("write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", tree, "-m", "Start of an agent"}
	if head := strings.TrimSpace(mustGit(root, "rev-parse", "--verify", "--quiet", "HEAD")); head != "" {
		args = append(args, "-p", head)
	}
	return run(args...)
}

// withoutSecrets keeps the files nothing may read out of a git command.
func (s *Server) withoutSecrets() (out []string) {
	for _, p := range s.cfg.DenyPaths {
		out = append(out, ":(exclude,top,glob,icase)"+p)
	}
	return
}

// split makes a copy of the project for a helper and returns the folder and the commit it starts from.
func (s *Server) split(root string) (dir, base string, err error) {
	if base, err = s.snapshot(root); err != nil {
		return "", "", err
	}
	top := filepath.Join(s.store().dir, "worktrees", randID(4))
	if _, err = git(root, "", "-c", "core.longpaths=true", "worktree", "add", "--detach", top, base); err != nil {
		return "", "", err
	}
	dir = filepath.Join(top, filepath.FromSlash(strings.TrimSpace(mustGit(root, "rev-parse", "--show-prefix"))))
	return dir, base, os.MkdirAll(dir, 0o700)
}

// unsplit removes a helper's worktree with everything in it.
func (s *Server) unsplit(j *Job, dir string) error {
	if j == nil || j.Base == "" {
		return nil
	}
	home := filepath.Join(s.store().dir, "worktrees")
	rel, err := filepath.Rel(home, dir)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return errors.New("this is not a worktree of an agent")
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	top := filepath.Join(home, first)
	if _, err := os.Stat(top); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := git(j.Origin, "", "-c", "core.longpaths=true", "worktree", "remove", "--force", top); err == nil {
		return nil
	}
	if err := os.RemoveAll(top); err != nil { // the project may have moved since
		return err
	}
	mustGit(j.Origin, "worktree", "prune")
	return nil
}

// changes counts what differs between a worktree and its start.
type changes struct {
	Files int `json:"files"`
	Add   int `json:"add"`
	Del   int `json:"del"`
	paths []string
}

func (s *Server) changesOf(child *Session) (c changes, err error) {
	if child.Job == nil || child.Job.Base == "" {
		return
	}
	if _, err := os.Stat(child.Root); err != nil { // merged or dropped
		return c, nil
	}
	s.trees.Lock() // git refuses to work on an index twice at a time
	defer s.trees.Unlock()
	// the worktree has an index of its own
	if _, err = git(child.Root, "", append([]string{"add", "-A", "--", "."}, s.withoutSecrets()...)...); err != nil {
		return
	}
	list, err := git(child.Root, "", "diff", "--cached", "--relative", "--no-renames", "--numstat", "-z", child.Job.Base, "--", ".")
	for l := range strings.SplitSeq(list, "\x00") {
		f := strings.SplitN(l, "\t", 3)
		if len(f) < 3 {
			continue
		}
		add, _ := strconv.Atoi(f[0]) // - for a binary file
		del, _ := strconv.Atoi(f[1])
		c.Files, c.Add, c.Del, c.paths = c.Files+1, c.Add+add, c.Del+del, append(c.paths, f[2])
	}
	return c, err
}

// planMerge works out how a helper's changes go into the lead's folder. Where both changed the same lines, the file
// gets the usual marks and is named in clashes; what cannot be marked stays as it is and is named in left.
func (s *Server) planMerge(lead, child *Session) (out []*change, clashes, left []string, err error) {
	diff, err := s.changesOf(child)
	if err != nil {
		return nil, nil, nil, err
	}
	list := diff.paths
	if len(list) > maxFiles {
		return nil, nil, nil, fmt.Errorf("the agent changed more than %d files; merge its folder %s with git", maxFiles, child.Root)
	}
	start, err := openStaged(child.Root)
	if err != nil {
		return nil, nil, nil, err
	}
	if start == nil {
		return nil, nil, nil, errors.New("the agent's copy is gone")
	}
	defer start.close()
	start.rev = child.Job.Base
	target := &Session{Meta: Meta{Root: child.Job.Origin}}
	for _, p := range list {
		at, err := locate(target, p)
		if err != nil {
			return nil, nil, nil, err
		}
		c := &change{place: at}
		if err := c.load(); err != nil {
			return nil, nil, nil, err
		}
		base, had, err := start.read(p)
		if err != nil {
			return nil, nil, nil, err
		}
		theirs, err := readFile(child.Root, p)
		gone := errors.Is(err, fs.ErrNotExist)
		if err != nil && !gone {
			return nil, nil, nil, err
		}
		ours := lf(string(c.before))
		same := c.exists == had && ours == lf(base) // the lead has not touched it since
		switch {
		case gone && !c.exists, !gone && c.exists && ours == lf(string(theirs)):
			continue
		case gone && same:
			c.gone = true
		case gone || !c.exists && had: // one side deleted what the other changed
			left = append(left, p)
			continue
		case same && !c.exists:
			c.next = theirs
		case isBinary(theirs) || isBinary(c.before):
			if !same {
				left = append(left, p)
				continue
			}
			c.next = theirs
		case same:
			c.next = []byte(eol(lf(string(theirs)), string(c.before)))
		default:
			text, clash, err := s.mergeText(ours, lf(base), lf(string(theirs)))
			if err != nil {
				return nil, nil, nil, err
			}
			if c.next = []byte(eol(text, string(c.before))); clash {
				clashes = append(clashes, p)
			}
		}
		out = append(out, c)
	}
	return out, clashes, left, nil
}

func (s *Server) mergeText(ours, base, theirs string) (string, bool, error) {
	tmp, err := os.MkdirTemp(s.store().dir, "merge-")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(tmp)
	for name, text := range map[string]string{"ours": ours, "base": base, "theirs": theirs} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(text), 0o600); err != nil {
			return "", false, err
		}
	}
	out, err := gitCmd(tmp, "merge-file", "-p", "-L", "project", "-L", "start", "-L", "agent", "ours", "base", "theirs").Output()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() > 0 && ee.ExitCode() < 128 { // the number of clashes
		return string(out), true, nil
	}
	return string(out), false, err
}

// merged sums up a merge and removes the copy unless something is left in it.
func (rt *Runtime) merged(s, child *Session, list []*change, clashes, left []string) string {
	text := "nothing to merge"
	if len(list) > 0 {
		text = summary(s, list)
	}
	if len(clashes) > 0 {
		text += "\nBoth sides changed the same lines. Resolve the marks <<<<<<< ======= >>>>>>> in: " + strings.Join(clashes, ", ")
	}
	if len(left) > 0 {
		text += fmt.Sprintf("\nNot merged, because one side deleted the file or it is binary: %s. The agent's version is in %s", strings.Join(left, ", "), child.Root)
		return text
	}
	if err := rt.srv.unsplit(child.Job, child.Root); err != nil {
		text += "\nIts copy could not be removed: " + err.Error()
	}
	rt.tell(child, "merged", "")
	return text
}

func (s *Server) agentRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/sessions/{id}/agents", api(func(r *http.Request) (any, error) { return s.agents.staff(r.PathValue("id")), nil }))
	m.HandleFunc("POST /api/sessions/{id}/agents/{agent}/{op}", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Text string }](r)
		if err != nil {
			return nil, err
		}
		rt, lead := s.agents, r.PathValue("id")
		child, err := rt.helper(lead, r.PathValue("agent"))
		if err != nil {
			return nil, err
		}
		switch r.PathValue("op") {
		case "stop":
			rt.Cancel(child.ID)
			return nil, nil
		case "send":
			return nil, rt.steer(child.ID, note{"", in.Text}, false)
		case "discard":
			return nil, rt.discard(child)
		case "diff":
			sess, err := s.store().Load(lead)
			if err != nil {
				return nil, err
			}
			list, clashes, left, err := s.planMerge(sess, child)
			return map[string]any{"diff": previewOf(sess, list), "clashes": clashes, "left": left}, err
		case "merge":
			if rt.Running(child.ID) || rt.Running(lead) {
				return nil, errBusy
			}
			sess, err := s.store().Load(lead)
			if err != nil {
				return nil, err
			}
			list, clashes, left, err := s.planMerge(sess, child)
			if err != nil {
				return nil, err
			}
			if err := s.store().apply(lead, child.Job.Turn, list); err != nil {
				return nil, err
			}
			s.bus.Emit(lead, "diff", nil)
			return map[string]string{"text": rt.merged(sess, child, list, clashes, left)}, nil
		}
		return nil, errors.New("op must be stop, send, diff, merge or discard")
	}))
}

// ---- news for a session that is at work ----

// note is a text for a session: from the user when from is empty, else from whoever it names.
type note struct{ from, text string }

func (n note) String() string {
	if n.from == "" {
		return n.text
	}
	return "[" + n.from + "] " + n.text
}

func (rt *Runtime) post(sid string, n note) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.inbox[sid]) < 20 {
		n.text = clip(n.text, 16_000)
		rt.inbox[sid] = append(rt.inbox[sid], n)
	}
}

func (rt *Runtime) news(sid string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.inbox[sid]) > 0
}

// steer says something to a session: between two steps when it is at work, else as a new message. Unattended means
// that nobody will be there to approve what it does then.
func (rt *Runtime) steer(sid string, n note, unattended bool) error {
	if strings.TrimSpace(n.text) == "" {
		return errors.New("empty message")
	}
	s, err := rt.srv.store().Load(sid)
	if err != nil {
		return err
	}
	if rt.Running(sid) {
		rt.post(sid, n)
		rt.srv.bus.Emit(sid, "notice", map[string]string{"text": "Queued: " + clip(n.text, 200)})
		return nil
	}
	return rt.Send(sid, SendReq{Content: n.String(), Agent: s.lastAgent(), unattended: unattended})
}

// lastAgent reports whether the last message was one for the agent, with tools. A session without any is for the agent.
func (s *Session) lastAgent() bool {
	p := s.path(s.Head)
	return s.Job != nil || s.Ultra || len(p) == 0 || p[len(p)-1].Mode != "chat"
}
