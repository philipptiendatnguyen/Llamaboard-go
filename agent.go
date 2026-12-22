package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---- sessions: append-only JSONL ----

type Meta struct {
	Title   string   `json:"title"`
	Folder  string   `json:"folder,omitempty"`
	Root    string   `json:"root,omitempty"`
	Mode    string   `json:"mode,omitempty"`
	Forked  string   `json:"forked,omitempty"`
	Pinned  bool     `json:"pinned,omitempty"`
	Tags    []string `json:"tags,omitempty"`
	System  string   `json:"system,omitempty"` // replaces the general system prompt in this chat
	Updated int64    `json:"updated,omitempty"`
	ID      string   `json:"id,omitempty"`
	Choice
	facts []Fact // filled in by List for the memory index
}

// Choice is which model answers in a session and how.
type Choice struct {
	Endpoint string `json:"endpoint,omitempty"` // empty: whichever is active
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Ultra    bool   `json:"ultra,omitempty"`  // plan, act, verify, report
	Memory   string `json:"memory,omitempty"` // off | lite | full | ultra
}

func (c Choice) check() error {
	if c.Effort != "" && !validEffort(c.Effort) {
		return errors.New("effort must be low, medium, high, extra or max")
	}
	if c.Memory != "" && !slices.Contains(depths, c.Memory) {
		return errors.New("memory must be off, lite, full or ultra")
	}
	return nil
}

// Fact is something the user pinned so that every model in the session is told about it.
type Fact struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // fact | constraint | decision
	Text string `json:"text"`
	Msg  string `json:"msg,omitempty"` // message it was taken from
}

