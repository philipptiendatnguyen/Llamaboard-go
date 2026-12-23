// One tool call: work out what it would do, put that to the gate, ask the user where needed, then do it.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// consult puts a question to the user. In a run nobody watches the answer is no.
func (r *run) consult(ctx context.Context, kind string, data map[string]any) (Reply, error) {
	if r.in.unattended {
		return Reply{Text: "Nobody is there to answer. Decide yourself and say what you assumed."}, nil
	}
	if r.lead != "" {
		data["from"], data["agent"] = r.sid, r.name
	}
	return r.rt.wait(ctx, r.boss(), kind, data)
}

var errDenied = errors.New("the user denied this call")

func (r *run) denied() error {
	if r.in.unattended {
		return errors.New("this needs the user's approval, and nobody is there to give it; do without it")
	}
	return errDenied
}

// reach makes sure that the session may use a path. One outside its folders is put to the user, who then opens the
// folder it lies in for the whole session.
func (r *run) reach(ctx context.Context, s *Session, p string) error {
	_, err := locate(s, p)
	var o *outside
	if !errors.As(err, &o) {
		return err
	}
	if isSealed(o.path) || ownFile(r.rt.srv.home, o.path) {
		return errors.New("denied: this place is protected")
	}
	if s.Mode == modeRestricted {
		return err
	}
	dir := o.path
	for {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	args, _ := json.Marshal(map[string]string{"path": o.path})
	rep, err := r.consult(ctx, "approval", map[string]any{"tool": "access", "args": string(args), "dir": dir, "once": true,
		"why": "The path is outside the workspace. Allowing it opens the folder " + dir + " for this session."})
	if err != nil {
		return errors.New("cancelled by user")
	}
	if !rep.Allow {
		return fmt.Errorf("%w: %s is outside the workspace", r.denied(), p)
	}
	if err := r.rt.srv.grant(r.sid, dir); err != nil {
		return err
	}
	now, err := r.rt.srv.store().Load(r.sid)
	if err != nil {
		return err
	}
	s.Dirs = now.Dirs
	r.rt.srv.bus.Emit(r.sid, "meta", nil)
	_, err = locate(s, p)
	return err
}

// deed is a call that has been worked out but not carried out.
type deed struct {
	gate   string    // the name the gate judges: a git command that only looks is not the same as a push
	at     place     // what a reading tool looks at
	files  []*change // what an edit does
	cmd    string    // the text of a command
	argv   []string
	answer string        // the result, when nothing has to be done
	why    string        // a reason to ask in any mode
	then   func() string // what is left to do once the files are changed, and the result
}

var (
	fileTools = map[string]bool{"write": true, "edit": true, "multi_edit": true, "patch": true, "replace_all": true, "move": true, "delete": true}
	lookTools = map[string]bool{"read": true, "ls": true, "glob": true, "grep": true}
)

func (r *run) work(ctx context.Context, s *Session, name string, a Args) (d deed, err error) {
	d.gate = name
	switch {
	case name == "read" && strings.HasPrefix(a.Path, spillPre):
	case lookTools[name]:
		if name != "read" {
			a.Path = orDot(a.Path)
		}
		if err = r.reach(ctx, s, a.Path); err == nil {
			d.at, err = locate(s, a.Path)
		}
	case fileTools[name]:
		paths := []string{a.Path}
		switch name {
		case "patch":
			files, err := splitPatch(a.Patch)
			if err != nil {
				return d, err
			}
			paths = nil
			for _, f := range files {
				paths = append(paths, f.path)
			}
		case "replace_all":
			paths[0] = orDot(a.Path)
		case "move":
			paths = append(paths, a.To)
		}
		for _, p := range paths {
			if err = r.reach(ctx, s, p); err != nil {
				return d, err
			}
		}
		d.files, err = planFiles(ctx, r.rt.srv.cfg, s, name, a)
	case name == "shell":
		d.cmd = a.Command
	case name == "proc" && !a.Kill:
		d.gate = "read"
	case name == "git":
		args, e := splitArgs(a.Args)
		if len(args) > 0 && args[0] == "git" {
			args = args[1:]
		}
		if err = e; err == nil && len(args) == 0 {
			err = errors.New("args is empty; try status")
		}
		if err != nil {
			return d, err
		}
		d.cmd, d.argv = "git "+strings.Join(args, " "), gitJob(s.Root, args)
		if gitLooks(r.rt.srv.cfg, args) {
			d.gate = "git_read"
		}
	case name == "pr":
		if d.argv, d.answer, err = prCommand(s.Root, a); d.argv != nil {
			d.cmd = strings.Join(d.argv, " ")
		}
		if d.argv == nil || d.argv[0] == "git" { // an explanation, or a comparison of two branches
			d.gate = "git_read"
		}
	case name == "web_fetch":
		d.why = webRisk(a.URL)
	case name == "browser" && a.Op != "tabs" && a.Op != "":
		t, err := r.rt.srv.browser.find(ctx, r.rt.srv.doors.settings().Browser, a.ID)
		if err != nil {
			return d, err
		}
		if a.Op == "eval" {
			d.why = "it runs code in a page of your browser: " + clip(t.URL, 200)
		} else if !t.local() { // you may be signed in there
			d.why = "it looks into a page of your browser that is not from this computer: " + clip(t.URL, 200)
		}
	case name == "agents" && a.Op == "merge":
		child, err := r.rt.helper(s.ID, a.ID)
		if err != nil {
			return d, err
		}
		if r.rt.Running(child.ID) {
			return d, errors.New("this agent is still working; wait for it")
		}
		list, clashes, left, err := r.rt.srv.planMerge(s, child)
		d.gate, d.files, d.then = "patch", list, func() string { return r.rt.merged(s, child, list, clashes, left) }
		return d, err
	case name == "agents" && a.Op == "discard":
		d.why = "it drops what this agent changed"
	}
	return d, err
}

// judge applies the rules to a call. With Ask, a reason means that this call needs an answer of its own.
func (r *run) judge(ctx context.Context, s *Session, name, args string, d deed) (Decision, string) {
	cfg, home := r.rt.srv.cfg, r.rt.srv.home
	places := []place{}
	if d.at.root != "" {
		places = append(places, d.at)
	}
	for _, c := range d.files {
		places = append(places, c.place)
	}
	var paths []string
	for _, p := range places {
		if isSealed(p.abs()) || ownFile(home, p.abs()) {
			return Deny, "this place is protected: " + p.show(s)
		}
		if len(d.files) > 0 && (inGit(p.rel) || inGit(p.given)) { // git runs commands that its own files name
			return Deny, "git's own files are protected: " + p.show(s)
		}
		if len(d.files) > 0 && namesHooks(p.rel) {
			d.why = "it changes the hooks of this project: " + p.show(s)
		}
		if paths = append(paths, p.rel); p.given != p.rel {
			paths = append(paths, p.given)
		}
	}
	decision, why := decide(cfg, s.Mode, d.gate, paths, d.cmd)
	if d.why != "" && decision != Deny && why == "" {
		decision, why = Ask, d.why
	}
	if p := ""; d.cmd != "" && decision != Deny && why == "" {
		if p = strays(d.cmd, s.roots()); p != "" && s.Mode == modeRestricted {
			return Deny, "it reaches outside the workspace: " + p
		} else if p != "" {
			decision, why = Ask, "it reaches outside the workspace: "+p
		}
	}
	if strings.HasPrefix(name, mcpPrefix) {
		switch rule, look := r.rt.srv.mcp.rule(name); {
		case rule == "ask" && decision == Allow:
			decision, why = Ask, "you set this tool to ask every time"
		case rule == "allow" && (decision == Ask && why == "" || s.Mode == modePlan && look):
			return Allow, ""
		}
	}
	if decision == Allow && s.Mode == modeAuto && !readOnly[d.gate] {
		if why = r.screen(ctx, s, name, args); why != "" {
			decision = Ask
		}
	}
	return decision, why
}

// call runs the permission gate, hooks and the tool. Errors become tool results for the model.
func (r *run) call(ctx context.Context, s *Session, c ToolCall) *Msg {
	rt, st, cfg := r.rt, r.rt.srv.store(), r.rt.srv.cfg
	out := &Msg{}
	fail := func(err error) *Msg { out.Content = redact("error: " + err.Error()); return out }
	if ctx.Err() != nil {
		return fail(errors.New("cancelled by user"))
	}
	c, err := fixCall(r.offer(s), c)
	if err != nil {
		return fail(err)
	}
	name := c.Function.Name
	var a Args
	if err := json.Unmarshal([]byte(c.Function.Arguments), &a); err != nil && !strings.HasPrefix(name, "mcp__") {
		return fail(fmt.Errorf("the arguments do not fit: %w", err))
	}
	d, err := r.work(ctx, s, name, a)
	if err != nil {
		return fail(err)
	}
	decision, why := r.judge(ctx, s, name, c.Function.Arguments, d)
	if decision == Deny {
		return fail(errors.New("denied: " + why))
	}
	input := map[string]any{"tool_input": json.RawMessage(c.Function.Arguments)}
	hooked := rt.hook(ctx, onTool, name, s, input)
	if hooked.Block != "" {
		return fail(errors.New("blocked by a PreToolUse hook: " + hooked.Block))
	}
	if hooked.Ask != "" && why == "" {
		decision, why = Ask, hooked.Ask
	}
	preview := previewOf(s, d.files)
	rt.mu.Lock()
	approved := rt.always[r.boss()+" "+name]
	rt.mu.Unlock()
	if decision == Ask && (why != "" || !approved) {
		rep, err := r.consult(ctx, "approval", map[string]any{"tool": name, "args": redact(c.Function.Arguments), "diff": preview, "why": why, "once": why != ""})
		if err != nil {
			return fail(errors.New("cancelled by user"))
		}
		if !rep.Allow {
			return fail(r.denied())
		}
		if rep.Always && why == "" {
			rt.mu.Lock()
			rt.always[r.boss()+" "+name] = true
			rt.mu.Unlock()
		}
	}
	if d.gate != "git_read" && commits.MatchString(d.cmd) {
		if v := rt.hook(ctx, onCommit, name, s, input); v.Block != "" {
			return fail(errors.New("a PreCommit hook stopped the commit: " + v.Block))
		}
	}
	rt.srv.bus.Emit(r.sid, "tool", map[string]any{"id": c.ID, "name": name, "args": redact(clip(c.Function.Arguments, 200))})
	text, long := "", ""                            // long names the complete output when it was too much
	most := min(64<<10, max(2000, r.info.budget())) // about 1/4 of the context
	command := func(j job) error {
		j.sid, j.dir, j.keep, j.emit = r.sid, s.Root, st, rt.srv.terminal(r.sid)
		j.emit("$ " + d.cmd + "\n")
		if a.Background {
			id, err := rt.procs.Start(j)
			text = "started background process " + id + "; look at it with proc"
			return err
		}
		limit := time.Duration(a.Timeout) * time.Second
		if limit <= 0 {
			limit = 2 * time.Minute
		}
		run := func() (err error) {
			text, long, err = rt.procs.Run(ctx, j, min(limit, 30*time.Minute))
			if text = plain(text); err == nil && strings.TrimSpace(text) == "" {
				text = "(no output)"
			}
			return err
		}
		if readOnly[d.gate] {
			return run()
		}
		defer func() { sid, _ := r.owner(s); rt.srv.bus.Emit(sid, "diff", nil) }()
		return r.watched(ctx, s, out, run)
	}
	edit := func() error {
		sid, turn := r.owner(s)
		if err := st.apply(sid, turn, d.files); err != nil {
			return err
		}
		out.Diff = preview
		rt.srv.bus.Emit(sid, "diff", nil)
		return nil
	}
	switch name {
	case "read":
		text, err = r.readPage(d.at, a, most)
	case "ls":
		text, err = tree(d.at, a.Depth)
	case "glob":
		text, err = globFiles(ctx, cfg, s, d.at, a.Pattern)
	case "grep":
		text, err = grepFiles(ctx, cfg, s, d.at, a.Pattern, a.Include)
	case "write", "edit", "multi_edit", "patch", "replace_all", "move", "delete":
		if err = edit(); err == nil {
			text = summary(s, d.files)
		}
	case "shell":
		err = command(job{command: a.Command, shell: a.Shell, env: cleanEnv(cfg)})
	case "git", "pr":
		if text = d.answer; d.argv != nil {
			env := cleanEnv(cfg)
			if name == "pr" { // gh and glab may sign in with a token from the environment
				env = cleanEnv(nil)
			}
			err = command(job{argv: d.argv, env: append(env, "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=:", "GH_PROMPT_DISABLED=1")})
		}
	case "proc":
		text, err = r.process(a)
	case "web_fetch":
		text, err = webFetch(ctx, a.URL)
	case "web_search":
		text, err = rt.srv.webSearch(ctx, a.Query)
	case "browser":
		text, err = rt.srv.browse(ctx, a)
	case "todo":
		if err = rt.setTodos(r.sid, a.Todos); err == nil {
			text = "ok"
		}
	case "plan":
		if err = rt.setPlan(r.sid, a.Text); err == nil {
			text = "The plan is saved. The user can edit it and decides when it is carried out. Sum it up in a sentence or two and stop."
		}
	case "ask_user":
		var rep Reply
		rep, err = r.consult(ctx, "ask", map[string]any{"question": a.Question, "options": a.Options})
		text = rep.Text
	case "tool_search":
		text, err = searchTools(r.offer(s), a.Query)
	case "recall":
		text, err = st.recall(ctx, a.Query, r.sid)
	case "remember":
		if err = st.addNote(clip(a.Note, 1900), false); err == nil {
			text = "saved"
		}
	case "skill":
		text, err = r.useSkill(ctx, s, a)
	case "task":
		text, err = r.subagent(ctx, s, a)
	case "agents":
		if d.then == nil {
			text, err = r.manage(ctx, s, a)
		} else if err = edit(); err == nil {
			text = d.then()
		}
	case "board":
		text, err = r.boardTool(s, a)
	default:
		text, out.Attachments, err = rt.srv.mcp.Call(ctx, name, json.RawMessage(c.Function.Arguments))
	}
	if err != nil {
		text += "\nerror: " + err.Error()
	}
	if text = redact(text); name != "read" {
		text, _ = st.shorten(text, long, most)
	}
	out.Content = text
	input["tool_response"] = out.Content
	for _, note := range []string{hooked.Note, rt.hook(ctx, onResult, name, s, input).Note} {
		if note != "" {
			out.Content += "\n\n[hook]\n" + note
		}
	}
	return out
}

// summary tells the model what an edit did.
func summary(s *Session, list []*change) string {
	parts := []string{}
	for _, c := range list[:min(len(list), 30)] {
		verb := " updated"
		switch {
		case c.gone:
			verb = " deleted"
		case !c.exists:
			verb = " created"
		}
		parts = append(parts, c.show(s)+verb)
	}
	if n := len(list) - len(parts); n > 0 {
		parts = append(parts, fmt.Sprintf("%d more", n))
	}
	return "ok: " + strings.Join(parts, ", ")
}

// readPage reads part of a file, or of an output that was too long to show.
func (r *run) readPage(at place, a Args, most int) (string, error) {
	var f *os.File
	var err error
	if id, ok := strings.CutPrefix(a.Path, spillPre); ok {
		f, err = r.rt.srv.store().openSpill(id)
	} else {
		f, err = openFile(at.root, at.rel)
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	text, next, err := page(f, a.Offset, a.Limit, most)
	if next > 0 {
		text += fmt.Sprintf("[more follows: read again with offset=%d]\n", next)
	}
	return text, err
}

// process lists, reads or ends what this session started in the background.
func (r *run) process(a Args) (string, error) {
	procs := &r.rt.procs
	if a.ID == "" {
		var b strings.Builder
		for _, p := range procs.List(r.sid) {
			fmt.Fprintf(&b, "%s  %s  %ds  %s\n", p["id"], p["outcome"], p["seconds"], p["command"])
		}
		if b.Len() == 0 {
			return "no processes", nil
		}
		return b.String(), nil
	}
	p, err := procs.get(a.ID)
	if err != nil || p.sid != r.sid {
		return "", fmt.Errorf("no process %q in this session", a.ID)
	}
	if a.Kill {
		if err := procs.Kill(a.ID); err != nil {
			return "", err
		}
		select {
		case <-p.finished:
		case <-time.After(3 * time.Second):
		}
	}
	return "[" + p.outcome() + "]\n" + plain(p.out.String()), nil
}

// setPlan stores the plan document of a session.
func (rt *Runtime) setPlan(sid, text string) error {
	if text = strings.TrimSpace(text); len(text) > 64<<10 {
		return errors.New("a plan holds up to 64 KB")
	}
	text = redact(text)
	if err := rt.srv.store().append(sid, rec{T: "plan", ID: text}); err != nil {
		return err
	}
	rt.srv.bus.Emit(sid, "plan", text)
	return nil
}
