// Channels tell a messenger what happens here, and let one paired chat answer: Telegram, Discord, a webhook, or an
// MCP server that bridges another one. All of them are off until the user turns them on.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ChannelConfig is kept in access.json. The keys are in the vault.
type ChannelConfig struct {
	On     bool   `json:"on"`
	To     string `json:"to,omitempty"`     // the chat, the Discord channel or the webhook's address
	User   string `json:"user,omitempty"`   // the only one who is listened to
	Server string `json:"server,omitempty"` // the MCP server, and its tool that sends
	Tool   string `json:"tool,omitempty"`
}

// messenger is one way out of the app and, where it can listen, back in.
type messenger interface {
	send(ctx context.Context, n news) error
	// listen hands over what arrives until ctx ends, and nothing whenever the service answers.
	listen(ctx context.Context, got func(chat, user, text string)) error
}

type news struct {
	Event   string `json:"event"` // approval, question, done, failed, schedule, test, reply
	Session string `json:"session,omitempty"`
	Title   string `json:"title,omitempty"`
	ID      string `json:"id,omitempty"` // names the approval or question in an answer
	Text    string `json:"text"`
	At      int64  `json:"at"`
}

// later asks for a pause, as a service does that got too many requests.
type later struct{ wait time.Duration }

func (l later) Error() string { return "too many messages; the service asks for a pause" }

type channel struct {
	kind  string
	cfg   ChannelConfig
	m     messenger
	stop  context.CancelFunc
	out   chan news
	mute  string   // why sending failed
	deaf  string   // why listening failed
	at    string   // the session that plain text goes to
	list  []string // the sessions as they were last listed
	code  string   // pairs the chat that sends it
	until time.Time
	tries int
}

type Channels struct {
	srv    *Server
	mu     sync.Mutex
	live   map[string]*channel
	events chan busEvent
	quit   context.CancelFunc
	busy   sync.WaitGroup
}

type busEvent struct {
	sid, typ string
	data     []byte
}

var (
	channelKinds = []string{"telegram", "discord", "webhook", "mcp"}
	chatClient   = &http.Client{Timeout: 75 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	telegramAPI = "https://api.telegram.org" // tests point these at themselves
	discordAPI  = "https://discord.com/api/v10"
	discordWait = 4 * time.Second
	longRun     = 30 * time.Second // a run shorter than this is not worth a message
)

// Start turns on the channels the user has set up.
func (c *Channels) Start(s *Server) {
	ctx, quit := context.WithCancel(context.Background())
	c.mu.Lock()
	c.live, c.events, c.quit = map[string]*channel{}, make(chan busEvent, 64), quit
	c.mu.Unlock()
	s.bus.tap(func(sid, typ string, data []byte) {
		if typ == "approval" || typ == "ask" || typ == "status" || typ == "schedule" {
			select {
			case c.events <- busEvent{sid, typ, data}:
			default: // the messenger is far behind; the app itself still shows everything
			}
		}
	})
	c.busy.Go(func() { c.follow(ctx) })
	for _, kind := range channelKinds {
		c.open(kind)
	}
}

func (c *Channels) Close() {
	c.mu.Lock()
	if c.quit != nil {
		c.quit()
	}
	for _, x := range c.live {
		x.stop()
	}
	c.live = nil
	c.mu.Unlock()
	c.busy.Wait()
}

// open starts a channel anew with the settings it has now.
func (c *Channels) open(kind string) {
	cfg := c.srv.doors.channel(kind)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live == nil {
		return
	}
	old := c.live[kind]
	if old != nil {
		old.stop()
		delete(c.live, kind)
	}
	if !cfg.On {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	x := &channel{kind: kind, cfg: cfg, stop: stop, out: make(chan news, 32)}
	c.live[kind] = x
	if old != nil {
		x.at, x.list, x.code, x.until, x.tries = old.at, old.list, old.code, old.until, old.tries
	}
	var err error
	if x.m, err = c.messenger(kind, cfg); err != nil {
		x.mute = redact(err.Error())
		return
	}
	c.busy.Go(func() { c.speak(ctx, x) })
	c.busy.Go(func() { c.hear(ctx, x) })
}

func (c *Channels) messenger(kind string, cfg ChannelConfig) (messenger, error) {
	key := ""
	if kind != "mcp" && c.srv.vault.has(kind) {
		var err error
		if key, err = c.srv.vault.get(kind); err != nil {
			return nil, err
		}
	}
	switch {
	case kind == "webhook":
		return &webhook{cfg.To, key}, nil
	case kind == "mcp":
		return &bridge{c.srv.mcp, cfg}, nil
	case key == "":
		return nil, errors.New("the bot's token is missing")
	case kind == "telegram":
		return &telegram{token: key, chat: cfg.To}, nil
	}
	return &discord{key, cfg.To}, nil
}

// fault keeps or clears the reason why a channel does not work.
func (c *Channels) fault(where *string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if *where = ""; err != nil {
		*where = redact(err.Error())
	}
}

// speak sends what waits, one after the other, and tries again when the service cannot be reached.
func (c *Channels) speak(ctx context.Context, x *channel) {
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-x.out:
			for try := range 4 {
				err := x.m.send(ctx, n)
				if ctx.Err() != nil {
					return
				}
				if c.fault(&x.mute, err); err == nil {
					break
				}
				wait := 2 * time.Second << try
				if l, ok := errors.AsType[later](err); ok {
					wait = min(l.wait, 5*time.Minute)
				}
				if sleep(ctx, wait) != nil {
					return
				}
			}
		}
	}
}