type Attachment struct {
	Type string `json:"type"` // image | audio | text
	Name string `json:"name"`
	Mime string `json:"mime,omitempty"`
	Data string `json:"data"` // base64 for image/audio, plain for text
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Msg struct {
	ID          string       `json:"id"`
	Parent      string       `json:"parent"`
	Role        string       `json:"role"` // user | assistant | tool | summary
	Content     string       `json:"content"`
	Reasoning   string       `json:"reasoning,omitempty"`
	Calls       []ToolCall   `json:"calls,omitempty"`
	CallID      string       `json:"call_id,omitempty"`
	Name        string       `json:"name,omitempty"`
	TextCalls   bool         `json:"text_calls,omitempty"` // tool calls were parsed out of plain text
	Attachments []Attachment `json:"attachments,omitempty"`
	Diff        string       `json:"diff,omitempty"`
	Model       string       `json:"model,omitempty"`
	Endpoint    string       `json:"endpoint,omitempty"`
	Effort      string       `json:"effort,omitempty"`
	Mode        string       `json:"mode,omitempty"` // chat | agent | ultracode
	Auto        bool         `json:"auto,omitempty"` // written by the app, not typed by the user
	Stats       *Stats       `json:"stats,omitempty"`
	TS          int64        `json:"ts"`
}

// Stats are the server's timings for one reply plus what only the client can see.
type Stats struct {
	PromptN   int     `json:"prompt_n"` // evaluated, cached tokens excluded
	CacheN    int     `json:"cache_n"`
	GenN      int     `json:"gen_n"`
	PromptPS  float64 `json:"prompt_tps"`
	GenPS     float64 `json:"gen_tps"`
	TTFTMs    int64   `json:"ttft_ms"`
	ElapsedMs int64   `json:"elapsed_ms"`
	PeakPS    float64 `json:"peak_tps,omitempty"`
	ReasonN   int     `json:"reason_n,omitempty"`
	ReasonMs  int64   `json:"reason_ms,omitempty"`
	Chars     int     `json:"chars,omitempty"`     // characters written, reasoning included
	Source    string  `json:"source,omitempty"`    // who measured: empty for the server, client, or estimate
	Finish    string  `json:"finish,omitempty"`    // length when the reply hit a token limit
	Control   string  `json:"control,omitempty"`   // what held the reasoning, as in Effort
	ThinkCap  int     `json:"think_cap,omitempty"` // the limit for it that was sent
	SavedN    int     `json:"saved_n,omitempty"`   // prompt tokens the session memory left out
	SavedEst  bool    `json:"saved_est,omitempty"` // SavedN was estimated, not counted
	Cost      float64 `json:"cost,omitempty"`      // only with a configured rate
}

type Session struct {
	Meta
	Msgs     []*Msg            `json:"msgs"`
	Head     string            `json:"head"`
	Todos    []Todo            `json:"todos"`
	Facts    []Fact            `json:"facts,omitempty"`
	Snaps    []Snap            `json:"snaps,omitempty"`
	Accepted map[string]string `json:"-"`
	Running  bool              `json:"running"`
	Pending  []any             `json:"pending,omitempty"`
}

type rec struct {
	T     string `json:"t"`
	Meta  *Meta  `json:"meta,omitempty"`
	Msg   *Msg   `json:"msg,omitempty"`
	ID    string `json:"id,omitempty"`
	SHA   string `json:"sha,omitempty"`
	Todos []Todo `json:"todos,omitempty"`
	Snap  *Snap  `json:"snap,omitempty"`
	Facts []Fact `json:"facts,omitempty"`
}

type Store struct {
	mu            sync.Mutex
	dir, projRoot string
	metas         map[string]cachedMeta // by file path
}

// cachedMeta saves List from reading transcripts that have not changed.
type cachedMeta struct {
	size int64
	mod  time.Time
	meta Meta
}

func NewStore(dir, root string) *Store { return &Store{dir: dir, projRoot: root} }

var idRe = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

func slug(p string) string {
	s := regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(p, "-")
	return strings.Trim(s[max(0, len(s)-60):], "-") + "-" + sha([]byte(p))[:8]
}

func (st *Store) path(id string) (string, error) {
	if !idRe.MatchString(id) {
		return "", errors.New("bad session id")
	}
	return filepath.Join(st.dir, id+".jsonl"), nil
}

func (st *Store) MemoryPath() string { return filepath.Join(st.dir, "MEMORY.md") }

// append writes the records in one go and waits until they are on disk.
func (st *Store) append(id string, recs ...rec) error {
	p, err := st.path(id)
	if err != nil {
		return err
	}
	var b []byte
	for _, r := range recs {
		j, err := json.Marshal(r)
		if err != nil {
			return err
		}
		b = append(append(b, j...), '\n')
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	last := []byte{'\n'}
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		f.ReadAt(last, fi.Size()-1)
	}
	if last[0] != '\n' { // a crash cut the last line short; do not glue this one to it
		b = append([]byte{'\n'}, b...)
	}
	_, werr := f.Write(b)
	return errors.Join(werr, f.Sync(), f.Close())
}

func (st *Store) Load(id string) (*Session, error) {
	p, err := st.path(id)
	if err != nil {
		return nil, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := &Session{Meta: Meta{ID: id, Root: st.projRoot, Mode: "ask"}, Msgs: []*Msg{}, Todos: []Todo{}, Accepted: map[string]string{}}
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		var r rec
		if len(line) > 0 && json.Unmarshal(line, &r) == nil { // a torn last line is skipped
			switch {
			case r.T == "meta" && r.Meta != nil:
				m := *r.Meta
				m.ID = id
				if m.Root == "" {
					m.Root = st.projRoot
				}
				s.Meta = m
			case r.T == "msg" && r.Msg != nil:
				s.Msgs = append(s.Msgs, r.Msg)
				s.Head = r.Msg.ID
			case r.T == "head":
				s.Head = r.ID
			case r.T == "del":
				s.drop(r.ID)
			case r.T == "todo":
				s.Todos = append([]Todo{}, r.Todos...)
			case r.T == "snap" && r.Snap != nil:
				s.Snaps = append(s.Snaps, *r.Snap)
			case r.T == "accept":
				s.Accepted[r.ID] = r.SHA
			case r.T == "facts":
				s.Facts = r.Facts
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if fi, err := f.Stat(); err == nil {
		s.Updated = fi.ModTime().Unix()
	}
	return s, nil
}

// List reads only the lines about the session itself, so large transcripts are never parsed.
func (st *Store) List() ([]Meta, error) { return st.list(st.dir) }

// Archived lists the transcripts that were moved aside.
func (st *Store) Archived() ([]Meta, error) { return st.list(filepath.Join(st.dir, "archive")) }

func (st *Store) list(dir string) ([]Meta, error) {
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := []Meta{}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".jsonl")
		fi, err := e.Info()
		if !ok || err != nil {
			continue
		}
		p := filepath.Join(dir, e.Name())
		st.mu.Lock()
		c, hit := st.metas[p]
		st.mu.Unlock()
		if !hit || c.size != fi.Size() || !c.mod.Equal(fi.ModTime()) {
			m, err := readMeta(p)
			if err != nil {
				continue
			}
			m.ID, m.Updated = id, fi.ModTime().Unix()
			c = cachedMeta{fi.Size(), fi.ModTime(), m}
			st.mu.Lock()
			if st.metas == nil {
				st.metas = map[string]cachedMeta{}
			}
			st.metas[p] = c
			st.mu.Unlock()
		}
		out = append(out, c.meta)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Updated > out[j].Updated })
	return out, nil
}

// readMeta returns the last meta record of a transcript and the facts pinned in it.
func readMeta(path string) (m Meta, err error) {
	var facts []Fact
	err = eachLine(path, func(line []byte) bool {
		var r rec
		if json.Unmarshal(line, &r) != nil {
			return true
		}
		if r.Meta != nil {
			m = *r.Meta
		}
		if r.T == "facts" {
			facts = r.Facts
		}
		return true
	}, `{"t":"meta"`, `{"t":"facts"`)
	m.facts = facts
	return m, err
}

// eachLine calls fn for every line that starts with one of the prefixes until fn returns false. Other lines are
// not kept.
func eachLine(path string, fn func(line []byte) bool, prefixes ...string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 32<<10)
	var long []byte
	for {
		line, err := br.ReadSlice('\n')
		if len(line) == 0 && err != nil {
			break
		}
		want := slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(string(line[:min(len(line), len(p))]), p) })
		if err == bufio.ErrBufferFull {
			long = long[:0]
			for {
				if want {
					long = append(long, line...)
				}
				if err != bufio.ErrBufferFull {
					break
				}
				line, err = br.ReadSlice('\n')
			}
			line = long
		}
		if want && !fn(line) {
			return nil
		}
		if err != nil {
			break
		}
	}
	return nil
}

