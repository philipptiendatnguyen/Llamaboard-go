// A look into the user's own Chrome or Edge, through the debug port the user started it with. The app starts no
// browser and brings none along.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type Browser struct {
	mu   sync.Mutex
	live map[string]*tabLink
}

type tab struct{ ID, Type, Title, URL string }

const (
	keepLines = 200              // console lines and requests kept per tab
	tabIdle   = 10 * time.Minute // a tab nobody asks about is let go
)

// direct never goes through a proxy; the port is on this computer.
var direct = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (b *Browser) tabs(ctx context.Context, port int) (out []tab, err error) {
	if port == 0 {
		return nil, errors.New("the browser connector is off; the user can turn it on in Settings")
	}
	r, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("http://127.0.0.1:%d/json/list", port), nil)
	if err != nil {
		return nil, err
	}
	res, err := direct.Do(r)
	if err != nil {
		return nil, fmt.Errorf("no browser answers on port %d; start it with --remote-debugging-port=%d and a --user-data-dir of its own", port, port)
	}
	defer res.Body.Close()
	var all []tab
	if err := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 4<<20)).Decode(&all); err != nil || res.StatusCode != 200 {
		return nil, fmt.Errorf("what answers on port %d is not a browser's debug port", port)
	}
	for _, t := range all {
		if t.Type == "page" && tabID.MatchString(t.ID) {
			out = append(out, t)
		}
	}
	return out, nil
}

var tabID = regexp.MustCompile(`^[0-9A-Za-z-]{4,64}$`)

// find picks a tab by its id or the start of it. Without one there must be a single tab, or a single local page.
func (b *Browser) find(ctx context.Context, port int, id string) (tab, error) {
	all, err := b.tabs(ctx, port)
	if err != nil {
		return tab{}, err
	}
	var fit, near []tab
	for _, t := range all {
		if id == "" || strings.HasPrefix(t.ID, id) {
			fit = append(fit, t)
			if t.local() {
				near = append(near, t)
			}
		}
	}
	if len(near) == 1 && id == "" {
		fit = near
	}
	if len(fit) != 1 {
		return tab{}, errors.New("name one tab by its id; op tabs lists them")
	}
	return fit[0], nil
}

// local reports a page that comes from this computer or network, such as one that is being developed.
func (t tab) local() bool {
	u, err := url.Parse(t.URL)
	return err == nil && (u.Scheme == "about" || (u.Scheme == "http" || u.Scheme == "https") && isLocalHost(u.Hostname()))
}

type webCall struct {
	id, method, url, kind, state string
	size                         int
}

type tabLink struct {
	conn  *websocket.Conn
	mu    sync.Mutex
	last  int
	wait  map[int]chan cdpReply
	lines []string
	calls []*webCall
	timer *time.Timer
	gone  error
}

type cdpReply struct {
	ID     int
	Method string
	Params json.RawMessage
	Result json.RawMessage
	Error  *struct{ Message string }
}

// link connects to a tab, or takes the connection that is open. The console and the requests are recorded from then on.
func (b *Browser) link(ctx context.Context, port int, id string) (*tabLink, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.live[id]; l != nil {
		l.mu.Lock()
		gone := l.gone
		l.mu.Unlock()
		if gone == nil {
			l.timer.Reset(tabIdle)
			return l, nil
		}
	}
	dial, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dial, fmt.Sprintf("ws://127.0.0.1:%d/devtools/page/%s", port, id), &websocket.DialOptions{HTTPClient: &http.Client{Transport: direct.Transport}})
	if err != nil {
		return nil, fmt.Errorf("the tab cannot be reached: %w", err)
	}
	conn.SetReadLimit(16 << 20)
	l := &tabLink{conn: conn, wait: map[int]chan cdpReply{}}
	l.timer = time.AfterFunc(tabIdle, func() { conn.CloseNow() })
	go l.read()
	for _, domain := range []string{"Runtime", "Log", "Network"} {
		if _, err := l.ask(ctx, domain+".enable", nil); err != nil {
			conn.CloseNow()
			return nil, err
		}
	}
	if b.live == nil {
		b.live = map[string]*tabLink{}
	}
	b.live[id] = l
	return l, nil
}