func (c *Channels) hear(ctx context.Context, x *channel) {
	for wait := time.Second; ; wait = min(2*wait, 5*time.Minute) {
		began := time.Now()
		err := x.m.listen(ctx, func(chat, user, text string) {
			if user == "" { // the service answered
				c.fault(&x.deaf, nil)
				return
			}
			c.heard(x, chat, user, text)
		})
		if ctx.Err() != nil || err == nil { // nil: it cannot listen
			return
		}
		c.fault(&x.deaf, err)
		if time.Since(began) > 2*time.Minute {
			wait = time.Second
		}
		if l, ok := errors.AsType[later](err); ok {
			wait = max(wait, min(l.wait, 5*time.Minute))
		}
		if sleep(ctx, wait) != nil {
			return
		}
	}
}

// tell puts a message in the queue of a channel. A full queue drops it.
func (x *channel) tell(n news) {
	n.At, n.Text = time.Now().Unix(), redact(strings.TrimSpace(n.Text))
	select {
	case x.out <- n:
	default:
	}
}

// ---- what is told ----

func (c *Channels) follow(ctx context.Context) {
	began := map[string]time.Time{}
	for {
		var e busEvent
		select {
		case <-ctx.Done():
			return
		case e = <-c.events:
		}
		var in struct {
			Data struct {
				ID, Tool, Args, Diff, Why, Question, Error, Agent, Name, Text string
				Options                                                       []string
				Running, OK                                                   bool
			}
		}
		if err := json.Unmarshal(e.data, &in); err != nil {
			logger.Error("an event did not reach the channels", "type", e.typ, "error", err)
			continue
		}
		d := in.Data
		n := news{Session: e.sid, ID: d.ID[:min(len(d.ID), 6)]}
		var took time.Duration
		if e.typ == "status" {
			if d.Running {
				began[e.sid] = time.Now()
				continue
			}
			if at, ok := began[e.sid]; ok {
				took = time.Since(at)
			}
			delete(began, e.sid)
			if d.Error == "" && took < longRun {
				continue
			}
		}
		c.mu.Lock()
		idle := len(c.live) == 0
		c.mu.Unlock()
		if idle {
			continue
		}
		var sess *Session
		if e.typ != "schedule" {
			var err error
			if sess, err = c.srv.store().Load(e.sid); err != nil || e.typ == "status" && sess.Job != nil {
				continue // what a helper did is told by the session it works for
			}
			n.Title = sess.Title
		}
		who := cmp.Or(d.Agent, "The agent")
		switch e.typ {
		case "approval":
			n.Event = "approval"
			n.Text = fmt.Sprintf("“%s” is waiting. %s wants to use %s:\n%s", n.Title, who, d.Tool, clip(cmp.Or(d.Diff, d.Args), 1000))
			if d.Why != "" {
				n.Text += "\nTake care: " + d.Why
			}
			if c.srv.doors.approves() {
				n.Text += fmt.Sprintf("\n\nReply “allow %s” or “deny %s”.", n.ID, n.ID)
			} else {
				n.Text += "\n\nAnswer it in the app; approving from here is switched off."
			}
		case "ask":
			n.Event = "question"
			n.Text = fmt.Sprintf("“%s” asks: %s", n.Title, d.Question)
			for _, o := range d.Options {
				n.Text += "\n• " + o
			}
			n.Text += fmt.Sprintf("\n\nReply “answer %s” and your answer.", n.ID)
		case "status":
			said, _ := sess.lastWords()
			n.Event, n.Text = "done", fmt.Sprintf("“%s” is done after %s.\n%s", n.Title, took.Round(time.Second), clip(said, 1200))
			if d.Error != "" {
				n.Event, n.Text = "failed", fmt.Sprintf("“%s” stopped: %s", n.Title, clip(d.Error, 600))
			}
		case "schedule":
			n.Event, n.Title, n.Text = "schedule", d.Name, fmt.Sprintf("Scheduled task “%s” is done.\n%s", d.Name, clip(d.Text, 1200))
			if !d.OK {
				n.Text = fmt.Sprintf("Scheduled task “%s” failed: %s", d.Name, clip(d.Text, 600))
			}
		}
		c.mu.Lock()
		for _, x := range c.live {
			if x.kind != "webhook" && x.cfg.User == "" { // nobody is paired yet
				continue
			}
			if e.sid != "" {
				x.at = e.sid
			}
			x.tell(n)
		}
		c.mu.Unlock()
	}
}