func (st *Store) Update(id string, f func(*Meta)) error {
	s, err := st.Load(id)
	if err != nil {
		return err
	}
	f(&s.Meta)
	s.Meta.Updated = 0
	return st.append(id, rec{T: "meta", Meta: &s.Meta})
}

// SetFacts replaces what the user pinned in a session.
func (st *Store) SetFacts(id string, facts []Fact) error {
	if len(facts) > 100 {
		return errors.New("a session holds up to 100 pinned facts")
	}
	for i := range facts {
		f := &facts[i]
		f.Text = redact(strings.Join(strings.Fields(f.Text), " "))
		if f.Text == "" || len(f.Text) > 1000 {
			return errors.New("a pinned fact needs 1 to 1000 characters")
		}
		if f.Kind != "constraint" && f.Kind != "decision" {
			f.Kind = "fact"
		}
		if f.ID == "" {
			f.ID = randID(4)
		}
	}
	if _, err := st.Load(id); err != nil {
		return err
	}
	return st.append(id, rec{T: "facts", Facts: facts})
}

func (st *Store) SetHead(id, msg string) error {
	s, err := st.Load(id)
	if err != nil {
		return err
	}
	if msg != "" {
		if s.find(msg) == nil {
			return errors.New("unknown message")
		}
		// descend to the newest leaf of the chosen branch
		for _, m := range s.Msgs {
			if m.Parent == msg {
				msg = m.ID
			}
		}
	}
	return st.append(id, rec{T: "head", ID: msg})
}

// Archive moves the transcript aside; nothing is deleted.
func (st *Store) Archive(id string) error {
	p, err := st.path(id)
	if err != nil {
		return err
	}
	dst := filepath.Join(st.dir, "archive", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return os.Rename(p, dst)
}

// Restore brings an archived transcript back.
func (st *Store) Restore(id string) error {
	p, err := st.path(id)
	if err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, err := os.Stat(p); err == nil {
		return errors.New("a session with this id exists already")
	}
	return os.Rename(filepath.Join(st.dir, "archive", id+".jsonl"), p)
}

// Purge deletes an archived transcript for good, with the file snapshots only it still used.
func (st *Store) Purge(id string) error {
	if _, err := st.path(id); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := os.Remove(filepath.Join(st.dir, "archive", id+".jsonl")); err != nil {
		return err
	}
	used := map[string]bool{}
	for _, dir := range []string{st.dir, filepath.Join(st.dir, "archive")} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		for _, f := range files {
			if err := eachLine(f, func(line []byte) bool {
				var r rec
				if json.Unmarshal(line, &r) == nil && r.Snap != nil {
					used[r.Snap.SHA] = true
				}
				return true
			}, `{"t":"snap"`); err != nil {
				return nil // cannot tell what is still needed, so keep every snapshot
			}
		}
	}
	blobs, _ := os.ReadDir(filepath.Join(st.dir, "blobs"))
	for _, b := range blobs {
		if !used[b.Name()] {
			os.Remove(st.blob(b.Name()))
		}
	}
	return nil
}

// Hit is a message that contains the searched text.
type Hit struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Msg   string `json:"msg"`
	Role  string `json:"role"`
	Text  string `json:"text"`
}

const maxHits = 40

// Search looks for text in every message, newest sessions first, with at most three hits per session.
func (st *Store) Search(ctx context.Context, q string) ([]Hit, error) {
	out := []Hit{}
	q = strings.ToLower(strings.TrimSpace(q))
	if len(q) < 2 {
		return out, nil
	}
	metas, err := st.List()
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(q)
	needle := raw[1 : len(raw)-1] // as it is spelled inside the file
	for _, m := range metas {
		n := 0
		err := eachLine(filepath.Join(st.dir, m.ID+".jsonl"), func(line []byte) bool {
			if ctx.Err() != nil || n == 3 || len(out) == maxHits {
				return false
			}
			var r rec
			if !bytes.Contains(bytes.ToLower(line), needle) || json.Unmarshal(line, &r) != nil || r.Msg == nil {
				return true
			}
			low := strings.ToLower(r.Msg.Content)
			i := strings.Index(low, q)
			if i < 0 || len(low) != len(r.Msg.Content) && i > len(r.Msg.Content) {
				return true
			}
			n++
			out = append(out, Hit{m.ID, m.Title, r.Msg.ID, r.Msg.Role, around(r.Msg.Content, i, len(q))})
			return true
		}, `{"t":"msg"`)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || len(out) == maxHits {
			break
		}
	}
	return out, nil
}

// around cuts a one-line excerpt with the hit in the middle.
func around(s string, at, n int) string {
	a, b := max(0, at-40), min(len(s), at+n+80)
	for a > 0 && !utf8.RuneStart(s[a]) {
		a--
	}
	for b < len(s) && !utf8.RuneStart(s[b]) {
		b++
	}
	return strings.Join(strings.Fields(s[a:b]), " ")
}

func newID() string { return fmt.Sprintf("%x-%s", time.Now().Unix(), randID(4)) }

func (st *Store) create(m Meta) (*Session, error) {
	m.ID = newID()
	if m.Title == "" {
		m.Title = "New session"
	}
	if m.Root == "" {
		m.Root = st.projRoot
	}
	if !validMode(m.Mode) {
		m.Mode = "ask"
	}
	if err := st.append(m.ID, rec{T: "meta", Meta: &m}); err != nil {
		return nil, err
	}
	return st.Load(m.ID)
}

