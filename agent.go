package main

import (
	"bufio"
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
	Title   string `json:"title"`
	Folder  string `json:"folder,omitempty"`
	Root    string `json:"root,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Forked  string `json:"forked,omitempty"`
	Updated int64  `json:"updated,omitempty"`
	ID      string `json:"id,omitempty"`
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
}

type Session struct {
	Meta
	Msgs     []*Msg            `json:"msgs"`
	Head     string            `json:"head"`
	Todos    []Todo            `json:"todos"`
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
}

type Store struct {
	mu            sync.Mutex
	dir, projRoot string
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

func (st *Store) append(id string, r rec) error {
	p, err := st.path(id)
	if err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	return errors.Join(werr, f.Close())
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

// List reads only the meta lines, so large transcripts are never parsed.
func (st *Store) List() ([]Meta, error) {
	ents, err := os.ReadDir(st.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := []Meta{}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".jsonl")
		if !ok {
			continue
		}
		f, err := os.Open(filepath.Join(st.dir, e.Name()))
		if err != nil {
			continue
		}
		m := Meta{ID: id}
		br := bufio.NewReader(f)
		for {
			line, err := br.ReadSlice('\n')
			if strings.HasPrefix(string(line[:min(len(line), 12)]), `{"t":"meta"`) {
				var r rec
				if json.Unmarshal(line, &r) == nil && r.Meta != nil {
					m = *r.Meta
					m.ID = id
				}
			}
			for err == bufio.ErrBufferFull { // skip the rest of a long line
				_, err = br.ReadSlice('\n')
			}
			if err != nil {
				break
			}
		}
		f.Close()
		if fi, err := e.Info(); err == nil {
			m.Updated = fi.ModTime().Unix()
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated > out[j].Updated })
	return out, nil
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
	return os.Rename(p, dst)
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
	for _, x := range s.path(msg) {
		if err := st.append(n.ID, rec{T: "msg", Msg: x}); err != nil {
			return nil, err
		}
	}
	return st.Load(n.ID)
}

func (st *Store) Import(in Session) (*Session, error) {
	m := in.Meta
	m.Root, m.Mode, m.Forked = "", "ask", "" // never trust paths or permissions from a file
	n, err := st.create(m)
	if err != nil {
		return nil, err
	}
	for _, x := range in.Msgs {
		if x == nil || x.ID == "" {
			return nil, errors.New("import: message without id")
		}
		if err := st.append(n.ID, rec{T: "msg", Msg: x}); err != nil {
			return nil, err
		}
	}
	if in.Head != "" {
		if err := st.append(n.ID, rec{T: "head", ID: in.Head}); err != nil {
			return nil, err
		}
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
		if m.Role == "user" {
			out = append(out, map[string]any{"msg": m.ID, "text": clip(m.Content, 80), "files": len(n[m.ID]), "ts": m.TS})
		}
	}
	return out
}

func (s *Session) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n", s.Title)
	for _, m := range s.path(s.Head) {
		fmt.Fprintf(&b, "\n## %s %s\n\n%s\n", m.Role, m.Name, m.Content)
		for _, c := range m.Calls {
			fmt.Fprintf(&b, "\n```\n%s %s\n```\n", c.Function.Name, c.Function.Arguments)
		}
	}
	return b.String()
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

func (b *Bus) ServeSSE(w http.ResponseWriter, r *http.Request) {
	c := make(chan []byte, busDepth)
	b.mu.Lock()
	b.subs[c] = true
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.subs, c)
		b.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	io.WriteString(w, ": ok\n\n")
	rc.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			io.WriteString(w, ": ping\n\n")
		case d, ok := <-c:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", d)
		}
		if rc.Flush() != nil {
			return
		}
	}
}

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

var samplingKeys = []string{"temperature", "top_p", "top_k", "min_p", "repeat_penalty", "seed", "max_tokens", "stop", "grammar", "json_schema", "model"}

type SendReq struct {
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments"`
	Parent      *string      `json:"parent"`
	Regenerate  bool         `json:"regenerate"`
	Continue    string       `json:"continue"` // id of a reply to extend
	Params      Params       `json:"params"`
	Agent       bool         `json:"agent"`
	System      string       `json:"system"`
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
	srv     *Server
	procs   Procs
	mu      sync.Mutex
	runs    map[string]context.CancelFunc
	pend    map[string]*pending
	inbox   map[string][]string
	always  map[string]bool // "sid tool" approved for this process lifetime
	ctxUsed int
}

var errBusy = errors.New("session is busy")

func NewRuntime(s *Server) *Runtime {
	return &Runtime{srv: s, runs: map[string]context.CancelFunc{}, pend: map[string]*pending{},
		inbox: map[string][]string{}, always: map[string]bool{}}
}

func (rt *Runtime) NewSession(m Meta) (*Session, error) {
	s, err := rt.srv.store.create(m)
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

func (rt *Runtime) CtxUsed() int { rt.mu.Lock(); defer rt.mu.Unlock(); return rt.ctxUsed }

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
	if err := rt.srv.store.append(sid, rec{T: "msg", Msg: m}); err != nil {
		return err
	}
	rt.srv.bus.Emit(sid, "msg", m)
	return nil
}

func (rt *Runtime) Send(sid string, in SendReq) error {
	s, err := rt.srv.store.Load(sid)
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
	if in.Continue != "" {
		old := s.find(in.Continue)
		if old == nil || old.Role != "assistant" || len(old.Calls) > 0 || old.Content == "" {
			return errors.New("only a plain reply can be continued")
		}
		return rt.start(sid, func(ctx context.Context) error { return rt.extend(ctx, sid, s, old, in) })
	}
	if !in.Regenerate && strings.TrimSpace(in.Content) == "" && len(in.Attachments) == 0 {
		return errors.New("empty message")
	}
	if in.Regenerate && s.find(parent) == nil {
		return errors.New("nothing to regenerate")
	}
	return rt.start(sid, func(ctx context.Context) error {
		turn := parent
		if !in.Regenerate {
			m := &Msg{Parent: parent, Role: "user", Content: in.Content, Attachments: in.Attachments}
			if err := rt.add(sid, m); err != nil {
				return err
			}
			turn = m.ID
			if s.Title == "New session" {
				if err := rt.srv.store.Update(sid, func(x *Meta) { x.Title = clip(strings.Join(strings.Fields(in.Content), " "), 48) }); err != nil {
					return err
				}
			}
		} else {
			p := s.path(parent) // checkpoint id is the user message this reply belongs to
			for _, m := range p {
				if m.Role == "user" {
					turn = m.ID
				}
			}
			if err := rt.srv.store.append(sid, rec{T: "head", ID: parent}); err != nil {
				return err
			}
		}
		r := &run{rt: rt, sid: sid, turn: turn, in: in, agent: in.Agent}
		err := r.loop(ctx)
		rt.hook(context.WithoutCancel(ctx), "Stop", "", s, nil)
		return err
	})
}

// extend asks the model to carry on from a reply and stores the longer text as a sibling branch.
func (rt *Runtime) extend(ctx context.Context, sid string, s *Session, old *Msg, in SendReq) error {
	info, err := rt.srv.up.Info()
	if err != nil {
		return err
	}
	msgs := wire(s.path(old.ID))
	if in.System != "" {
		msgs = append([]map[string]any{{"role": "system", "content": in.System}}, msgs...)
	}
	if err := rt.srv.store.append(sid, rec{T: "head", ID: old.Parent}); err != nil {
		return err
	}
	rt.srv.bus.Emit(sid, "delta", map[string]string{"text": old.Content, "reasoning": old.Reasoning})
	m, cerr := rt.complete(ctx, msgs, nil, in.Params, func(t, th string) {
		rt.srv.bus.Emit(sid, "delta", map[string]string{"text": t, "reasoning": th})
	})
	m.Parent, m.Model = old.Parent, info.Model
	m.Content = old.Content + strings.TrimPrefix(m.Content, old.Content) // some servers echo the prefix
	m.Reasoning = old.Reasoning + m.Reasoning
	if cerr != nil && m.Content == old.Content && m.Reasoning == old.Reasoning { // nothing new arrived
		if err := rt.srv.store.append(sid, rec{T: "head", ID: old.ID}); err != nil {
			return err
		}
		return cerr
	}
	if err := rt.add(sid, m); err != nil {
		return err
	}
	return cerr
}

type run struct {
	rt        *Runtime
	sid, turn string
	in        SendReq
	agent     bool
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
	for _, f := range append(files, rt.srv.store.MemoryPath()) {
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

func (r *run) system(s *Session, tools []ToolDef, nctx int) string {
	if len(tools) == 0 {
		return r.in.System
	}
	var b strings.Builder
	if r.in.System != "" {
		b.WriteString(r.in.System + "\n\n")
	}
	fmt.Fprintf(&b, "You are a coding agent in %s. Permission mode: %s. Use tools to inspect files before changing them. Paths are relative to the project.\n", s.Root, s.Mode)
	b.WriteString("If you cannot emit native tool calls, reply with only: <tool_call>{\"name\":\"...\",\"arguments\":{...}}</tool_call>\n")
	if mem := r.rt.Memory(s.Root); mem != "" {
		b.WriteString("\n" + clip(mem, max(1000, nctx/2)) + "\n") // about 1/8 of the context
	}
	if skills := loadSkills(r.rt.srv.home, s.Root); len(skills) > 0 {
		b.WriteString("\nSkills:\n")
		for _, k := range skills {
			fmt.Fprintf(&b, "- %s: %s\n", k.Name, clip(k.Description, 100))
		}
	}
	return b.String()
}

// wire converts transcript messages to the OpenAI request format.
func wire(path []*Msg) []map[string]any {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i].Role == "summary" {
			path = path[i:]
			break
		}
	}
	out := []map[string]any{}
	asText := map[string]bool{}
	answered := map[string]bool{}
	for _, m := range path {
		if m.Role == "tool" {
			answered[m.CallID] = true
		}
	}
	for _, m := range path {
		switch m.Role {
		case "summary":
			out = append(out, map[string]any{"role": "user", "content": "Summary of the conversation so far:\n" + m.Content})
		case "tool":
			if asText[m.CallID] {
				out = append(out, map[string]any{"role": "user", "content": "<tool_response name=\"" + m.Name + "\">\n" + m.Content + "\n</tool_response>"})
			} else {
				out = append(out, map[string]any{"role": "tool", "tool_call_id": m.CallID, "content": m.Content})
			}
		case "assistant":
			w := map[string]any{"role": "assistant", "content": m.Content}
			if m.TextCalls {
				for _, c := range m.Calls {
					asText[c.ID] = true
				}
			} else if len(m.Calls) > 0 {
				calls := []ToolCall{}
				for _, c := range m.Calls {
					if answered[c.ID] { // a cancelled run can leave calls without results
						calls = append(calls, c)
					}
				}
				if len(calls) > 0 {
					w["tool_calls"] = calls
				}
			}
			out = append(out, w)
		case "user":
			text := m.Content
			var parts []map[string]any
			for _, a := range m.Attachments {
				switch a.Type {
				case "image":
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:" + a.Mime + ";base64," + a.Data}})
				case "audio":
					f := "wav"
					if strings.Contains(a.Mime, "mpeg") || strings.Contains(a.Mime, "mp3") {
						f = "mp3"
					}
					parts = append(parts, map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": a.Data, "format": f}})
				default:
					text += "\n\n```" + a.Name + "\n" + a.Data + "\n```"
				}
			}
			var content any = text
			if len(parts) > 0 {
				content = append([]map[string]any{{"type": "text", "text": text}}, parts...)
			}
			out = append(out, map[string]any{"role": "user", "content": content})
		}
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

type chunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			Calls     []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		Total int `json:"total_tokens"`
	} `json:"usage"`
	Timings *Timings        `json:"timings"`
	Error   json.RawMessage `json:"error"`
}

// complete streams one model reply. On cancel it returns what arrived so far plus the error.
func (rt *Runtime) complete(ctx context.Context, msgs []map[string]any, tools []ToolDef, params Params, onDelta func(text, reasoning string)) (*Msg, error) {
	req := map[string]any{"messages": msgs, "stream": true, "timings_per_token": true, "cache_prompt": true,
		"stream_options": map[string]any{"include_usage": true}}
	for _, k := range samplingKeys {
		if v, ok := params[k]; ok && v != nil && v != "" {
			req[k] = v
		}
	}
	if len(tools) > 0 {
		req["tools"] = tools
	}
	m := &Msg{Role: "assistant"}
	if rt.srv.up.routedModel() == "" {
		rt.srv.up.Info() // learn a router's loaded model; errors surface on the request below
	}
	start := time.Now()
	var ttft int64
	var last Timings
	res, err := rt.srv.up.do(ctx, "POST", "/v1/chat/completions", req)
	if err != nil {
		return m, err
	}
	defer res.Body.Close()
	var content, reasoning strings.Builder
	calls := map[int]*ToolCall{}
	err = readSSE(res.Body, func(data []byte) error {
		var c chunk
		if err := json.Unmarshal(data, &c); err != nil {
			return fmt.Errorf("bad stream chunk: %w", err)
		}
		if c.Error != nil {
			return errors.New("llama-server: " + string(c.Error))
		}
		if c.Timings != nil {
			last = *c.Timings
			rt.srv.up.mu.Lock()
			rt.srv.up.last = *c.Timings
			rt.srv.up.mu.Unlock()
		}
		if c.Usage != nil {
			rt.mu.Lock()
			rt.ctxUsed = c.Usage.Total
			rt.mu.Unlock()
		}
		for _, ch := range c.Choices {
			content.WriteString(ch.Delta.Content)
			reasoning.WriteString(ch.Delta.Reasoning)
			if ch.Delta.Content != "" || ch.Delta.Reasoning != "" {
				if ttft == 0 {
					ttft = max(1, time.Since(start).Milliseconds())
				}
				onDelta(ch.Delta.Content, ch.Delta.Reasoning)
			}
			for _, d := range ch.Delta.Calls {
				t := calls[d.Index]
				if t == nil {
					t = &ToolCall{ID: d.ID, Type: "function"}
					if t.ID == "" {
						t.ID = "call_" + randID(4)
					}
					calls[d.Index] = t
				}
				t.Function.Name += d.Function.Name
				t.Function.Arguments += d.Function.Arguments
			}
		}
		return nil
	})
	m.Content, m.Reasoning = content.String(), reasoning.String()
	m.Stats = &Stats{PromptN: int(last.PromptN), CacheN: int(last.CacheN), GenN: int(last.PredN),
		PromptPS: last.PromptPS, GenPS: last.PredPS, TTFTMs: ttft, ElapsedMs: time.Since(start).Milliseconds()}
	for i := 0; i < len(calls); i++ {
		if calls[i] != nil {
			m.Calls = append(m.Calls, *calls[i])
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	return m, err
}

const maxSteps = 25

func (r *run) loop(ctx context.Context) error {
	rt := r.rt
	info, err := rt.srv.up.Info()
	if err != nil {
		return err
	}
	last, same := "", 0
	failed := map[string]int{}
	for step := 0; step < maxSteps; step++ {
		rt.mu.Lock()
		notes := rt.inbox[r.sid]
		delete(rt.inbox, r.sid)
		used := rt.ctxUsed
		rt.mu.Unlock()
		s, err := rt.srv.store.Load(r.sid)
		if err != nil {
			return err
		}
		for _, n := range notes {
			m := &Msg{Parent: s.Head, Role: "user", Content: "[message from another session] " + n}
			if err := rt.add(r.sid, m); err != nil {
				return err
			}
			s.Msgs, s.Head = append(s.Msgs, m), m.ID
		}
		if step > 0 && used > info.NCtx*85/100 {
			if err := rt.compact(ctx, r.sid); err != nil {
				return err
			}
			if s, err = rt.srv.store.Load(r.sid); err != nil {
				return err
			}
		}
		tools := r.tools(s, nil)
		msgs := wire(s.path(s.Head))
		if sys := r.system(s, tools, info.NCtx); sys != "" {
			msgs = append([]map[string]any{{"role": "system", "content": sys}}, msgs...)
		}
		m, cerr := rt.complete(ctx, msgs, tools, r.in.Params, func(t, th string) {
			rt.srv.bus.Emit(r.sid, "delta", map[string]string{"text": t, "reasoning": th})
		})
		m.Parent, m.Model = s.Head, info.Model
		if len(tools) > 0 && len(m.Calls) == 0 && cerr == nil {
			m.Calls = textCalls(m.Content, tools)
			m.TextCalls = m.Calls != nil
		}
		if m.Content != "" || m.Reasoning != "" || len(m.Calls) > 0 {
			if err := rt.add(r.sid, m); err != nil {
				return err
			}
		}
		if cerr != nil {
			return cerr
		}
		if len(m.Calls) == 0 {
			return nil
		}
		parent := m.ID
		key := ""
		for _, c := range m.Calls {
			key += c.Function.Name + c.Function.Arguments
		}
		if key == last {
			same++
		} else {
			last, same = key, 0
		}
		if same == 2 { // small models can loop on a failing call until the step limit
			return errors.New("stopped: the model repeated the same tool call three times")
		}
		stuck := false
		for _, c := range m.Calls {
			res := r.call(ctx, s, c, info)
			res.Parent, res.Role, res.CallID, res.Name = parent, "tool", c.ID, c.Function.Name
			if err := rt.add(r.sid, res); err != nil {
				return err
			}
			parent = res.ID
			if strings.HasPrefix(res.Content, "error: ") {
				k := c.Function.Name + c.Function.Arguments
				failed[k]++
				stuck = stuck || failed[k] == 3
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if stuck { // catches edit/read/edit loops that the consecutive check misses
			return errors.New("stopped: the same tool call failed three times")
		}
	}
	return fmt.Errorf("stopped after %d tool steps", maxSteps)
}

// call runs the permission gate, hooks and the tool. Errors become tool results for the model.
func (r *run) call(ctx context.Context, s *Session, c ToolCall, info ServerInfo) *Msg {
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
		if err = rt.srv.store.Snapshot(r.sid, r.turn, s.Root, rel); err == nil {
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
		if err = rt.srv.store.append(r.sid, rec{T: "todo", Todos: a.Todos}); err == nil {
			rt.srv.bus.Emit(r.sid, "todo", a.Todos)
			text = "ok"
		}
	case "ask_user":
		var rep Reply
		rep, err = rt.wait(ctx, r.sid, "ask", map[string]any{"question": a.Question, "options": a.Options})
		text = rep.Text
	case "remember":
		old, _ := os.ReadFile(rt.srv.store.MemoryPath())
		err = writeAtomic(rt.srv.store.MemoryPath(), append(old, []byte("- "+redact(strings.ReplaceAll(a.Note, "\n", " "))+"\n")...), 0o600)
		text = "saved"
	case "skill":
		text, err = skillBody(rt.srv.home, s.Root, a.Name)
	case "task":
		text, err = r.subagent(ctx, s, a, info)
	default:
		var images []Attachment
		text, images, err = rt.srv.mcp.Call(ctx, name, json.RawMessage(c.Function.Arguments))
		out.Attachments = images
	}
	if err != nil {
		text += "\nerror: " + err.Error()
	}
	out.Content = clip(redact(text), max(2000, info.NCtx)) // about 1/4 of the context
	rt.hook(ctx, "PostToolUse", name, s, map[string]any{"tool_response": out.Content})
	return out
}

// subagent runs an isolated loop (optionally forked from the parent context) with a tool allowlist.
func (r *run) subagent(ctx context.Context, s *Session, a Args, info ServerInfo) (string, error) {
	rt := r.rt
	allow := a.Tools
	if len(allow) == 0 {
		allow = []string{"read", "glob", "grep"}
	}
	allow = slices.DeleteFunc(allow, func(n string) bool { return n == "task" }) // no recursion
	sub := &run{rt: rt, sid: r.sid, turn: r.turn, in: r.in, agent: true}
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
		msgs = wire(p)
	}
	msgs = append([]map[string]any{{"role": "system", "content": sub.system(s, tools, info.NCtx) + "\nYou are a subagent. Finish the task and reply with the result."}}, msgs...)
	msgs = append(msgs, map[string]any{"role": "user", "content": a.Prompt})
	lane("start", a.Prompt)
	defer rt.hook(context.WithoutCancel(ctx), "SubagentStop", "", s, map[string]any{"agent_id": id})
	for step := 0; step < 10; step++ {
		m, err := rt.complete(ctx, msgs, tools, r.in.Params, func(t, _ string) { lane("delta", t) })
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
			res := sub.call(ctx, s, c, info)
			res.Role, res.CallID, res.Name = "tool", c.ID, c.Function.Name
			turn = append(turn, res)
		}
		msgs = append(msgs, wire(turn)...)
	}
	lane("error", "step limit")
	return "", errors.New("subagent hit its step limit")
}

// compact summarizes the path into one message that later requests start from.
func (rt *Runtime) compact(ctx context.Context, sid string) error {
	s, err := rt.srv.store.Load(sid)
	if err != nil {
		return err
	}
	info, err := rt.srv.up.Info()
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, m := range wire(s.path(s.Head)) {
		c, _ := m["content"].(string)
		fmt.Fprintf(&b, "%s: %s\n", m["role"], clip(c, 1200))
	}
	if b.Len() == 0 {
		return errors.New("nothing to compact")
	}
	msgs := []map[string]any{{"role": "user", "content": "Summarize this session for continuing the work: goal, decisions, files changed, open items. Be brief.\n\n" + clip(b.String(), info.NCtx*2)}}
	m, err := rt.complete(ctx, msgs, nil, Params{"max_tokens": min(800, info.NCtx/5), "temperature": 0.2}, func(string, string) {})
	if err != nil {
		return err
	}
	if strings.TrimSpace(m.Content) == "" {
		return errors.New("model returned an empty summary; history kept")
	}
	m.Role, m.Parent, m.Reasoning, m.Calls, m.Stats = "summary", s.Head, "", nil, nil
	rt.mu.Lock()
	rt.ctxUsed = len(m.Content) / 4
	rt.mu.Unlock()
	return rt.add(sid, m)
}

func (rt *Runtime) Compact(sid string) error {
	if _, err := rt.srv.store.Load(sid); err != nil {
		return err
	}
	return rt.start(sid, func(ctx context.Context) error { return rt.compact(ctx, sid) })
}

// Context reports the token budget by section, using the server tokenizer with a 4-chars fallback.
func (rt *Runtime) Context(sid string) (any, error) {
	s, err := rt.srv.store.Load(sid)
	if err != nil {
		return nil, err
	}
	info, err := rt.srv.up.Info()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	count := func(text string) int {
		var out struct{ Tokens []any }
		if rt.srv.up.JSON(ctx, "POST", "/tokenize", map[string]any{"content": text}, &out) != nil {
			return len(text) / 4
		}
		return len(out.Tokens)
	}
	r := &run{rt: rt, sid: sid, agent: true}
	tools := r.tools(s, nil)
	tj, _ := json.Marshal(tools)
	mem := clip(rt.Memory(s.Root), max(1000, info.NCtx/2))
	sys := r.system(s, tools, info.NCtx)
	var hist, toolOut strings.Builder
	for _, m := range wire(s.path(s.Head)) {
		c := fmt.Sprint(m["content"])
		if m["role"] == "tool" {
			toolOut.WriteString(c)
		} else {
			hist.WriteString(c)
		}
	}
	memN := count(mem)
	return map[string]any{"n_ctx": info.NCtx, "parts": []map[string]any{
		{"name": "system", "tokens": max(0, count(sys)-memN)}, {"name": "memory", "tokens": memN},
		{"name": "tools", "tokens": count(string(tj))}, {"name": "messages", "tokens": count(hist.String())},
		{"name": "tool results", "tokens": count(toolOut.String())}}}, nil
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