// ---- what is heard ----

const channelHelp = `Write anything to steer the current session.
list – sessions, use 2 – make one the current one, stop – stop it
allow ID, deny ID – answer an approval, answer ID text – answer a question`

// heard takes a message from a channel. Only the paired chat gets a reaction.
func (c *Channels) heard(x *channel, chat, user, text string) {
	text = strings.TrimSpace(text)
	if text == "" || user == "" {
		return
	}
	c.mu.Lock()
	paired := x.cfg.User != "" && x.cfg.User == user && (x.cfg.To == "" || x.cfg.To == chat)
	if x.code != "" && time.Now().Before(x.until) {
		said := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, "/start"), "pair"))
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(said)), []byte(x.code)) == 1 {
			x.code, x.cfg.User, x.cfg.To = "", user, chat
			cfg := x.cfg
			c.mu.Unlock()
			if err := c.srv.doors.setChannel(x.kind, cfg); err != nil {
				c.fault(&x.mute, err)
				return
			}
			c.open(x.kind) // with the chat it now writes to
			c.mu.Lock()
			if x = c.live[x.kind]; x != nil {
				x.tell(news{Event: "reply", Text: "This chat is paired with Llamaboard-go.\n" + channelHelp})
			}
			c.mu.Unlock()
			return
		}
		if !paired {
			if x.tries++; x.tries >= 10 { // somebody is guessing
				x.code = ""
			}
		}
	}
	c.mu.Unlock()
	if paired {
		if say := c.command(x, text); say != "" {
			x.tell(news{Event: "reply", Text: say})
		}
	}
}

// command carries out what the paired user wrote and says how it went.
func (c *Channels) command(x *channel, text string) string {
	rt := c.srv.agents
	c.mu.Lock()
	at := x.at
	c.mu.Unlock()
	word, rest, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
	rest = strings.TrimSpace(rest)
	done := func(err error, say string) string {
		if err != nil {
			return "That did not work: " + err.Error()
		}
		return say
	}
	switch word = strings.ToLower(word); {
	case (word == "help" || word == "start") && rest == "":
		return channelHelp
	case word == "list" && rest == "":
		all, err := c.srv.store().List()
		if err != nil {
			return done(err, "")
		}
		all = slices.DeleteFunc(all, func(m Meta) bool { return m.Job != nil })
		say, ids := []string{}, []string{}
		for i, m := range all[:min(len(all), 10)] {
			state := ""
			if rt.Running(m.ID) {
				state = " – running"
			}
			if len(rt.Pending(m.ID)) > 0 {
				state = " – needs you"
			}
			if m.ID == at {
				state += " (current)"
			}
			say, ids = append(say, fmt.Sprintf("%d. %s%s", i+1, m.Title, state)), append(ids, m.ID)
		}
		if len(ids) == 0 {
			return "This project has no sessions yet."
		}
		c.mu.Lock()
		x.list = ids
		c.mu.Unlock()
		return strings.Join(say, "\n")
	case word == "use" && rest != "":
		n, err := strconv.Atoi(rest)
		c.mu.Lock()
		defer c.mu.Unlock()
		if err != nil || n < 1 || n > len(x.list) {
			return "Send list first, then use and a number from it."
		}
		x.at = x.list[n-1]
		return "What you write now goes to number " + rest + "."
	case word == "stop" && rest == "":
		if at == "" || !rt.Running(at) {
			return "Nothing is running in the current session."
		}
		rt.Cancel(at)
		return "Stopping."
	case (word == "allow" || word == "deny" || word == "answer") && looksID.MatchString(rest):
		id, say, _ := strings.Cut(rest, " ")
		kind, r := "approval", Reply{Allow: word == "allow"}
		if word == "answer" {
			if kind, r = "ask", (Reply{Text: strings.TrimSpace(say)}); r.Text == "" {
				return "The answer is missing."
			}
		} else if !c.srv.doors.approves() {
			return "Approving from here is switched off in the app."
		}
		full, err := rt.pendingID(kind, id)
		if err == nil {
			err = rt.Reply(full, r)
		}
		return done(err, "OK.")
	}
	if at == "" {
		return "There is no current session. Send list, then use and a number."
	}
	busy := rt.Running(at)
	return done(rt.steer(at, note{"", text}, false), map[bool]string{true: "It reads this at its next step.", false: "Sent."}[busy])
}

