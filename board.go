// The task board of a project. All its sessions and their agents see the same tasks, so they can share work out.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Card struct {
	ID      string `json:"id"`
	Text    string `json:"text"`
	Status  string `json:"status"` // todo, doing or done
	Note    string `json:"note,omitempty"`
	Owner   string `json:"owner,omitempty"` // the session that works on it
	By      string `json:"by,omitempty"`    // its title, or you
	Updated int64  `json:"updated"`
}

type boardFile struct {
	Schema int    `json:"schema"`
	Cards  []Card `json:"cards"`
}

const maxCards = 500

func (st *Store) boardPath() string { return filepath.Join(st.dir, "board.json") }

func (st *Store) board() ([]Card, error) {
	st.boardMu.Lock()
	defer st.boardMu.Unlock()
	var doc boardFile
	err := readDoc(st.boardPath(), &doc)
	return append([]Card{}, doc.Cards...), err
}

// hasTasks reports whether something is left to do on the board.
func (st *Store) hasTasks() bool {
	cards, _ := st.board()
	return slices.ContainsFunc(cards, func(c Card) bool { return c.Status != "done" })
}

// boardReq is one operation on the board: add, take, done, drop, edit or remove.
type boardReq struct {
	Op, ID, Text, Note string
}

// move changes the board for a session, or for the user when sid is empty.
func (rt *Runtime) move(sid, by string, in boardReq) ([]Card, error) {
	st := rt.srv.store()
	st.boardMu.Lock()
	defer st.boardMu.Unlock()
	var doc boardFile
	if err := readDoc(st.boardPath(), &doc); err != nil {
		return nil, err
	}
	in.Text, in.Note = redact(strings.TrimSpace(in.Text)), redact(strings.TrimSpace(in.Note))
	if len(in.Text) > 2000 || len(in.Note) > 4000 {
		return nil, errors.New("a task holds up to 2000 characters, a note up to 4000")
	}
	i := slices.IndexFunc(doc.Cards, func(c Card) bool { return c.ID == in.ID })
	if in.Op != "add" && i < 0 {
		return nil, fmt.Errorf("there is no task %q on the board", in.ID)
	}
	now := time.Now().Unix()
	switch in.Op {
	case "add":
		if in.Text == "" {
			return nil, errors.New("a task needs a text")
		}
		if len(doc.Cards) >= maxCards {
			if doc.Cards = slices.DeleteFunc(doc.Cards, func(c Card) bool { return c.Status == "done" }); len(doc.Cards) >= maxCards {
				return nil, fmt.Errorf("the board holds up to %d tasks", maxCards)
			}
		}
		doc.Cards = append(doc.Cards, Card{ID: randID(2), Text: in.Text, Status: "todo", Note: in.Note, Updated: now})
	case "remove":
		doc.Cards = slices.Delete(doc.Cards, i, i+1)
	case "take", "done", "drop", "edit":
		c := &doc.Cards[i]
		if sid != "" && c.Owner != "" && c.Owner != sid && c.Status == "doing" && rt.Running(c.Owner) {
			return nil, fmt.Errorf("%s works on this task", c.By)
		}
		c.Updated = now
		if in.Note != "" {
			c.Note = in.Note
		}
		switch in.Op {
		case "take":
			c.Status, c.Owner, c.By = "doing", sid, by
		case "done":
			c.Status, c.Owner, c.By = "done", sid, by
		case "drop":
			c.Status, c.Owner, c.By = "todo", "", ""
		case "edit":
			if in.Text == "" {
				return nil, errors.New("a task needs a text")
			}
			c.Text = in.Text
		}
	default:
		return nil, errors.New("op must be list, add, take, done, drop, edit or remove")
	}
	doc.Schema = schema
	b, err := json.MarshalIndent(doc, "", " ")
	if err == nil {
		err = writeAtomic(st.boardPath(), b, 0o600)
	}
	if err != nil {
		return nil, err
	}
	rt.srv.bus.Emit("", "board", doc.Cards)
	return doc.Cards, nil
}

// boardTool lets the model read and change the board. The answer is always the board as it is now.
func (r *run) boardTool(s *Session, a Args) (string, error) {
	var list []Card
	var err error
	if a.Op == "" || a.Op == "list" {
		list, err = r.rt.srv.store().board()
	} else {
		list, err = r.rt.move(s.ID, s.Title, boardReq{a.Op, a.ID, a.Text, a.Note})
	}
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "the board is empty", nil
	}
	var b strings.Builder
	for _, c := range list {
		fmt.Fprintf(&b, "%s [%s] %s", c.ID, c.Status, c.Text)
		if c.By != "" {
			b.WriteString(" (" + c.By + ")")
		}
		if c.Note != "" {
			b.WriteString(" - " + c.Note)
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}

func (s *Server) boardRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/board", api(func(r *http.Request) (any, error) { return s.store().board() }))
	m.HandleFunc("POST /api/board", api(func(r *http.Request) (any, error) {
		in, err := body[boardReq](r)
		if err != nil {
			return nil, err
		}
		return s.agents.move("", "you", in)
	}))
}