// drop hides a message and everything below it; the transcript file keeps them.
func (s *Session) drop(id string) {
	target := s.find(id)
	if target == nil {
		return
	}
	gone := map[string]bool{id: true}
	keep := s.Msgs[:0]
	for _, m := range s.Msgs { // children are always written after their parents
		if gone[m.ID] || gone[m.Parent] {
			gone[m.ID] = true
			continue
		}
		keep = append(keep, m)
	}
	s.Msgs = keep
	if !gone[s.Head] {
		return
	}
	s.Head = target.Parent
	for _, m := range keep { // show another branch of the same turn if one survives
		if m.Parent == target.Parent && m.Role == target.Role {
			s.Head = m.ID
		}
	}
	for _, m := range keep {
		if m.Parent == s.Head {
			s.Head = m.ID
		}
	}
}

// Delete removes a message and its replies from the conversation.
func (st *Store) Delete(id, msg string) error {
	s, err := st.Load(id)
	if err != nil {
		return err
	}
	if s.find(msg) == nil {
		return errors.New("unknown message")
	}
	return st.append(id, rec{T: "del", ID: msg})
}

// Revise adds an edited copy of a message as a new branch beside it.
func (st *Store) Revise(id, msg, content string) error {
	s, err := st.Load(id)
	if err != nil {
		return err
	}
	old := s.find(msg)
	if old == nil || old.Role != "assistant" {
		return errors.New("only replies can be edited in place")
	}
	if len(old.Calls) > 0 {
		return errors.New("a reply that called tools cannot be edited")
	}
	n := *old
	n.ID, n.Content, n.Stats, n.TS = newID(), content, nil, time.Now().Unix()
	return st.append(id, rec{T: "msg", Msg: &n})
}

// Fork copies the path up to msg (default head) into a new session.
func (st *Store) Fork(id, msg string) (*Session, error) {
	s, err := st.Load(id)
	if err != nil {
		return nil, err
	}
	if msg == "" {
		msg = s.Head
	}
	m := s.Meta
	m.Title, m.Forked = "Fork: "+m.Title, id
	n, err := st.create(m)
	if err != nil {
		return nil, err
	}
	recs := []rec{{T: "todo", Todos: s.Todos}, {T: "facts", Facts: s.Facts}}
	for _, x := range s.path(msg) {
		recs = append(recs, rec{T: "msg", Msg: x})
	}
	if err := st.append(n.ID, recs...); err != nil {
		return nil, err
	}
	return st.Load(n.ID)
}

func (st *Store) Import(in Session) (*Session, error) {
	m := in.Meta
	m.Root, m.Mode, m.Forked, m.Endpoint = "", "ask", "", "" // never trust paths, permissions or servers from a file
	recs := []rec{{T: "todo", Todos: in.Todos}, {T: "facts", Facts: in.Facts}}
	for _, x := range in.Msgs {
		if x == nil || x.ID == "" {
			return nil, errors.New("import: message without id")
		}
		recs = append(recs, rec{T: "msg", Msg: x})
	}
	if in.Head != "" {
		recs = append(recs, rec{T: "head", ID: in.Head})
	}
	n, err := st.create(m)
	if err != nil {
		return nil, err
	}
	if err := st.append(n.ID, recs...); err != nil {
		return nil, err
	}
	return st.Load(n.ID)
}

func (s *Session) find(id string) *Msg {
	for _, m := range s.Msgs {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// path returns root..id following parents; cycles in imported data stop the walk.
func (s *Session) path(id string) []*Msg {
	by := map[string]*Msg{}
	for _, m := range s.Msgs {
		by[m.ID] = m
	}
	var out []*Msg
	for m := by[id]; m != nil && len(out) <= len(s.Msgs); m = by[m.Parent] {
		out = append(out, m)
	}
	slices.Reverse(out)
	return out
}

func (s *Session) Checkpoints() []map[string]any {
	n := map[string]map[string]bool{}
	for _, sn := range s.Snaps {
		if n[sn.Msg] == nil {
			n[sn.Msg] = map[string]bool{}
		}
		n[sn.Msg][sn.Path] = true
	}
	out := []map[string]any{}
	for _, m := range s.path(s.Head) {
		if m.Role == "user" && !m.Auto {
			out = append(out, map[string]any{"msg": m.ID, "text": clip(m.Content, 80), "files": len(n[m.ID]), "ts": m.TS})
		}
	}
	return out
}

// clip cuts at a rune boundary, keeping head and tail.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	a, b := n*3/4, len(s)-n/4
	for a > 0 && !utf8.RuneStart(s[a]) {
		a--
	}
	for b < len(s) && !utf8.RuneStart(s[b]) {
		b++
	}
	return s[:a] + "\n…\n" + s[b:]
}

// ---- event bus ----

type Bus struct {
	mu   sync.Mutex
	subs map[chan []byte]bool
}

func NewBus() *Bus { return &Bus{subs: map[chan []byte]bool{}} }

// Subscribe delivers events until the returned cancel is called or the reader falls behind.
func (b *Bus) Subscribe() (<-chan []byte, func()) {
	c := make(chan []byte, busDepth)
	b.mu.Lock()
	b.subs[c] = true
	b.mu.Unlock()
	return c, func() { b.mu.Lock(); delete(b.subs, c); b.mu.Unlock() }
}

func (b *Bus) Count() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.subs) }

