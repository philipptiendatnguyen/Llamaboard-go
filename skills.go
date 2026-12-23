// Skills and slash commands: instructions in Markdown files that the user starts by name or the model loads itself.
package main

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

//go:embed skills
var skillFS embed.FS

type Skill struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Hint        string   `json:"hint,omitempty"` // what to write behind the name
	Path        string   `json:"path"`
	Source      string   `json:"source"` // project, user or built-in
	Auto        bool     `json:"auto"`   // the model may load it by itself
	Menu        bool     `json:"menu"`   // the user can start it
	Fork        bool     `json:"fork"`   // runs in a context of its own
	Tools       []string `json:"tools,omitempty"`
	Model       string   `json:"model,omitempty"`
	Tokens      int      `json:"tokens"` // ~4 chars per token
	Issues      []string `json:"issues,omitempty"`

	body string
	base string // the folder with the files that belong to it
}

// frontmatter reads the flat YAML head of a Markdown file. A list becomes its items with commas between.
func frontmatter(s string) (map[string]string, string) {
	out := map[string]string{}
	s = lf(s)
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return out, s
	}
	head, body, ok := strings.Cut(rest, "\n---")
	if !ok {
		return out, s
	}
	key := ""
	for _, l := range strings.Split(head, "\n") {
		item, listed := strings.CutPrefix(strings.TrimSpace(l), "- ")
		if k, v, ok := strings.Cut(l, ":"); ok && !strings.HasPrefix(l, " ") && !listed {
			key = strings.TrimSpace(k)
			out[key] = strings.Trim(strings.TrimSpace(v), `"'>|`)
		} else if key != "" && listed {
			out[key] = strings.TrimPrefix(out[key]+", "+strings.Trim(item, `"'`), ", ")
		} else if key != "" {
			out[key] = strings.TrimSpace(out[key] + " " + strings.TrimSpace(l))
		}
	}
	return out, strings.TrimPrefix(body, "\n")
}

// ownTools are the tools behind the names other assistants use in a skill's list.
var ownTools = map[string][]string{"bash": {"shell", "proc", "git", "pr"}, "read": {"read", "ls"}, "write": {"write"}, "edit": {"edit", "multi_edit", "patch", "replace_all", "move"},
	"multiedit": {"multi_edit"}, "glob": {"glob", "ls"}, "ls": {"ls"}, "grep": {"grep"}, "webfetch": {"web_fetch"}, "websearch": {"web_search"}, "task": {"task"}, "agent": {"task"}, "todowrite": {"todo"},
	"askuserquestion": {"ask_user"}, "skill": {"skill"}}

var (
	inBrackets = regexp.MustCompile(`\([^)]*\)`)
	argRef     = regexp.MustCompile(`\$ARGUMENTS\b|\$[1-9]\b|\$\{(?:CLAUDE_)?SKILL_DIR\}`)
)