func (b *Browser) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range b.live {
		l.timer.Stop()
		l.conn.CloseNow()
	}
	b.live = nil
}

func (l *tabLink) ask(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	answer := make(chan cdpReply, 1)
	l.mu.Lock()
	if l.gone != nil {
		l.mu.Unlock()
		return nil, l.gone
	}
	l.last++
	id := l.last
	l.wait[id] = answer
	l.mu.Unlock()
	defer func() { l.mu.Lock(); delete(l.wait, id); l.mu.Unlock() }()
	if params == nil {
		params = struct{}{}
	}
	b, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := l.conn.Write(context.WithoutCancel(ctx), websocket.MessageText, b); err != nil { // a cancelled write would close the connection
		return nil, err
	}
	select {
	case r, ok := <-answer:
		if !ok {
			return nil, errors.New("the tab was closed")
		}
		if r.Error != nil {
			return nil, errors.New("the browser says: " + r.Error.Message)
		}
		return r.Result, nil
	case <-ctx.Done():
		return nil, errors.New("the tab did not answer in time; it may be stopped in its debugger")
	}
}

func (l *tabLink) read() {
	for {
		_, b, err := l.conn.Read(context.Background())
		if err != nil {
			l.mu.Lock()
			l.gone = errors.New("the tab was closed")
			for _, c := range l.wait {
				close(c)
			}
			clear(l.wait)
			l.mu.Unlock()
			return
		}
		var m cdpReply
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		l.mu.Lock()
		if m.Method != "" {
			l.note(m.Method, m.Params)
		} else if c := l.wait[m.ID]; c != nil {
			c <- m
			delete(l.wait, m.ID)
		}
		l.mu.Unlock()
	}
}

type remoteValue struct {
	Type, Description string
	Value             any
}

func (v remoteValue) String() string {
	if s, ok := v.Value.(string); ok {
		return s
	}
	if v.Value != nil {
		return string(jsonOf(v.Value))
	}
	return cmp.Or(v.Description, v.Type)
}

type thrown struct {
	Text       string
	URL        string
	LineNumber int
	Exception  remoteValue
}

func (t thrown) String() string {
	return strings.TrimSpace(t.Text + " " + cmp.Or(t.Exception.Description, t.Exception.String()))
}

// note records an event. It needs the lock.
func (l *tabLink) note(method string, params json.RawMessage) {
	line := func(kind, text string) {
		if l.lines = append(l.lines, kind+": "+clip(text, 2000)); len(l.lines) > keepLines {
			l.lines = append(l.lines[:0], l.lines[len(l.lines)-keepLines:]...)
		}
	}
	var p struct {
		Type             string
		Args             []remoteValue
		ExceptionDetails thrown
		Entry            struct{ Level, Text, URL string }
		RequestID        string `json:"requestId"`
		Request          struct{ Method, URL string }
		Response         struct {
			Status   int
			MimeType string
		}
		Length    float64 `json:"encodedDataLength"`
		ErrorText string
	}
	if json.Unmarshal(params, &p) != nil {
		return
	}
	call := func() *webCall {
		for i := len(l.calls) - 1; i >= 0; i-- {
			if l.calls[i].id == p.RequestID {
				return l.calls[i]
			}
		}
		return &webCall{} // from before the app looked
	}
	switch method {
	case "Runtime.consoleAPICalled":
		words := []string{}
		for _, a := range p.Args {
			words = append(words, a.String())
		}
		line(p.Type, strings.Join(words, " "))
	case "Runtime.exceptionThrown":
		line("exception", p.ExceptionDetails.String())
	case "Log.entryAdded":
		line(p.Entry.Level, p.Entry.Text+" "+p.Entry.URL)
	case "Network.requestWillBeSent":
		if l.calls = append(l.calls, &webCall{id: p.RequestID, method: p.Request.Method, url: p.Request.URL, kind: p.Type, state: "open"}); len(l.calls) > keepLines {
			l.calls = append(l.calls[:0], l.calls[len(l.calls)-keepLines:]...)
		}
	case "Network.responseReceived":
		c := call()
		c.state, c.kind = fmt.Sprint(p.Response.Status), cmp.Or(p.Response.MimeType, c.kind)
	case "Network.loadingFinished":
		call().size = int(p.Length)
	case "Network.loadingFailed":
		call().state = "failed " + p.ErrorText
	}
}

