// Chat export, settings backup, diagnostics, resetting the app's data and the update check.
package main

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ---- chat export ----

// summary is a reply's figures in one line.
func (s *Stats) summary() string {
	if s == nil {
		return ""
	}
	var p []string
	if s.GenPS > 0 {
		p = append(p, fmt.Sprintf("%.1f tok/s", s.GenPS))
	}
	p = append(p, fmt.Sprintf("%d prompt + %d generated tokens", s.PromptN+s.CacheN, s.GenN))
	if s.TTFTMs > 0 {
		p = append(p, fmt.Sprintf("first token after %.1f s", float64(s.TTFTMs)/1000))
	}
	p = append(p, fmt.Sprintf("%.1f s in total", float64(s.ElapsedMs)/1000))
	if s.Cost > 0 {
		p = append(p, fmt.Sprintf("$%.4f", s.Cost))
	}
	return strings.Join(p, ", ")
}

// Export writes the visible branch as md or txt. The JSON export holds every branch instead.
func (s *Session) Export(format string, metrics bool) string {
	var b strings.Builder
	head, sub, em := "# %s\n", "\n## %s\n\n", "*%s*\n\n"
	if format == "txt" {
		head, sub, em = "%s\n", "\n%s:\n", "(%s)\n"
	}
	fmt.Fprintf(&b, head, s.Title)
	for _, m := range s.path(s.Head) {
		if m.Auto {
			continue
		}
		who := map[string]string{"user": "You", "tool": "Tool " + m.Name, "summary": "Summary"}[m.Role]
		fmt.Fprintf(&b, sub, cmp.Or(who, shortModel(m.Model)))
		if metrics && m.Stats != nil {
			fmt.Fprintf(&b, em, m.Stats.summary())
		}
		if m.Content != "" {
			b.WriteString(strings.TrimRight(m.Content, "\n") + "\n")
		}
		for _, a := range m.Attachments {
			fmt.Fprintf(&b, "\n[attached: %s]\n", a.Name)
		}
		for _, c := range m.Calls {
			call := c.Function.Name + " " + c.Function.Arguments
			if format == "txt" {
				b.WriteString("\n" + call + "\n")
			} else {
				b.WriteString("\n```\n" + strings.ReplaceAll(call, "```", "'''") + "\n```\n")
			}
		}
	}
	return b.String()
}

// ---- settings backup ----

// Backup holds the settings and servers, but no chats and no API keys. A key given as env:NAME is only a
// name, so it stays.
type Backup struct {
	App       string         `json:"app"`
	Schema    int            `json:"schema"`
	Version   string         `json:"version"`
	TS        int64          `json:"ts"`
	Prefs     map[string]any `json:"prefs"`
	Endpoints []Endpoint     `json:"endpoints"`
}

const appName = "llamaboard-go"

func (s *Server) backup() Backup {
	b := Backup{App: appName, Schema: schema, Version: Version, TS: time.Now().Unix(), Prefs: s.prefs.all(), Endpoints: s.eps.saved()}
	delete(b.Prefs, "history") // earlier messages belong to the chats
	for i := range b.Endpoints {
		if !envRef.MatchString(b.Endpoints[i].Key) {
			b.Endpoints[i].Key = ""
		}
	}
	return b
}

// restore checks the whole file before it changes anything.
func (s *Server) restore(b Backup) error {
	switch {
	case b.App != appName:
		return errors.New("this is not a settings backup of this app")
	case b.Schema < 1 || b.Schema > schema:
		return fmt.Errorf("this backup has format %d; this version reads up to %d, so update the app first", b.Schema, schema)
	}
	if err := s.eps.replace(b.Endpoints); err != nil {
		return err
	}
	prefs := map[string]any{"history": s.prefs.all()["history"]}
	maps.Copy(prefs, b.Prefs)
	return s.prefs.replace(prefs)
}

// ---- diagnostics ----