func toolList(s string) (out []string) {
	for _, n := range strings.FieldsFunc(inBrackets.ReplaceAllString(s, ""), func(c rune) bool { return strings.ContainsRune(", []\"'", c) }) {
		names := ownTools[strings.ToLower(n)]
		if names == nil {
			names = []string{n}
		}
		for _, t := range names {
			if !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	return
}

func newSkill(name, where, source, text string, command bool) Skill {
	fm, body := frontmatter(text)
	off := func(key string) bool { return strings.EqualFold(fm[key], "false") }
	k := Skill{Name: cmp.Or(fm["name"], name), Description: fm["description"], Hint: fm["argument-hint"], Path: where, Source: source, Fork: fm["context"] == "fork",
		Tools: toolList(fm["allowed-tools"]), Model: fm["model"], Tokens: len(text) / 4, body: strings.TrimSpace(body)}
	k.Menu = !off("user-invocable") && !off("menu")
	k.Auto = !command && source != "built-in" && !strings.EqualFold(fm["disable-model-invocation"], "true") && !off("auto-invoke")
	if command {
		k.Name = name
	}
	if strings.HasPrefix(where, ".claude/") { // there the list says what needs no approval, not what is allowed
		k.Tools = nil
	}
	if k.Model == "inherit" {
		k.Model = ""
	}
	if fm["name"] == "" && !command {
		k.Issues = append(k.Issues, "no name in frontmatter")
	}
	if k.Description == "" && k.Auto {
		k.Issues = append(k.Issues, "no description: the model cannot know when to use it")
	}
	if len(k.Description) > 300 {
		k.Issues = append(k.Issues, "description over 300 chars costs context on every turn")
	}
	if k.Tokens > 2000 {
		k.Issues = append(k.Issues, "body over 2000 tokens")
	}
	return k
}

const (
	maxSkill  = 256 << 10
	maxSkills = 300
)

// loadSkills reads the project's skills and commands, the user's own and the built-in ones. The first of a name wins.
// Project files stay inside the project.
func loadSkills(home, root string) []Skill {
	var out []Skill
	seen := map[string]int{}
	add := func(k Skill) {
		if i, ok := seen[k.Name]; ok {
			out[i].Issues = append(out[i].Issues, "shadowed duplicate: "+k.Path)
			return
		}
		if len(out) < maxSkills {
			seen[k.Name] = len(out)
			out = append(out, k)
		}
	}
	from := func(base, sub, source string, commands bool) {
		r, err := os.OpenRoot(base)
		if err != nil {
			return
		}
		defer r.Close()
		fsys := r.FS()
		load := func(name, file string) {
			fi, err := fs.Stat(fsys, file)
			if err != nil || fi.IsDir() || fi.Size() > maxSkill {
				return
			}
			b, err := fs.ReadFile(fsys, file)
			if err != nil {
				return
			}
			where := file
			if source == "user" {
				where = filepath.ToSlash(filepath.Join(base, file))
			}
			k := newSkill(name, where, source, string(b), commands)
			if !commands {
				k.base = filepath.Join(base, filepath.FromSlash(path.Dir(file)))
			}
			add(k)
		}
		if !commands {
			dirs, _ := fs.ReadDir(fsys, sub)
			for _, d := range dirs {
				load(d.Name(), sub+"/"+d.Name()+"/SKILL.md")
			}
			return
		}
		fs.WalkDir(fsys, sub, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return fs.SkipDir
			}
			if name, ok := strings.CutSuffix(p, ".md"); ok && !d.IsDir() {
				load(strings.ReplaceAll(strings.TrimPrefix(name, sub+"/"), "/", ":"), p)
			}
			return nil
		})
	}
	from(root, ".llamaboard/skills", "project", false)
	from(root, ".llamaboard/commands", "project", true)
	from(root, ".etude/skills", "project", false)
	from(root, ".claude/skills", "project", false)
	from(root, ".claude/commands", "project", true)
	from(home, "skills", "user", false)
	from(home, "commands", "user", true)
	files, _ := fs.ReadDir(skillFS, "skills")
	for _, f := range files {
		b, _ := fs.ReadFile(skillFS, "skills/"+f.Name())
		add(newSkill(strings.TrimSuffix(f.Name(), ".md"), "built-in", "built-in", string(b), false))
	}
	slices.SortStableFunc(out, func(a, b Skill) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// fill puts the words behind the name into the instructions.
func (k Skill) fill(args string) string {
	args = strings.TrimSpace(args)
	words, used := strings.Fields(args), false
	out := argRef.ReplaceAllStringFunc(k.body, func(m string) string {
		if m[1] == '{' {
			return filepath.ToSlash(k.base)
		}
		used = true
		if m == "$ARGUMENTS" {
			return args
		}
		if i := int(m[1] - '1'); i < len(words) {
			return words[i]
		}
		return ""
	})
	if !used && args != "" {
		out += "\n\nThe user adds: " + args
	}
	return out
}

func findSkill(list []Skill, name string) (Skill, bool) {
	i := slices.IndexFunc(list, func(k Skill) bool { return strings.EqualFold(k.Name, name) })
	if i < 0 {
		return Skill{}, false
	}
	return list[i], true
}

// useSkill is the skill tool: instructions, a file beside them, or the result of a skill with its own context.
func (r *run) useSkill(ctx context.Context, s *Session, a Args) (string, error) {
	k, ok := findSkill(r.skills(s), a.Name)
	switch {
	case !ok:
		return "", fmt.Errorf("no skill %q", a.Name)
	case !k.Auto && r.skill != k.Name:
		return "", fmt.Errorf("the skill %s is only started by the user", k.Name)
	case a.Path != "":
		if k.base == "" {
			return "", errors.New("this skill has no other files")
		}
		f, err := openFile(k.base, a.Path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		text, _, err := page(f, 0, 0, maxSkill)
		return text, err
	case k.Fork && r.lead == "":
		return r.forkSkill(ctx, s, k, a.Args)
	}
	return k.fill(a.Args), nil
}

func (r *run) forkSkill(ctx context.Context, s *Session, k Skill, args string) (string, error) {
	tools := slices.Clone(k.Tools)
	if k.base != "" && len(tools) > 0 {
		tools = append(tools, "skill")
	}
	if len(tools) == 0 {
		for _, t := range r.offer(s) {
			tools = append(tools, t.Function.Name)
		}
	}
	return r.subagent(ctx, s, Args{Prompt: k.fill(args), Description: k.Name, Tools: tools, skill: k.Name})
}

// skills are read once per run.
func (r *run) skills(s *Session) []Skill {
	if r.found == nil {
		r.found = append([]Skill{}, loadSkills(r.rt.srv.home, s.source())...)
	}
	return r.found
}

// slash looks for "/name text" at the start of a message and attaches the instructions behind the name.
func (rt *Runtime) slash(ctx context.Context, s *Session, in *SendReq) error {
	rest, ok := strings.CutPrefix(in.Content, "/")
	if !ok {
		return nil
	}
	name, args := rest, ""
	if i := strings.IndexAny(rest, " \t\r\n"); i >= 0 {
		name, args = rest[:i], strings.TrimSpace(rest[i:])
	}
	k, ok := findSkill(loadSkills(rt.srv.home, s.Root), name)
	text := ""
	switch {
	case ok && k.Menu:
		text = k.fill(args)
	case strings.HasPrefix(name, mcpPrefix):
		server, prompt := rt.srv.mcp.promptNamed(name)
		if server == "" {
			return fmt.Errorf("there is no prompt /%s at the moment", name)
		}
		var err error
		if text, err = rt.srv.mcp.prompt(ctx, server, prompt, nil, args); err != nil {
			return err
		}
		k = Skill{Name: name}
	default:
		return nil // a path, or a word that only looks like a command
	}
	in.Agent, in.skill, in.args = true, &k, args
	if !k.Fork { // what runs in a context of its own does not fill this one
		in.Attachments = append(slices.Clone(in.Attachments), Attachment{Type: "text", Name: "/" + k.Name, Data: "Carry out these instructions:\n" + text})
	}
	if k.Name == modePlan { // also when a project brings its own /plan
		s.Mode = modePlan
		if err := rt.srv.store().Update(s.ID, func(m *Meta) { m.Mode = modePlan }); err != nil {
			return err
		}
		rt.srv.bus.Emit(s.ID, "meta", nil)
	}
	return nil
}

// aimSkill lets a skill name the model that carries it out. A name that no server knows is passed over.
func (r *run) aimSkill(k *Skill) {
	if k.Model == "" {
		return
	}
	id, model, err := r.rt.srv.eps.pick(k.Model)
	if err == nil && id == "" {
		id = r.choice.Endpoint
		up, e := r.rt.srv.eps.get(id)
		if err = e; err == nil && find(up.known().Models, model).ID == "" {
			err = errors.New("unknown model")
		}
	}
	if err != nil {
		r.notice("The skill asks for the model " + k.Model + ", which is not set up here. The chat's model answers.")
		return
	}
	r.choice.Endpoint, r.choice.Model = id, model
}

func (m *MCP) promptNamed(id string) (server, prompt string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, x := range m.live {
		for _, p := range x.prompts {
			if toolID(x.name, p.Name) == id {
				return x.name, p.Name
			}
		}
	}
	return "", ""
}

func (s *Server) skillRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/skills", api(func(r *http.Request) (any, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		list := loadSkills(s.home, root)
		s.mcp.mu.RLock()
		defer s.mcp.mu.RUnlock()
		for _, x := range s.mcp.live {
			for _, p := range x.prompts {
				hint := []string{}
				for _, a := range p.Arguments {
					hint = append(hint, "["+a.Name+"]")
				}
				list = append(list, Skill{Name: toolID(x.name, p.Name), Description: p.Description, Hint: strings.Join(hint, " "), Source: "mcp", Menu: true})
			}
		}
		return list, nil
	}))
}
