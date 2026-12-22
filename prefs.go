// Settings made in the app, its log, and the helpers for the app's own files.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// schema is the version written into the app's own JSON files.
const schema = 1

// readDoc loads one of those files. A damaged one, or one from a newer version, is kept beside it.
func readDoc(path string, v any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var head struct{ Schema int }
	bad := json.Unmarshal(b, &head)
	if bad == nil {
		bad = json.Unmarshal(b, v)
	}
	if bad == nil && head.Schema <= schema {
		return nil
	}
	keep := fmt.Sprintf("%s.%d.bak", path, time.Now().Unix())
	logger.Warn("kept a copy of a file this version cannot fully read", "file", filepath.Base(keep), "schema", head.Schema, "error", bad)
	return writeAtomic(keep, b, 0o600)
}

// Prefs are the settings made in the app. The page owns most of them; the server only reads the few it needs.
type Prefs struct {
	mu   sync.Mutex
	path string
	doc  struct {
		Schema int            `json:"schema"`
		Values map[string]any `json:"values"`
	}
}

func newPrefs(home string) (*Prefs, error) {
	p := &Prefs{path: filepath.Join(home, "prefs.json")}
	err := readDoc(p.path, &p.doc)
	if p.doc.Values == nil {
		p.doc.Values = map[string]any{}
	}
	p.apply()
	return p, err
}

func (p *Prefs) num(key string, def, low, high int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.doc.Values[key].(float64); ok {
		return int(min(float64(high), max(float64(low), v)))
	}
	return def
}

func (p *Prefs) text(key string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, _ := p.doc.Values[key].(string)
	return v
}

func (p *Prefs) all() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.doc.Values)
}

const maxPrefs = 1 << 20

// set merges in new values; null removes one.
func (p *Prefs) set(in map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := maps.Clone(p.doc.Values)
	maps.Copy(next, in)
	return p.store(next)
}

// replace swaps all values, as restoring a backup does.
func (p *Prefs) replace(in map[string]any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.store(maps.Clone(in))
}

// clear goes back to the defaults after the file was moved aside.
func (p *Prefs) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.doc.Values = map[string]any{}
	p.apply()
}

func (p *Prefs) store(next map[string]any) error { // needs the lock
	if next == nil {
		next = map[string]any{}
	}
	maps.DeleteFunc(next, func(_ string, v any) bool { return v == nil })
	old := p.doc.Values
	p.doc.Schema, p.doc.Values = schema, next
	b, err := json.MarshalIndent(p.doc, "", " ")
	if err == nil && len(b) > maxPrefs {
		err = errors.New("the settings are larger than 1 MB")
	}
	if err == nil {
		err = writeAtomic(p.path, b, 0o600)
	}
	if err != nil {
		p.doc.Values = old
		return err
	}
	p.apply()
	return nil
}

// apply puts settings into effect that live outside this struct.
func (p *Prefs) apply() {
	level := slog.LevelInfo
	if name, ok := p.doc.Values["log_level"].(string); ok {
		level.UnmarshalText([]byte(name)) // an unknown name keeps info
	}
	logLevel.Set(level)
}

func (s *Server) prefsRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/prefs", api(func(r *http.Request) (any, error) { return s.prefs.all(), nil }))
	m.HandleFunc("POST /api/prefs", api(func(r *http.Request) (any, error) {
		in, err := body[map[string]any](r)
		if err != nil {
			return nil, err
		}
		return nil, s.prefs.set(in)
	}))
}

// ---- log ----

// The log stays in memory and only leaves the app inside a diagnostics file the user saves.
var (
	logBook  ring
	logLevel slog.LevelVar
	logger   = slog.New(slog.NewTextHandler(scrub{&logBook}, &slog.HandlerOptions{Level: &logLevel}))
)

// scrub removes secrets before a line is kept.
type scrub struct{ to io.Writer }

func (s scrub) Write(p []byte) (int, error) {
	_, err := io.WriteString(s.to, redact(string(p)))
	return len(p), err
}

// ---- known secrets ----

var known struct {
	sync.Mutex
	list []string
	r    atomic.Pointer[strings.Replacer]
}

// noteSecret has redact remove a value wherever it turns up. Short ones are often dummies such as "ollama".
func noteSecret(v string) {
	if len(v) < 12 || envRef.MatchString(v) {
		return
	}
	known.Lock()
	defer known.Unlock()
	if slices.Contains(known.list, v) {
		return
	}
	known.list = append(known.list, v)
	pairs := []string{}
	for _, s := range known.list {
		pairs = append(pairs, s, "[REDACTED]")
	}
	known.r.Store(strings.NewReplacer(pairs...))
}

// ---- state.json ----

var stateMu sync.Mutex

// updateState changes what the app remembers without losing a change made at the same time.
func updateState(home string, f func(*appState)) error {
	stateMu.Lock()
	defer stateMu.Unlock()
	st := loadState(home)
	f(&st)
	return saveState(home, st)
}
