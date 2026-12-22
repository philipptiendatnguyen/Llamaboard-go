// Project memory: MEMORY.md, one note per line. Pinned notes reach every chat of the project, the others only
// agents and searches.
package main

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Note is one list item of the project memory.
type Note struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Pin  bool   `json:"pin"`
}

var noteLine = regexp.MustCompile(`^\s*[-*]\s+(\[pin\]\s+)?(\S.*)$`)

func parseNote(line string) (Note, bool) {
	m := noteLine.FindStringSubmatch(strings.TrimRight(line, " \t\r"))
	if m == nil {
		return Note{}, false
	}
	return Note{ID: sha([]byte(m[0]))[:12], Text: m[2], Pin: m[1] != ""}, true
}

func (n Note) line() string {
	if n.Pin {
		return "- [pin] " + n.Text
	}
	return "- " + n.Text
}

func (st *Store) notes() []Note {
	b, _ := os.ReadFile(st.MemoryPath())
	out := []Note{}
	for _, l := range strings.Split(string(b), "\n") {
		if n, ok := parseNote(l); ok {
			n.Text = redact(n.Text)
			out = append(out, n)
		}
	}
	return out
}

func (st *Store) pinnedNotes() (out []string) {
	for _, n := range st.notes() {
		if n.Pin {
			out = append(out, n.Text)
		}
	}
	return
}

// editMemory rewrites MEMORY.md in one step, so a note saved by a running agent is not lost.
func (st *Store) editMemory(f func(lines []string) ([]string, error)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	b, err := os.ReadFile(st.MemoryPath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var ls []string
	if text := strings.TrimRight(lf(string(b)), "\n"); text != "" {
		ls = strings.Split(text, "\n")
	}
	if ls, err = f(ls); err != nil {
		return err
	}
	return writeAtomic(st.MemoryPath(), []byte(strings.Join(ls, "\n")+"\n"), 0o600)
}

func (st *Store) addNote(text string, pin bool) error {
	n := Note{Text: redact(strings.Join(strings.Fields(text), " ")), Pin: pin}
	if n.Text == "" || len(n.Text) > 2000 {
		return errors.New("a note needs 1 to 2000 characters")
	}
	return st.editMemory(func(ls []string) ([]string, error) { return append(ls, n.line()), nil })
}

// changeNote edits one note in place; empty text removes it.
func (st *Store) changeNote(id, text string, pin bool) error {
	text = redact(strings.Join(strings.Fields(text), " "))
	return st.editMemory(func(ls []string) ([]string, error) {
		i := slices.IndexFunc(ls, func(l string) bool { n, ok := parseNote(l); return ok && n.ID == id })
		if i < 0 {
			return nil, errors.New("this note has changed in the meantime; reload the list")
		}
		if text == "" {
			return slices.Delete(ls, i, i+1), nil
		}
		ls[i] = Note{Text: text, Pin: pin}.line()
		return ls, nil
	})
}

// resetMemory moves the file aside, so a reset can be undone by hand.
func (st *Store) resetMemory() error {
	st.mu.Lock()
	defer st.mu.Unlock()
	err := os.Rename(st.MemoryPath(), filepath.Join(st.dir, "MEMORY-"+time.Now().Format("20060102-150405")+".md"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Server) noteRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/notes", api(func(r *http.Request) (any, error) {
		metas, err := s.store().List()
		if err != nil {
			return nil, err
		}
		facts := []map[string]any{}
		for _, x := range metas {
			for _, f := range x.facts {
				facts = append(facts, map[string]any{"session": x.ID, "title": x.Title, "kind": f.Kind, "text": f.Text})
			}
		}
		return map[string]any{"notes": s.store().notes(), "facts": facts}, nil
	}))
	m.HandleFunc("POST /api/notes", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			Op, ID, Text string
			Pin          bool
		}](r)
		if err != nil {
			return nil, err
		}
		switch in.Op {
		case "add":
			return nil, s.store().addNote(in.Text, in.Pin)
		case "edit":
			if strings.TrimSpace(in.Text) == "" {
				return nil, errors.New("a note needs some text")
			}
			return nil, s.store().changeNote(in.ID, in.Text, in.Pin)
		case "delete":
			return nil, s.store().changeNote(in.ID, "", false)
		case "reset":
			return nil, s.store().resetMemory()
		}
		return nil, errors.New("op must be add, edit, delete or reset")
	}))
}