// Emit never blocks the agent: a client that falls behind is dropped and reconnects.
func (b *Bus) Emit(sid, typ string, data any) {
	j, err := json.Marshal(map[string]any{"s": sid, "type": typ, "data": data})
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for c := range b.subs {
		select {
		case c <- j:
		default:
			delete(b.subs, c)
			close(c)
		}
	}
}

// ServeSSE streams events to a browser: everything that is waiting in one write, at most once per frame.
func (b *Bus) ServeSSE(w http.ResponseWriter, r *http.Request) {
	c, cancel := b.Subscribe()
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	io.WriteString(w, ": ok\n\n")
	rc.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	frame := time.NewTimer(0)
	defer frame.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			io.WriteString(w, ": ping\n\n")
		case d, ok := <-c:
			for more := true; ok && more; {
				fmt.Fprintf(w, "data: %s\n\n", d)
				select {
				case d, ok = <-c:
				default:
					more = false
				}
			}
			if !ok { // fell behind: the page reconnects and loads the session again
				rc.Flush()
				return
			}
		}
		if rc.Flush() != nil {
			return
		}
		frame.Reset(frameTime)
		select {
		case <-r.Context().Done():
			return
		case <-frame.C:
		}
	}
}

const frameTime = 16 * time.Millisecond

const busDepth = 4096 // a subscriber that falls this far behind is dropped

// batch joins the event in hand and everything already queued into one JSON array.
func batch(first []byte, queued <-chan []byte) []byte {
	out := append([]byte{'['}, first...)
	for {
		select {
		case j, ok := <-queued:
			if !ok {
				return append(out, ']')
			}
			out = append(append(out, ','), j...)
		default:
			return append(out, ']')
		}
	}
}

// ---- runtime ----

type Params map[string]any

type SendReq struct {
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments"`
	Parent      *string      `json:"parent"`
	Regenerate  bool         `json:"regenerate"`
	Continue    string       `json:"continue"` // id of a reply to extend
	Params      Params       `json:"params"`
	Agent       bool         `json:"agent"`
	System      string       `json:"system"`
	Choice      *Choice      `json:"choice"` // stored with the session when it differs
}

type Reply struct {
	Allow, Always bool
	Text          string
}

type pending struct {
	sid  string
	data any
	ch   chan Reply
}

type Runtime struct {
	srv    *Server
	procs  Procs
	mu     sync.Mutex
	runs   map[string]context.CancelFunc
	pend   map[string]*pending
	inbox  map[string][]string
	always map[string]bool // "sid tool" approved for this process lifetime
}

var errBusy = errors.New("session is busy")

func NewRuntime(s *Server) *Runtime {
	return &Runtime{srv: s, runs: map[string]context.CancelFunc{}, pend: map[string]*pending{},
		inbox: map[string][]string{}, always: map[string]bool{}}
}

func (rt *Runtime) NewSession(m Meta) (*Session, error) {
	s, err := rt.srv.store().create(m)
	if err == nil {
		go rt.hook(context.Background(), "SessionStart", "", s, nil)
	}
	return s, err
}

func (rt *Runtime) Running(id string) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.runs[id] != nil
}

// AnyRunning reports whether any session is mid-turn.
func (rt *Runtime) AnyRunning() bool { rt.mu.Lock(); defer rt.mu.Unlock(); return len(rt.runs) > 0 }

func (rt *Runtime) Pending(sid string) (out []any) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, p := range rt.pend {
		if p.sid == sid {
			out = append(out, p.data)
		}
	}
	return
}

func (rt *Runtime) Cancel(id string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if c := rt.runs[id]; c != nil {
		c()
	}
}

func (rt *Runtime) Post(sid, text string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.inbox[sid]) < 20 {
		rt.inbox[sid] = append(rt.inbox[sid], clip(text, 4000))
	}
}

func (rt *Runtime) Reply(id string, r Reply) error {
	rt.mu.Lock()
	p := rt.pend[id]
	delete(rt.pend, id)
	rt.mu.Unlock()
	if p == nil {
		return errors.New("that request is no longer pending")
	}
	p.ch <- r
	return nil
}

// wait blocks until the user replies in any connected client, or the run is cancelled.
func (rt *Runtime) wait(ctx context.Context, sid, typ string, data map[string]any) (Reply, error) {
	id := randID(8)
	data["id"], data["kind"] = id, typ
	p := &pending{sid: sid, data: data, ch: make(chan Reply, 1)}
	rt.mu.Lock()
	rt.pend[id] = p
	rt.mu.Unlock()
	rt.srv.bus.Emit(sid, typ, data)
	select {
	case r := <-p.ch:
		rt.srv.bus.Emit(sid, "resolved", map[string]string{"id": id})
		return r, nil
	case <-ctx.Done():
		rt.mu.Lock()
		delete(rt.pend, id)
		rt.mu.Unlock()
		rt.srv.bus.Emit(sid, "resolved", map[string]string{"id": id})
		return Reply{}, ctx.Err()
	}
}