// diagnostics describes the setup for a bug report: no chats, prompts, keys, user name or outside addresses.
func (s *Server) diagnostics() string {
	var b strings.Builder
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	hw := hardware()
	fmt.Fprintf(&b, "Llamaboard-go %s, %s/%s, %s\n", Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	fmt.Fprintf(&b, "Memory %.1f MB in use by the app, %.1f MB of it Go heap, %d goroutines\n", float64(rss())/1e6, float64(mem.HeapAlloc)/1e6, runtime.NumGoroutine())
	fmt.Fprintf(&b, "Computer %.0f GB RAM, %d cores\n", float64(hw.RAM)/(1<<30), hw.Cores)
	fmt.Fprintf(&b, "Window %v, network access %v\n\nServers\n", s.shell != nil, s.lan)
	for _, e := range s.eps.list() {
		where := "remote"
		if e.Local {
			where = "local"
		}
		fmt.Fprintf(&b, "- %s: kind %s, %s, key %v, active %v\n", e.ID, cmp.Or(e.Kind, "detected"), where, e.HasKey, e.Active)
	}
	info := s.up().known()
	info.Models = nil
	j, _ := json.Marshal(info)
	fmt.Fprintf(&b, "Active server %s\n\nSettings\n", j)
	prefs := s.prefs.all()
	for _, k := range slices.Sorted(maps.Keys(prefs)) {
		switch v := prefs[k].(type) {
		case bool, float64:
			fmt.Fprintf(&b, "- %s: %v\n", k, v)
		case string:
			if k != "system" && len(v) < 24 { // the system prompt is the user's own text, the others are picked from a list
				fmt.Fprintf(&b, "- %s: %s\n", k, v)
			}
		}
	}
	st := s.launch.Status()
	fmt.Fprintf(&b, "\nllama-server started by the app: %v %s %s\n\nLog\n%s\n\nllama-server output\n%s\n", st.Managed, st.Phase, st.Message, logBook.String(), s.launch.tail())
	return s.anonymous(redact(b.String()))
}

// anonymous takes the user's folders, name and servers out of a text.
func (s *Server) anonymous(text string) string {
	hide := func(old, new string) {
		if len(old) < 3 {
			return
		}
		for _, v := range []string{old, filepath.ToSlash(old), strings.ReplaceAll(old, `\`, `\\`)} {
			text = strings.ReplaceAll(text, v, new)
		}
	}
	for _, e := range s.eps.list() {
		if u, err := url.Parse(e.URL); err == nil && !isLoopbackHost(u.Hostname()) {
			hide(u.Hostname(), "<server>")
		}
		if e.ID != localID {
			hide(e.Name, "<server>")
		}
	}
	hide(s.project(), "<project>")
	if h, err := os.UserHomeDir(); err == nil {
		hide(h, "~")
		hide(filepath.Base(h), "<user>")
	}
	if n, err := os.Hostname(); err == nil {
		hide(n, "<computer>")
	}
	return text
}

// ---- the app's own data ----

// reset moves files aside instead of deleting them and returns the folder they are in.
func (s *Server) reset(settings, chats bool) (string, error) {
	if s.agents.AnyRunning() || s.lab.busy() {
		return "", errBusy
	}
	aside := filepath.Join(s.home, "removed", time.Now().Format("20060102-150405"))
	move := func(path string) error {
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err := os.MkdirAll(aside, 0o700); err != nil {
			return err
		}
		return os.Rename(path, filepath.Join(aside, filepath.Base(path)))
	}
	if chats {
		st := s.store()
		st.mu.Lock()
		err := move(st.dir)
		st.metas = nil
		st.mu.Unlock()
		if err != nil {
			return "", err
		}
	}
	if settings {
		s.tally.flush()
		for _, n := range []string{"prefs.json", "endpoints.json", "usage.json", "access.json", "schedules.json"} {
			if err := move(filepath.Join(s.home, n)); err != nil {
				return "", err
			}
		}
		s.prefs.clear()
		s.eps.clear()
		s.tally.clear()
		s.doors.clear()
		s.browser.close()
		for _, kind := range channelKinds {
			s.channels.open(kind) // all are off now
		}
		s.tasks.clear()
	}
	s.Poke()
	return aside, nil
}

// ---- update check ----

const (
	releaseAPI = "https://api.github.com/repos/philipptiendatnguyen/Llamaboard-go/releases/latest"
	releaseWeb = "https://github.com/philipptiendatnguyen/Llamaboard-go/releases/"
)

type Update struct {
	Current string `json:"current"`
	Latest  string `json:"latest"`
	URL     string `json:"url"`
	Newer   bool   `json:"newer"`
	TS      int64  `json:"ts"`
}

// newer compares versions such as v1.10.0 and 1.9.2 by their numbers. Pre-releases do not count.
func newer(a, b string) bool {
	parse := func(v string) (n [3]int, ok bool) {
		p := strings.Split(strings.TrimPrefix(v, "v"), ".")
		if len(p) != 3 {
			return n, false
		}
		for i := range n {
			var err error
			if n[i], err = strconv.Atoi(p[i]); err != nil {
				return n, false
			}
		}
		return n, true
	}
	x, ok1 := parse(a)
	y, ok2 := parse(b)
	return ok1 && ok2 && slices.Compare(x[:], y[:]) > 0
}

// checkUpdate asks GitHub for the latest release. It sends nothing but the request itself.
func checkUpdate(ctx context.Context, api string) (Update, error) {
	u := Update{Current: Version, TS: time.Now().Unix()}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", api, nil)
	if err != nil {
		return u, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", appName)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return u, errors.New("GitHub could not be reached")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return u, fmt.Errorf("GitHub answered %d", res.StatusCode)
	}
	var v struct {
		Tag string `json:"tag_name"`
		URL string `json:"html_url"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&v); err != nil {
		return u, err
	}
	u.Latest, u.Newer, u.URL = v.Tag, newer(v.Tag, Version), releaseWeb
	if strings.HasPrefix(v.URL, releaseWeb) {
		u.URL = v.URL
	}
	return u, nil
}

// updateLoop looks for a new release once a day, and only if the user asked for that.
func (s *Server) updateLoop() {
	wait := 20 * time.Second // let the start finish first
	for {
		select {
		case <-s.quit:
			return
		case <-time.After(wait):
		}
		wait = time.Hour
		if on, _ := s.prefs.all()["updates"].(bool); !on || time.Now().Unix()-loadState(s.home).UpdateTS < 24*3600 {
			continue
		}
		u, err := checkUpdate(context.Background(), releaseAPI)
		if err != nil {
			logger.Info("update check", "error", err)
			continue
		}
		updateState(s.home, func(st *appState) { st.UpdateTS = u.TS }) // at worst it asks again in an hour
		if u.Newer {
			s.bus.Emit("", "update", u)
		}
	}
}

// ---- routes ----

// usageCSV quotes what a spreadsheet would run as a formula.
func usageCSV(rows []usageRow) string {
	var b strings.Builder
	w := csv.NewWriter(&b)
	safe := func(s string) string {
		if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
			return "'" + s
		}
		return s
	}
	w.Write([]string{"server", "model", "requests", "prompt_tokens", "cached_tokens", "generated_tokens", "avg_tok_s", "cost", "last_used"})
	for _, r := range rows {
		avg := 0.0
		if r.GenSec > 0 {
			avg = float64(r.Gen) / r.GenSec
		}
		w.Write([]string{safe(r.Name), safe(r.Model), strconv.Itoa(r.Requests), strconv.FormatInt(r.Prompt, 10), strconv.FormatInt(r.Cached, 10),
			strconv.FormatInt(r.Gen, 10), strconv.FormatFloat(avg, 'f', 2, 64), strconv.FormatFloat(r.Cost, 'f', 6, 64), time.Unix(r.Last, 0).UTC().Format(time.RFC3339)})
	}
	w.Flush()
	return b.String()
}

func (s *Server) dataRoutes(m *http.ServeMux) {
	text := func(w http.ResponseWriter, mime, body string) {
		w.Header().Set("Content-Type", mime+"; charset=utf-8")
		io.WriteString(w, body)
	}
	m.HandleFunc("GET /api/sessions/{id}/export", func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.store().Load(r.PathValue("id"))
		if err != nil {
			fail(w, http.StatusNotFound, err)
			return
		}
		metrics := r.URL.Query().Get("metrics") != "0"
		switch f := r.URL.Query().Get("format"); f {
		case "md":
			text(w, "text/markdown", sess.Export(f, metrics))
		case "txt":
			text(w, "text/plain", sess.Export(f, metrics))
		default:
			if !metrics {
				for _, x := range sess.Msgs {
					x.Stats = nil
				}
			}
			writeJSON(w, sess)
		}
	})
	m.HandleFunc("GET /api/usage/export", func(w http.ResponseWriter, r *http.Request) {
		s.tally.mu.Lock()
		rows := slices.Clone(s.tally.doc.Rows)
		s.tally.mu.Unlock()
		if r.URL.Query().Get("format") == "csv" {
			text(w, "text/csv", usageCSV(rows))
			return
		}
		writeJSON(w, map[string]any{"schema": schema, "rows": rows})
	})
	m.HandleFunc("GET /api/backup", api(func(r *http.Request) (any, error) { return s.backup(), nil }))
	m.HandleFunc("POST /api/backup", api(func(r *http.Request) (any, error) {
		in, err := body[Backup](r)
		if err != nil {
			return nil, errors.New("this file is not a settings backup")
		}
		err = s.restore(in)
		s.Poke()
		return nil, err
	}))
	m.HandleFunc("GET /api/diagnostics", func(w http.ResponseWriter, r *http.Request) { text(w, "text/plain", s.diagnostics()) })
	m.HandleFunc("GET /api/data", api(func(r *http.Request) (any, error) { return map[string]string{"dir": s.home}, nil }))
	m.HandleFunc("POST /api/data/open", api(func(r *http.Request) (any, error) {
		if s.shell == nil {
			return nil, errNoShell
		}
		return nil, s.shell.OpenDir(s.home)
	}))
	m.HandleFunc("POST /api/data/reset", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Settings, Chats bool }](r)
		if err != nil {
			return nil, err
		}
		dir, err := s.reset(in.Settings, in.Chats)
		return map[string]string{"dir": dir}, err
	}))
	m.HandleFunc("POST /api/update", api(func(r *http.Request) (any, error) { return checkUpdate(r.Context(), releaseAPI) }))
	m.HandleFunc("POST /api/count", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ S, Text string }](r)
		if err != nil {
			return nil, err
		}
		up, model := s.up(), ""
		if in.S != "" {
			if _, run, err := s.agents.peek(in.S, SendReq{}); err == nil {
				up, model = run.up, run.model
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		n, exact := up.count(ctx, model, in.Text)
		return map[string]any{"n": n, "exact": exact}, nil
	}))
}