var looksID = regexp.MustCompile(`^[0-9a-f]{6}( |$)`)

// pendingID finds the open question whose id starts like this.
func (rt *Runtime) pendingID(kind, start string) (string, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	found := ""
	for id, p := range rt.pend {
		if d, _ := p.data.(map[string]any); d["kind"] == kind && strings.HasPrefix(id, start) {
			if found != "" {
				return "", errors.New("more than one question has this number")
			}
			found = id
		}
	}
	if found == "" {
		return "", errors.New("nothing with this number is waiting any more")
	}
	return found, nil
}

// ---- Telegram ----

type telegram struct {
	token, chat string
	next        int64
}

func (t *telegram) call(ctx context.Context, method string, in, out any) error {
	res := struct{ Result any }{out}
	return post(ctx, telegramAPI+"/bot"+t.token+"/"+method, nil, in, &res)
}

func (t *telegram) send(ctx context.Context, n news) error {
	return t.call(ctx, "sendMessage", map[string]any{"chat_id": t.chat, "text": clip(n.Text, 3500), "link_preview_options": map[string]bool{"is_disabled": true}}, nil)
}

func (t *telegram) listen(ctx context.Context, got func(chat, user, text string)) error {
	poll := func(offset int64, wait int) (n int64, err error) {
		var list []struct {
			ID      int64 `json:"update_id"`
			Message struct {
				Text string
				Chat struct {
					ID   int64
					Type string
				}
				From struct{ ID int64 }
			}
		}
		err = t.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": wait, "allowed_updates": []string{"message"}}, &list)
		for _, u := range list {
			n = u.ID + 1
			if wait > 0 && u.Message.Chat.Type == "private" { // in a group others would read along
				got(strconv.FormatInt(u.Message.Chat.ID, 10), strconv.FormatInt(u.Message.From.ID, 10), u.Message.Text)
			}
		}
		return max(n, offset), err
	}
	if t.next == 0 { // what was written while the app was closed is not carried out now
		n, err := poll(-1, 0)
		if err != nil {
			return err
		}
		t.next = max(n, 1)
	}
	for {
		n, err := poll(t.next, 50)
		if t.next = n; err != nil {
			return err
		}
		got("", "", "")
	}
}

// ---- Discord ----

type discord struct{ token, channel string }

func (d *discord) head() map[string]string {
	return map[string]string{"Authorization": "Bot " + d.token, "User-Agent": "DiscordBot (localhost, 1.0)"}
}

func (d *discord) send(ctx context.Context, n news) error {
	return post(ctx, discordAPI+"/channels/"+url.PathEscape(d.channel)+"/messages", d.head(),
		map[string]any{"content": clip(n.Text, 1800), "allowed_mentions": map[string]any{"parse": []string{}}}, nil)
}

