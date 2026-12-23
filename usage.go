// Token totals per server and model, for this run of the app and for all time.
package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type usageRow struct {
	Endpoint string  `json:"endpoint"`
	Name     string  `json:"name"`
	Model    string  `json:"model"`
	Requests int     `json:"requests"`
	Prompt   int64   `json:"prompt"` // evaluated, cached tokens excluded
	Cached   int64   `json:"cached"`
	Gen      int64   `json:"gen"`
	GenSec   float64 `json:"gen_sec"` // Gen / GenSec is the average speed
	Cost     float64 `json:"cost,omitempty"`
	Last     int64   `json:"last"`
}

// usageBook owns usage.json.
type usageBook struct {
	mu   sync.Mutex
	path string
	doc  struct {
		Schema int        `json:"schema"`
		Since  int64      `json:"since"`
		Rows   []usageRow `json:"rows"`
	}
	run   []usageRow // since the app started
	fresh []usageRow // not in the file yet
	timer *time.Timer
}

func newUsageBook(home string) (*usageBook, error) {
	u := &usageBook{path: filepath.Join(home, "usage.json")}
	err := readDoc(u.path, &u.doc)
	if u.doc.Since == 0 {
		u.doc.Since = time.Now().Unix()
	}
	return u, err
}

func addUsage(rows []usageRow, ep Endpoint, model string, s *Stats) []usageRow {
	i := slices.IndexFunc(rows, func(r usageRow) bool { return r.Endpoint == ep.ID && r.Model == model })
	if i < 0 {
		i, rows = len(rows), append(rows, usageRow{Endpoint: ep.ID, Model: model})
	}
	r := &rows[i]
	r.Name, r.Last = ep.Name, time.Now().Unix()
	r.Requests++
	r.Prompt += int64(s.PromptN)
	r.Cached += int64(s.CacheN)
	r.Gen += int64(s.GenN)
	r.Cost += s.Cost
	if s.GenPS > 0 {
		r.GenSec += float64(s.GenN) / s.GenPS
	}
	return rows
}

// add counts one reply. The file is written a little later, so a tool loop does not write it on every step.
func (u *usageBook) add(ep Endpoint, model string, s *Stats) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.doc.Rows, u.run, u.fresh = addUsage(u.doc.Rows, ep, model, s), addUsage(u.run, ep, model, s), addUsage(u.fresh, ep, model, s)
	if u.timer == nil {
		u.timer = time.AfterFunc(2*time.Second, u.flush)
	}
}

func (u *usageBook) flush() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.timer == nil {
		return // nothing new
	}
	u.timer.Stop()
	u.timer = nil
	if err := u.save(); err != nil {
		logger.Error("usage totals not saved", "error", err)
	}
}

// sync takes over what other processes of the app have counted.
func (u *usageBook) sync() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.save(); err != nil {
		logger.Error("usage totals not saved", "error", err)
	}
}

// clear starts over after the file was moved aside.
func (u *usageBook) clear() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.run, u.fresh, u.doc.Rows, u.doc.Since = nil, nil, nil, time.Now().Unix()
}

// save adds what is new to the file. Scheduled and piped runs are processes of their own that count there too.
func (u *usageBook) save() error { // needs the lock
	now := u.doc
	now.Rows = nil
	if err := readDoc(u.path, &now); err != nil {
		return err
	}
	for _, f := range u.fresh {
		i := slices.IndexFunc(now.Rows, func(r usageRow) bool { return r.Endpoint == f.Endpoint && r.Model == f.Model })
		if i < 0 {
			now.Rows = append(now.Rows, f)
			continue
		}
		r := &now.Rows[i]
		r.Name, r.Last = f.Name, f.Last
		r.Requests += f.Requests
		r.Prompt += f.Prompt
		r.Cached += f.Cached
		r.Gen += f.Gen
		r.GenSec += f.GenSec
		r.Cost += f.Cost
	}
	u.doc, u.fresh = now, nil
	return u.write()
}

func (u *usageBook) write() error { // needs the lock
	u.doc.Schema = schema
	b, err := json.MarshalIndent(u.doc, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(u.path, b, 0o600)
}

func (s *Server) usageRoutes(m *http.ServeMux) {
	u := s.tally
	m.HandleFunc("GET /api/usage", api(func(r *http.Request) (any, error) {
		u.mu.Lock()
		defer u.mu.Unlock()
		return map[string]any{"since": u.doc.Since, "all": append([]usageRow{}, u.doc.Rows...), "run": append([]usageRow{}, u.run...)}, nil
	}))
	m.HandleFunc("POST /api/usage/reset", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ All bool }](r)
		if err != nil {
			return nil, err
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.run = nil; !in.All {
			return nil, nil
		}
		u.doc.Rows, u.fresh, u.doc.Since = nil, nil, time.Now().Unix()
		return nil, u.write()
	}))
}