// eval runs an expression in the page and returns its value as text.
func (l *tabLink) eval(ctx context.Context, code string) (string, error) {
	b, err := l.ask(ctx, "Runtime.evaluate", map[string]any{"expression": code, "awaitPromise": true, "returnByValue": true, "timeout": 10000})
	if err != nil {
		return "", err
	}
	var res struct {
		Result           remoteValue
		ExceptionDetails *thrown
	}
	if err := json.Unmarshal(b, &res); err != nil {
		return "", err
	}
	if res.ExceptionDetails != nil {
		return "", errors.New(res.ExceptionDetails.String())
	}
	return res.Result.String(), nil
}

// browse is the tool. What it may do was settled before: see (*run).work.
func (s *Server) browse(ctx context.Context, a Args) (string, error) {
	port, b := s.doors.settings().Browser, &s.browser
	if a.Op == "tabs" || a.Op == "" {
		all, err := b.tabs(ctx, port)
		var out strings.Builder
		for _, t := range all {
			fmt.Fprintf(&out, "%s  %s  %s\n", t.ID, clip(t.Title, 80), clip(t.URL, 200))
		}
		if err == nil && out.Len() == 0 {
			return "no pages are open", nil
		}
		return out.String(), err
	}
	t, err := b.find(ctx, port, a.ID)
	if err != nil {
		return "", err
	}
	l, err := b.link(ctx, port, t.ID)
	if err != nil {
		return "", err
	}
	sel := string(jsonOf(cmp.Or(a.Query, "body")))
	node := "(n => { if (!n) throw new Error('nothing matches this selector'); return n%s })(document.querySelector(" + sel + "))"
	switch a.Op {
	case "text":
		return l.eval(ctx, fmt.Sprintf(node, ".innerText"))
	case "dom":
		return l.eval(ctx, fmt.Sprintf(node, ".outerHTML"))
	case "eval":
		if strings.TrimSpace(a.Text) == "" {
			return "", errors.New("text is empty; put the JavaScript there")
		}
		return l.eval(ctx, a.Text)
	case "reload":
		_, err := l.ask(ctx, "Page.reload", nil)
		return "reloading; look at the console or the requests in a moment", err
	case "console":
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(l.lines) == 0 {
			return "nothing was logged since the app is connected; op reload loads the page again", nil
		}
		return strings.Join(l.lines, "\n"), nil
	case "network":
		if a.Query != "" {
			b, err := l.ask(ctx, "Network.getResponseBody", map[string]string{"requestId": a.Query})
			if err != nil {
				return "", err
			}
			var res struct {
				Body   string
				Base64 bool `json:"base64Encoded"`
			}
			if err := json.Unmarshal(b, &res); err != nil || res.Base64 {
				return "[not text]", err
			}
			return res.Body, nil
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		var out strings.Builder
		for _, c := range l.calls {
			fmt.Fprintf(&out, "%s  %s %s  %s  %s  %d bytes\n", c.id, c.method, clip(c.url, 300), c.state, c.kind, c.size)
		}
		if out.Len() == 0 {
			return "no requests since the app is connected; op reload loads the page again", nil
		}
		return out.String(), nil
	}
	return "", errors.New("op must be tabs, text, dom, console, network, eval or reload")
}