func (d *discord) listen(ctx context.Context, got func(chat, user, text string)) error {
	last, began := "", false
	for {
		q := "?limit=1"
		if last != "" {
			q = "?limit=50&after=" + last
		}
		var list []struct {
			ID, Content string
			Author      struct {
				ID  string
				Bot bool
			}
		}
		if err := post(ctx, discordAPI+"/channels/"+url.PathEscape(d.channel)+"/messages"+q, d.head(), nil, &list); err != nil {
			return err
		}
		for _, m := range slices.Backward(list) { // the newest comes first
			if last = m.ID; began && !m.Author.Bot {
				got(d.channel, m.Author.ID, m.Content)
			}
		}
		began = true
		got("", "", "")
		if err := sleep(ctx, discordWait); err != nil {
			return err
		}
	}
}

// ---- webhook ----

type webhook struct{ url, key string }

// send posts the message as JSON. With a key the receiver can check the signature, as it does for GitHub's webhooks.
func (h *webhook) send(ctx context.Context, n news) error {
	head := map[string]string{"User-Agent": "llamaboard-go"}
	if h.key != "" {
		b, _ := json.Marshal(n)
		mac := hmac.New(sha256.New, []byte(h.key))
		mac.Write(b)
		head["X-Signature-256"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	return post(ctx, h.url, head, n, nil)
}

func (h *webhook) listen(context.Context, func(chat, user, text string)) error { return nil }

func checkHook(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Scheme != "https" && !(u.Scheme == "http" && isLocalHost(u.Hostname())) {
		return errors.New("give an https address; http only works on this computer or network")
	}
	return nil
}

// post sends JSON, or asks with GET when there is none.
func post(ctx context.Context, to string, head map[string]string, in, out any) error {
	method, body := "GET", io.Reader(nil)
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		method, body = "POST", bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, to, body)
	if err != nil {
		return errors.New("the address is not valid")
	}
	r.Header.Set("Content-Type", "application/json")
	for k, v := range head {
		r.Header.Set(k, v)
	}
	res, err := chatClient.Do(r)
	if err != nil {
		if u, ok := errors.AsType[*url.Error](err); ok { // its text would repeat the address, which can hold the key
			err = u.Err
		}
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	switch {
	case err != nil:
		return err
	case res.StatusCode == http.StatusTooManyRequests:
		var d struct { // Discord says it at the top, Telegram one level down
			Retry      float64 `json:"retry_after"`
			Parameters struct {
				Retry float64 `json:"retry_after"`
			}
		}
		json.Unmarshal(b, &d)
		return later{time.Duration(max(d.Retry, d.Parameters.Retry, 1) * float64(time.Second))}
	case res.StatusCode >= 300:
		return fmt.Errorf("the service answered %s: %s", res.Status, clip(string(b), 200))
	case out == nil:
		return nil
	}
	return json.Unmarshal(b, out)
}

// ---- a bridge over MCP ----

// bridge speaks through a tool of an MCP server. What the server hears arrives as a notification, see overhear.
type bridge struct {
	mcp *MCP
	cfg ChannelConfig
}

func (b *bridge) send(ctx context.Context, n news) error {
	args, _ := json.Marshal(map[string]string{"chat_id": b.cfg.To, "text": clip(n.Text, 3500)})
	text, _, err := b.mcp.Call(ctx, toolID(b.cfg.Server, cmp.Or(b.cfg.Tool, "reply")), args)
	if err != nil && text != "" {
		return fmt.Errorf("%w: %s", err, clip(text, 200))
	}
	return err
}

func (b *bridge) listen(context.Context, func(chat, user, text string)) error { return nil }

const channelNote = "notifications/claude/channel"

// overhear passes on what a channel server hears. The SDK does not know this notification and would drop it.
// shortcut: only for local servers, the SDK's HTTP connection cannot be wrapped; wrap it once the SDK allows that.
type overhear struct {
	mcp.Transport
	got func(json.RawMessage)
}

func (o overhear) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := o.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &overheard{c, o.got}, nil
}

type overheard struct {
	mcp.Connection
	got func(json.RawMessage)
}

func (o *overheard) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		m, err := o.Connection.Read(ctx)
		if r, ok := m.(*jsonrpc.Request); ok && err == nil && r.Method == channelNote && !r.IsCall() {
			o.got(r.Params)
			continue
		}
		return m, err
	}
}