func (rt *Runtime) start(sid string, fn func(ctx context.Context) error) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.runs[sid] != nil {
		return errBusy
	}
	ctx, cancel := context.WithCancel(context.Background())
	rt.runs[sid] = cancel
	rt.srv.bus.Emit(sid, "status", map[string]any{"running": true})
	go func() {
		var err error
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("internal error: %v", p)
			}
			cancel()
			rt.mu.Lock()
			delete(rt.runs, sid)
			rt.mu.Unlock()
			st := map[string]any{"running": false}
			if err != nil && !errors.Is(err, context.Canceled) {
				st["error"] = redact(err.Error())
				logger.Warn("run stopped", "error", err)
			}
			rt.srv.bus.Emit(sid, "status", st)
		}()
		err = fn(ctx)
	}()
	return nil
}

func (rt *Runtime) add(sid string, m *Msg) error {
	m.ID, m.TS = newID(), time.Now().Unix()
	m.Content = redact(m.Content)
	if err := rt.srv.store().append(sid, rec{T: "msg", Msg: m}); err != nil {
		return err
	}
	rt.srv.bus.Emit(sid, "msg", m)
	return nil
}

func (rt *Runtime) Send(sid string, in SendReq) error {
	s, err := rt.srv.store().Load(sid)
	if err != nil {
		return err
	}
	parent := s.Head
	if in.Parent != nil {
		if *in.Parent != "" && s.find(*in.Parent) == nil {
			return errors.New("unknown parent message")
		}
		parent = *in.Parent
	}
	if in.Choice != nil {
		if err := in.Choice.check(); err != nil {
			return err
		}
	}
	old := s.find(in.Continue)
	switch {
	case in.Continue != "":
		if old == nil || old.Role != "assistant" || len(old.Calls) > 0 || old.Content == "" {
			return errors.New("only a plain reply can be continued")
		}
	case in.Regenerate:
		if s.find(parent) == nil {
			return errors.New("nothing to regenerate")
		}
	case strings.TrimSpace(in.Content) == "" && len(in.Attachments) == 0:
		return errors.New("empty message")
	}
	return rt.start(sid, func(ctx context.Context) error {
		if in.Choice != nil && *in.Choice != s.Choice {
			s.Choice = *in.Choice
			if err := rt.srv.store().Update(sid, func(m *Meta) { m.Choice = *in.Choice }); err != nil {
				return err
			}
		}
		if old != nil {
			return rt.extend(ctx, sid, s, old, in)
		}
		r := rt.newRun(s, in)
		r.turn = parent
		if !in.Regenerate {
			m := &Msg{Parent: parent, Role: "user", Content: in.Content, Attachments: in.Attachments}
			r.stamp(m)
			if err := rt.add(sid, m); err != nil {
				return err
			}
			r.turn = m.ID
			if title := in.title(); s.Title == "New session" && title != "" {
				if err := rt.srv.store().Update(sid, func(x *Meta) { x.Title = title }); err != nil {
					return err
				}
				rt.srv.bus.Emit(sid, "title", title)
			}
		} else {
			p := s.path(parent) // checkpoint id is the user message this reply belongs to
			for _, m := range p {
				if m.Role == "user" && !m.Auto {
					r.turn = m.ID
				}
			}
			if err := rt.srv.store().append(sid, rec{T: "head", ID: parent}); err != nil {
				return err
			}
		}
		err := r.loop(ctx)
		rt.hook(context.WithoutCancel(ctx), "Stop", "", s, nil)
		return err
	})
}

// title names a new chat after its first message, or after the first file when there is no text.
func (in SendReq) title() string {
	text := strings.Join(strings.Fields(in.Content), " ")
	if text == "" && len(in.Attachments) > 0 {
		text = in.Attachments[0].Name
	}
	if len(text) > 60 {
		cut := strings.LastIndexByte(text[:60], ' ')
		if cut < 30 {
			for cut = 60; !utf8.RuneStart(text[cut]); cut-- {
			}
		}
		text = text[:cut] + "…"
	}
	return text
}

// Memory loads AGENTS.md (user, then project) plus auto-memory.
func (rt *Runtime) Memory(root string) string {
	var b strings.Builder
	files := []string{filepath.Join(rt.srv.home, "AGENTS.md")}
	for _, n := range []string{"AGENTS.md"} {
		if data, err := readFile(root, n); err == nil {
			fmt.Fprintf(&b, "## %s\n%s\n", n, data)
		}
	}
	for _, f := range append(files, rt.srv.store().MemoryPath()) {
		if data, err := os.ReadFile(f); err == nil && len(data) > 0 {
			fmt.Fprintf(&b, "## %s\n%s\n", filepath.Base(f), data)
		}
	}
	return redact(b.String())
}

func (r *run) tools(s *Session, allow []string) []ToolDef {
	if !r.agent {
		return nil
	}
	all := append(append([]ToolDef{}, builtinTools...), r.rt.srv.mcp.Tools()...)
	out := all[:0]
	for _, t := range all {
		n := t.Function.Name
		if len(allow) > 0 && !slices.Contains(allow, n) {
			continue
		}
		if s.Mode == "plan" && !readOnly[n] {
			continue
		}
		out = append(out, t)
	}
	return out
}

