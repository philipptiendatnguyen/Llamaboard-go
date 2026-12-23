// The checkup behind /doctor: what works on this computer, what does not, and what to do about it.
package main

import (
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
)

// Finding is one line of the checkup. State is ok, warn or fail, or off for something that is only not set up.
type Finding struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Text  string `json:"text"`
}

func (s *Server) doctor(root string) (out []Finding) {
	add := func(name, state, format string, args ...any) {
		out = append(out, Finding{name, state, redact(fmt.Sprintf(format, args...))})
	}
	up := s.up()
	info, err := up.Recent()
	switch {
	case err != nil:
		add("Model server", "fail", "%s does not answer: %v", up.ep.Name, err)
	case info.NCtx > 0 && info.NCtx < 8192:
		add("Model server", "warn", "%s has a context of %d tokens. Agents need 8192 or more; start the server with a larger one.", up.ep.Name, info.NCtx)
	default:
		add("Model server", "ok", "%s answers.", up.ep.Name)
	}
	if err == nil && info.Tools != nil && !*info.Tools {
		add("Tool calls", "warn", "%s has no native tool calls. Tools are described in words, which works less reliably.", shortModel(info.Model))
	}

	for _, p := range []struct{ name, what, without string }{
		{"git", "warn", "Changes, commits and worktrees need it."},
		{"rg", "off", "Search works without ripgrep, but slower."},
	} {
		if _, err := exec.LookPath(p.name); err != nil {
			add(p.name, p.what, "Not installed. %s", p.without)
		} else {
			add(p.name, "ok", "Installed.")
		}
	}
	host := []string{}
	for _, n := range []string{"gh", "glab"} {
		if _, err := exec.LookPath(n); err == nil {
			host = append(host, n)
		}
	}
	if len(host) == 0 {
		add("Pull requests", "off", "Neither gh nor glab is installed. Reviews compare branches with git instead.")
	} else {
		add("Pull requests", "ok", "%s is installed.", strings.Join(host, " and "))
	}
	if c, err := shellCmd("", "exit 0"); err != nil {
		add("Shell", "fail", "%v", err)
	} else {
		add("Shell", "ok", "%s", c.Path)
	}

	v := s.vault.status()
	switch {
	case v["locked"] == true:
		add("Keys", "fail", "The key file is locked. Enter its passphrase in the settings.")
	default:
		add("Keys", "ok", "Stored in %v.", v["name"])
	}
	if s.searcher().engine == "" {
		add("Web search", "off", "No search engine is set up.")
	} else {
		add("Web search", "ok", "%s", s.searcher().engine)
	}

	files := s.hookFiles(root)
	for _, f := range files {
		switch {
		case f.Error != "":
			add("Hooks", "fail", "%s cannot be read: %s", f.Path, f.Error)
		case !f.Trusted:
			add("Hooks", "warn", "%s does not run until you allow it.", f.Path)
		default:
			add("Hooks", "ok", "%s runs.", f.Path)
		}
	}
	s.mcp.mu.RLock()
	for _, x := range s.mcp.live {
		switch x.state {
		case mcpFailed:
			add("MCP "+x.name, "fail", "%s", x.err)
		case mcpReady:
			add("MCP "+x.name, "ok", "%d tools, %d ms.", len(x.tools), x.ms)
		default:
			add("MCP "+x.name, "off", "%s", x.state)
		}
	}
	s.mcp.mu.RUnlock()
	for _, k := range loadSkills(s.home, root) {
		if len(k.Issues) > 0 {
			add("Skill "+k.Name, "warn", "%s", strings.Join(k.Issues, "; "))
		}
	}
	total := 0
	for _, f := range instructions(s.home, root) {
		if f.Same == "" {
			total += f.Tokens
		}
	}
	if n := info.budget(); err == nil && total > n/8 {
		add("Instructions", "warn", "The instruction files take about %d tokens of a context of %d. Only the first eighth is sent.", total, n)
	}
	rank := []string{"fail", "warn", "ok", "off"}
	slices.SortStableFunc(out, func(a, b Finding) int { return slices.Index(rank, a.State) - slices.Index(rank, b.State) })
	return
}

func (s *Server) doctorRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/doctor", api(func(r *http.Request) (any, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		return s.doctor(root), nil
	}))
}