// bridged takes a channel notification from an MCP server.
func (c *Channels) bridged(server string, params json.RawMessage) {
	var in struct {
		Content string
		Meta    map[string]any
	}
	if json.Unmarshal(params, &in) != nil {
		return
	}
	c.mu.Lock()
	x := c.live["mcp"]
	c.mu.Unlock()
	if x == nil || x.cfg.Server != server {
		return
	}
	field := func(names ...string) string {
		for _, n := range names {
			if v, ok := in.Meta[n]; ok && v != nil {
				return fmt.Sprint(v)
			}
		}
		return ""
	}
	chat := field("chat_id", "chat", "channel_id")
	c.heard(x, chat, cmp.Or(field("user_id", "sender", "user"), chat), in.Content)
}

// ---- settings ----

func (c *Channels) list() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []map[string]any{}
	for _, kind := range channelKinds {
		cfg := c.srv.doors.channel(kind)
		one := map[string]any{"kind": kind, "on": cfg.On, "to": cfg.To, "server": cfg.Server, "tool": cfg.Tool, "paired": cfg.User != "", "key": kind != "mcp" && c.srv.vault.has(kind), "listens": kind != "webhook"}
		if x := c.live[kind]; x != nil {
			if one["error"] = cmp.Or(x.mute, x.deaf); x.code != "" && time.Now().Before(x.until) {
				one["code"], one["until"] = x.code, x.until.Unix()
			}
		}
		out = append(out, one)
	}
	return out
}

func (s *Server) channelRoutes(m *http.ServeMux) {
	c := &s.channels
	find := func(r *http.Request) (string, *channel, error) {
		kind := r.PathValue("kind")
		if !slices.Contains(channelKinds, kind) {
			return "", nil, errors.New("no such channel")
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return kind, c.live[kind], nil
	}
	m.HandleFunc("GET /api/channels", api(func(r *http.Request) (any, error) { return c.list(), nil }))
	m.HandleFunc("PUT /api/channels/{kind}", api(func(r *http.Request) (any, error) {
		kind, _, err := find(r)
		if err != nil {
			return nil, err
		}
		in, err := body[ChannelConfig](r)
		if err != nil {
			return nil, err
		}
		in.To, in.Server, in.Tool = strings.TrimSpace(in.To), strings.TrimSpace(in.Server), strings.TrimSpace(in.Tool)
		old := s.doors.channel(kind)
		switch in.User = ""; kind { // a new place needs a new pairing
		case "webhook":
			if in.On || in.To != "" {
				err = checkHook(in.To)
			}
		case "telegram":
			in.To, in.User = old.To, old.User
		case "discord":
			if _, bad := strconv.ParseUint(in.To, 10, 64); bad != nil && (in.On || in.To != "") {
				err = errors.New("the channel's ID is a number; turn on developer mode in Discord to copy it")
			}
			if in.To == old.To {
				in.User = old.User
			}
		case "mcp":
			if in.To = ""; in.Server == old.Server {
				in.To, in.User = old.To, old.User
			}
			if in.On && in.Server == "" {
				err = errors.New("choose the MCP server")
			}
		}
		if err != nil {
			return nil, err
		}
		if err := s.doors.setChannel(kind, in); err != nil {
			return nil, err
		}
		c.open(kind)
		return c.list(), nil
	}))
	m.HandleFunc("POST /api/channels/{kind}/{op}", api(func(r *http.Request) (any, error) {
		kind, x, err := find(r)
		if err != nil {
			return nil, err
		}
		if x == nil || x.m == nil {
			return nil, errors.New("turn the channel on first")
		}
		switch op := r.PathValue("op"); {
		case op == "pair" && kind != "webhook":
			c.mu.Lock()
			x.code, x.until, x.tries = randID(4), time.Now().Add(10*time.Minute), 0
			c.mu.Unlock()
		case op == "unpair":
			cfg := s.doors.channel(kind)
			if cfg.User = ""; kind != "discord" {
				cfg.To = ""
			}
			if err := s.doors.setChannel(kind, cfg); err != nil {
				return nil, err
			}
			c.open(kind)
		case op == "test":
			if kind != "webhook" && s.doors.channel(kind).User == "" {
				return nil, errors.New("pair a chat first")
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			err := x.m.send(ctx, news{Event: "test", Text: "Llamaboard-go can reach you here.", At: time.Now().Unix()})
			if c.fault(&x.mute, err); err != nil {
				return nil, err
			}
		default:
			return nil, errors.New("no such action")
		}
		return c.list(), nil
	}))
}
