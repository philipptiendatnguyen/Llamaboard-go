// What a project tells the model: instruction files along the way to the project, and what earlier sessions noted.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// instructionNames are read in every folder, in this order.
var instructionNames = []string{"LLAMABOARD.md", "AGENTS.md", "CLAUDE.md"}

// Instruction is one file that is part of the instructions.
type Instruction struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Scope  string `json:"scope"` // user, parent or project
	Text   string `json:"text"`
	Tokens int    `json:"tokens"`         // ~4 bytes per token
	Same   string `json:"same,omitempty"` // a file read earlier says the same, so this one is left out
}

// repoTop is the folder the repository around a folder starts in, or the folder itself.
func repoTop(root string) string {
	for dir, i := root, 0; i < 16; i++ {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			break
		}
		dir = up
	}
	return root
}

// instructions reads the user's own file, then every folder from the top of the repository down to the project.
// What comes later is more specific and wins.
func instructions(home, root string) (out []Instruction) {
	dirs := []string{root}
	for top := repoTop(root); dirs[0] != top; {
		dirs = append([]string{filepath.Dir(dirs[0])}, dirs...)
	}
	seen := map[string]string{}
	for i, dir := range append([]string{home}, dirs...) {
		scope := "parent"
		if i == 0 {
			scope = "user"
		} else if dir == root {
			scope = "project"
		}
		for _, n := range instructionNames {
			b, err := readFile(dir, n)
			text := strings.TrimSpace(string(b))
			if err != nil || text == "" || isBinary(b) {
				continue
			}
			x := Instruction{Name: n, Path: filepath.ToSlash(filepath.Join(dir, n)), Scope: scope, Text: text, Tokens: len(text) / 4, Same: seen[sha([]byte(text))]}
			if x.Same == "" {
				seen[sha([]byte(text))] = x.Path
			}
			out = append(out, x)
		}
	}
	return
}

// Memory is what the model gets of all this: the instructions, then the project's notes.
func (rt *Runtime) Memory(root string) string { return rt.guidance(root) + rt.noted() }

func (rt *Runtime) guidance(root string) string {
	var b strings.Builder
	for _, x := range instructions(rt.srv.home, root) {
		if x.Same == "" {
			fmt.Fprintf(&b, "## %s (%s)\n%s\n", x.Name, x.Scope, x.Text)
		}
	}
	return redact(b.String())
}

func (rt *Runtime) noted() string {
	b, _ := os.ReadFile(rt.srv.store().MemoryPath())
	if len(b) == 0 {
		return ""
	}
	return redact("## MEMORY.md\n" + string(b) + "\n")
}

func (s *Server) instructionRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/instructions", api(func(r *http.Request) (any, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"files": append([]Instruction{}, instructions(s.home, root)...), "names": instructionNames}, nil
	}))
	m.HandleFunc("PUT /api/instructions", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ S, Scope, Name, Text string }](r)
		if err != nil {
			return nil, err
		}
		root, err := s.sessionRoot(in.S)
		if err != nil {
			return nil, err
		}
		if in.Scope == "user" {
			root = s.home
		} else if in.Scope != "project" {
			return nil, errors.New("only the project's and your own instructions can be edited here")
		}
		if !slices.Contains(instructionNames, in.Name) || len(in.Text) > 256<<10 {
			return nil, errors.New("this must be one of " + strings.Join(instructionNames, ", ") + ", with up to 256 KB")
		}
		if old, err := readFile(root, in.Name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		} else if strings.Contains(string(old), "\r\n") {
			in.Text = strings.ReplaceAll(lf(in.Text), "\n", "\r\n")
		}
		return nil, writeFile(root, in.Name, []byte(in.Text))
	}))
}

// recall looks through the notes and the earlier sessions of a project.
func (st *Store) recall(ctx context.Context, query, sid string) (string, error) {
	terms := []string{}
	for _, w := range strings.Fields(strings.ToLower(query)) {
		if w = strings.Trim(w, `.,;:!?"'()`); len(w) > 2 && !slices.Contains(terms, w) {
			terms = append(terms, w)
		}
	}
	if len(terms) == 0 {
		return "", errors.New("the query needs a word of three letters or more")
	}
	type found struct {
		text  string
		score int
	}
	var all []found
	add := func(text, line string) {
		n := 0
		for _, w := range terms {
			if strings.Contains(strings.ToLower(text), w) {
				n++
			}
		}
		if n > 0 && !slices.ContainsFunc(all, func(f found) bool { return f.text == line }) {
			all = append(all, found{line, n})
		}
	}
	for _, n := range st.notes() {
		add(n.Text, "- note: "+n.Text)
	}
	hits, err := st.Search(ctx, query)
	if err != nil {
		return "", err
	}
	slices.SortFunc(terms, func(a, b string) int { return cmp.Compare(len(b), len(a)) }) // long words say more
	for _, w := range terms[:min(len(terms), 4)] {
		if len(terms) > 1 && len(all) < 20 {
			more, err := st.Search(ctx, w)
			if err != nil {
				return "", err
			}
			hits = append(hits, more...)
		}
	}
	for _, h := range hits {
		if h.ID != sid { // this session is in the context already, or in its ledger
			add(h.Text, fmt.Sprintf("- %q, %s: %s", h.Title, h.Role, h.Text))
		}
	}
	if len(all) == 0 {
		return "nothing found", nil
	}
	slices.SortStableFunc(all, func(a, b found) int { return b.score - a.score })
	var b strings.Builder
	for _, f := range all[:min(len(all), 12)] {
		b.WriteString(f.text + "\n")
	}
	return b.String(), nil
}