var (
	tagCall   = regexp.MustCompile(`(?s)<tool_call>\s*(.*?)\s*</tool_call>`)
	fenceCall = regexp.MustCompile("(?s)^```(?:json|tool_call)?\\s*(\\{.*\\})\\s*```$")
)

// textCalls recovers tool calls a model wrote as text. Only explicit tags or a message that is
// nothing but one JSON object count, so quoted examples in prose never execute.
func textCalls(content string, known []ToolDef) []ToolCall {
	c := strings.TrimSpace(content)
	var raw []string
	for _, m := range tagCall.FindAllStringSubmatch(c, -1) {
		raw = append(raw, m[1])
	}
	if raw == nil {
		if m := fenceCall.FindStringSubmatch(c); m != nil {
			raw = []string{m[1]}
		} else if strings.HasPrefix(c, "{") && strings.HasSuffix(c, "}") {
			raw = []string{c}
		}
	}
	var out []ToolCall
	for _, j := range raw {
		var v struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal([]byte(j), &v) != nil || v.Arguments == nil ||
			!slices.ContainsFunc(known, func(t ToolDef) bool { return t.Function.Name == v.Name }) {
			continue
		}
		tc := ToolCall{ID: "call_" + randID(4), Type: "function"}
		tc.Function.Name, tc.Function.Arguments = v.Name, string(v.Arguments)
		out = append(out, tc)
	}
	return out
}

// call runs the permission gate, hooks and the tool. Errors become tool results for the model.
func (r *run) call(ctx context.Context, s *Session, c ToolCall) *Msg {
	rt := r.rt
	name := c.Function.Name
	out := &Msg{}
	fail := func(err error) *Msg { out.Content = "error: " + err.Error(); return out }
	if ctx.Err() != nil {
		return fail(errors.New("cancelled by user"))
	}
	var a Args
	mcpTool := strings.HasPrefix(name, "mcp__")
	if err := json.Unmarshal([]byte(c.Function.Arguments), &a); err != nil && !mcpTool {
		return fail(fmt.Errorf("arguments are not valid JSON: %w", err))
	}
	if !slices.ContainsFunc(r.tools(s, nil), func(t ToolDef) bool { return t.Function.Name == name }) {
		return fail(fmt.Errorf("tool %q is not available in %s mode", name, s.Mode))
	}
	var paths []string
	var rel string
	switch name {
	case "read", "write", "edit", "multi_edit":
		p, err := relPath(s.Root, a.Path)
		if err != nil {
			return fail(err)
		}
		real, err := realRel(s.Root, p)
		if err != nil {
			return fail(err)
		}
		rel, paths = real, []string{p, real}
	}
	cmd := ""
	if name == "shell" {
		cmd = a.Command
	}
	decision, why := decide(rt.srv.cfg, s.Mode, name, paths, cmd)
	if decision == Deny {
		return fail(errors.New("denied: " + why))
	}
	var preview, before, next string
	exists := false
	if name == "write" || name == "edit" || name == "multi_edit" {
		b, err := readFile(s.Root, rel)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
		exists, before = err == nil, string(b)
		if next, err = planEdit(name, a, before); err != nil {
			return fail(err)
		}
		preview = redact(unified(rel, before, next))
	}
	rt.mu.Lock()
	approved := rt.always[r.sid+" "+name]
	rt.mu.Unlock()
	if decision == Ask && !approved {
		rep, err := rt.wait(ctx, r.sid, "approval", map[string]any{"tool": name, "args": redact(c.Function.Arguments), "diff": preview})
		if err != nil {
			return fail(errors.New("cancelled by user"))
		}
		if !rep.Allow {
			return fail(errors.New("the user denied this call"))
		}
		if rep.Always {
			rt.mu.Lock()
			rt.always[r.sid+" "+name] = true
			rt.mu.Unlock()
		}
	}
	if reason := rt.hook(ctx, "PreToolUse", name, s, map[string]any{"tool_input": json.RawMessage(c.Function.Arguments)}); reason != "" {
		return fail(errors.New("blocked by PreToolUse hook: " + reason))
	}
	emit := func(t string) { rt.srv.bus.Emit(r.sid, "term", map[string]string{"text": redact(t)}) }
	rt.srv.bus.Emit(r.sid, "tool", map[string]any{"name": name, "args": redact(clip(c.Function.Arguments, 200))})
	var text string
	var err error
	switch name {
	case "read":
		var b []byte
		if b, err = readFile(s.Root, rel); err == nil {
			text = numbered(string(b), a.Offset, a.Limit)
		}
	case "write", "edit", "multi_edit":
		// the file may have changed while the approval was open
		cur, e := readFile(s.Root, rel)
		if (e == nil) != exists || string(cur) != before {
			return fail(errors.New("file changed while waiting for approval; read it again"))
		}
		if err = rt.srv.store().Snapshot(r.sid, r.turn, s.Root, rel); err == nil {
			if err = writeFile(s.Root, rel, []byte(next)); err == nil {
				text, out.Diff = "ok: "+rel+" updated", preview
				rt.srv.bus.Emit(r.sid, "diff", nil)
			}
		}
	case "glob":
		text, err = globFiles(ctx, rt.srv.cfg, s.Root, a.Pattern)
	case "grep":
		text, err = grepFiles(ctx, rt.srv.cfg, s.Root, a.Pattern, a.Include)
	case "shell":
		emit("$ " + a.Command + "\n")
		if a.Background {
			var id string
			id, err = rt.procs.Start(s.Root, a.Command, a.Shell, emit)
			text = "started background process " + id
		} else {
			t := time.Duration(a.Timeout) * time.Second
			if t <= 0 {
				t = 2 * time.Minute
			}
			text, err = rt.procs.Run(ctx, s.Root, a.Command, a.Shell, min(t, 10*time.Minute), emit)
		}
		rt.srv.bus.Emit(r.sid, "diff", nil)
	case "proc":
		var p *proc
		if p, err = rt.procs.get(a.ID); err == nil {
			if a.Kill {
				err = rt.procs.Kill(a.ID)
			}
			text = p.out.String()
		}
	case "web_fetch":
		text, err = webFetch(ctx, a.URL)
	case "todo":
		if err = rt.setTodos(r.sid, a.Todos); err == nil {
			text = "ok"
		}
	case "ask_user":
		var rep Reply
		rep, err = rt.wait(ctx, r.sid, "ask", map[string]any{"question": a.Question, "options": a.Options})
		text = rep.Text
	case "remember":
		if err = rt.srv.store().addNote(clip(a.Note, 1900), false); err == nil {
			text = "saved"
		}
	case "skill":
		text, err = skillBody(rt.srv.home, s.Root, a.Name)
	case "task":
		text, err = r.subagent(ctx, s, a)
	default:
		var images []Attachment
		text, images, err = rt.srv.mcp.Call(ctx, name, json.RawMessage(c.Function.Arguments))
		out.Attachments = images
	}
	if err != nil {
		text += "\nerror: " + err.Error()
	}
	out.Content = clip(redact(text), min(64<<10, max(2000, r.info.budget()))) // about 1/4 of the context
	rt.hook(ctx, "PostToolUse", name, s, map[string]any{"tool_response": out.Content})
	return out
}

// subagent runs an isolated loop (optionally forked from the parent context) with a tool allowlist.
func (r *run) subagent(ctx context.Context, s *Session, a Args) (string, error) {
	rt := r.rt
	allow := a.Tools
	if len(allow) == 0 {
		allow = []string{"read", "glob", "grep"}
	}
	allow = slices.DeleteFunc(allow, func(n string) bool { return n == "task" }) // no recursion
	sub := *r
	sub.agent, sub.ultra = true, nil
	tools := sub.tools(s, allow)
	id := randID(4)
	lane := func(state, text string) {
		rt.srv.bus.Emit(r.sid, "agent", map[string]string{"id": id, "name": a.Description, "state": state, "text": redact(text)})
	}
	var msgs []map[string]any
	if a.Fork {
		p := s.path(s.Head)
		if len(p) > 0 && len(p[len(p)-1].Calls) > 0 {
			p = p[:len(p)-1]
		}
		req, err := sub.assemble(s, p, tools, 1)
		if err != nil {
			return "", err
		}
		msgs = req.Msgs[1:] // it gets a system message of its own
	}
	msgs = append([]map[string]any{{"role": "system", "content": sub.system(s, tools, r.info.budget()) + "\nYou are a subagent. Finish the task and reply with the result."}}, msgs...)
	msgs = append(msgs, map[string]any{"role": "user", "content": a.Prompt})
	lane("start", a.Prompt)
	defer rt.hook(context.WithoutCancel(ctx), "SubagentStop", "", s, map[string]any{"agent_id": id})
	for step := 0; step < 10; step++ {
		m, err := rt.complete(ctx, request{up: r.up, info: r.info, model: r.model, effort: r.effort, msgs: msgs, tools: tools,
			params: r.in.Params, onDelta: func(t, _ string) { lane("delta", t) }})
		if err != nil {
			lane("error", err.Error())
			return "", err
		}
		asText := false
		if len(m.Calls) == 0 {
			m.Calls = textCalls(m.Content, tools)
			asText = m.Calls != nil
		}
		if len(m.Calls) == 0 {
			lane("done", m.Content)
			return m.Content, nil
		}
		m.ID, m.TextCalls = "a"+randID(4), asText
		turn := []*Msg{m}
		for _, c := range m.Calls {
			if !slices.ContainsFunc(tools, func(t ToolDef) bool { return t.Function.Name == c.Function.Name }) {
				turn = append(turn, &Msg{Role: "tool", CallID: c.ID, Name: c.Function.Name, Content: "error: tool not allowed for this subagent"})
				continue
			}
			lane("tool", c.Function.Name)
			res := sub.call(ctx, s, c)
			res.Role, res.CallID, res.Name = "tool", c.ID, c.Function.Name
			turn = append(turn, res)
		}
		msgs = append(msgs, wire(turn, senses{})...)
	}
	lane("error", "step limit")
	return "", errors.New("subagent hit its step limit")
}

func decodeImage(mime, b64 string) (Attachment, bool) {
	if !strings.HasPrefix(mime, "image/") || len(b64) > 8<<20 {
		return Attachment{}, false
	}
	if _, err := base64.StdEncoding.DecodeString(b64); err != nil {
		return Attachment{}, false
	}
	return Attachment{Type: "image", Name: "tool image", Mime: mime, Data: b64}, true
}
