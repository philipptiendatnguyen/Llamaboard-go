package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// phone plays Telegram, Discord and a webhook. Messages put into in are delivered once.
type phone struct {
	*httptest.Server
	mu    sync.Mutex
	in    []map[string]any
	out   []string
	heads []http.Header
}

func (p *phone) say(m map[string]any) { p.mu.Lock(); p.in = append(p.in, m); p.mu.Unlock() }

func (p *phone) heard(what string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.out, func(s string) bool { return strings.Contains(s, what) })
}

func newPhone(t *testing.T) *phone {
	p := &phone{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in struct {
			Offset  int64
			Timeout int
		}
		json.Unmarshal(b, &in)
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			list := []map[string]any{}
			for i, m := range p.in {
				if int64(i+1) >= in.Offset && (in.Offset >= 0 || i == len(p.in)-1) {
					list = append(list, map[string]any{"update_id": i + 1, "message": m})
				}
			}
			if len(list) == 0 {
				p.mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				p.mu.Lock()
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": list})
		case r.Method == "GET": // Discord, the newest first
			after, list := r.URL.Query().Get("after"), []map[string]any{}
			for i := len(p.in) - 1; i >= 0 && p.in[i]["id"] != after && (after != "" || len(list) == 0); i-- {
				list = append(list, p.in[i])
			}
			json.NewEncoder(w).Encode(list)
		default:
			p.out, p.heads = append(p.out, string(b)), append(p.heads, r.Header)
			io.WriteString(w, `{"ok":true,"result":{}}`)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

func TestTelegram(t *testing.T) {
	p, f := newPhone(t), newFake(t, "single", "m")
	telegramAPI = p.URL
	s := testServer(t, f.URL)
	s.channels.Start(s)
	t.Cleanup(s.channels.Close)
	sess := files(t, s, map[string]string{"a.txt": "alpha"})
	must(t, s.store().Update(sess.ID, func(m *Meta) { m.Mode = modeAsk }))
	from := func(id int, kind, text string) map[string]any {
		return map[string]any{"text": text, "chat": map[string]any{"id": id, "type": kind}, "from": map[string]any{"id": id}}
	}
	p.say(from(1, "private", "stop everything")) // from before the app was there

	must(t, s.vault.put("telegram", "123456:dummy-token-for-tests"))
	if code, out := callAPI(t, s, "PUT", "/api/channels/telegram", ChannelConfig{On: true, User: "99", To: "99"}); code != 200 || strings.Contains(out, `"paired":true`) {
		t.Fatal("a pairing cannot be sent in:", code, out)
	}
	if code, _ := callAPI(t, s, "POST", "/api/channels/telegram/test", nil); code == 200 {
		t.Error("nobody is paired yet")
	}
	_, out := callAPI(t, s, "POST", "/api/channels/telegram/pair", nil)
	_, code, _ := strings.Cut(out, `"code":"`)
	code = code[:8]
	time.Sleep(100 * time.Millisecond) // the backlog is skipped first
	p.say(from(5, "private", "list"))
	p.say(from(6, "group", "/start "+code))
	p.say(from(7, "private", "/start 00000000"))
	time.Sleep(200 * time.Millisecond)
	if s.doors.channel("telegram").User != "" || len(p.out) > 0 {
		t.Fatal("a stranger got a reaction", p.out)
	}
	p.say(from(7, "private", "/start "+code))
	eventually(t, "the pairing", func() bool { return p.heard("is paired") })
	if c := s.doors.channel("telegram"); c.User != "7" || c.To != "7" {
		t.Error(c)
	}

	// steering, and what a stranger writes
	p.say(from(7, "private", "list"))
	eventually(t, "the list", func() bool { return p.heard("1. ") })
	p.say(from(7, "private", "use 1"))
	eventually(t, "the choice", func() bool { return p.heard("goes to number 1") })
	f.reply = func(st *stream, req map[string]any) {
		if last := texts(req); strings.Contains(last[len(last)-1], "write it") {
			st.call("write", `{"path":"b.txt","content":"beta"}`)
			return
		}
		st.text("All done")
	}
	p.say(from(5, "private", "write it"))
	p.say(from(7, "private", "write it"))
	eventually(t, "the approval", func() bool { return p.heard("wants to use write") })
	if n := len(s.agents.Pending(sess.ID)); n != 1 || !p.heard("switched off") {
		t.Fatal("pending:", n, p.out)
	}
	id := s.agents.Pending(sess.ID)[0].(map[string]any)["id"].(string)
	p.say(from(7, "private", "allow "+id[:6]))
	eventually(t, "the refusal", func() bool { return p.heard("Approving from here is switched off") })
	must(t, s.doors.change(func(a *accessFile) { a.Approve = true }))
	p.say(from(5, "private", "allow "+id[:6]))
	p.say(from(7, "private", "allow 000000"))
	eventually(t, "the wrong number", func() bool { return p.heard("nothing with this number") })
	if !s.agents.Running(sess.ID) {
		t.Fatal("a stranger answered")
	}
	p.say(from(7, "private", "allow "+id[:6]))
	eventually(t, "the end", func() bool { return !s.agents.Running(sess.ID) })
	if disk(sess, "b.txt") != "beta" {
		t.Error("the file was not written")
	}
	if on := read(t, filepath.Join(s.home, "access.json")); strings.Contains(on, "dummy-token") {
		t.Error("the token is on disk")
	}
	if _, out := callAPI(t, s, "POST", "/api/channels/telegram/unpair", nil); strings.Contains(out, `"paired":true`) {
		t.Error(out)
	}
}

func TestDiscordAndWebhook(t *testing.T) {
	p := newPhone(t)
	discordAPI, discordWait, longRun = p.URL, 10*time.Millisecond, 0
	defer func() { longRun = 30 * time.Second }()
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	s.channels.Start(s)
	t.Cleanup(s.channels.Close)
	sess := files(t, s, nil)
	must(t, s.vault.put("discord", "dummy-discord-token"))
	must(t, s.vault.put("webhook", "dummy-webhook-key"))
	for _, bad := range []string{"http://example.com/x", "ftp://example.com", "https://user:pw@example.com", ""} {
		if code, _ := callAPI(t, s, "PUT", "/api/channels/webhook", ChannelConfig{On: true, To: bad}); code == 200 {
			t.Error("accepted", bad)
		}
	}
	if code, out := callAPI(t, s, "PUT", "/api/channels/webhook", ChannelConfig{On: true, To: p.URL + "/hook"}); code != 200 {
		t.Fatal(out)
	}
	if code, out := callAPI(t, s, "PUT", "/api/channels/discord", ChannelConfig{On: true, To: "4242"}); code != 200 {
		t.Fatal(out)
	}
	_, out := callAPI(t, s, "POST", "/api/channels/discord/pair", nil)
	_, code, _ := strings.Cut(out, `"code":"`)
	time.Sleep(50 * time.Millisecond)
	p.say(map[string]any{"id": "1", "content": "pair " + code[:8], "author": map[string]any{"id": "77"}})
	eventually(t, "the pairing", func() bool { return p.heard("is paired") })
	f.reply = func(st *stream, _ map[string]any) { st.text("The answer is 42") }
	say(t, s, sess.ID, SendReq{Content: "hi"})
	eventually(t, "both messages", func() bool {
		return p.heard(`"event":"done"`) && p.heard(`"allowed_mentions"`) && p.heard("The answer is 42")
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	signed := slices.ContainsFunc(p.heads, func(h http.Header) bool { return strings.HasPrefix(h.Get("X-Signature-256"), "sha256=") })
	if named := slices.ContainsFunc(p.heads, func(h http.Header) bool { return h.Get("Authorization") == "Bot dummy-discord-token" }); !signed || !named {
		t.Error("headers:", signed, named)
	}
}

type script []jsonrpc.Message

func (s *script) Read(context.Context) (jsonrpc.Message, error) {
	if len(*s) == 0 {
		return nil, io.EOF
	}
	m := (*s)[0]
	*s = (*s)[1:]
	return m, nil
}
func (s *script) Write(context.Context, jsonrpc.Message) error { return nil }
func (s *script) Close() error                                 { return nil }
func (s *script) SessionID() string                            { return "" }

func TestBridge(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	s.channels.Start(s)
	t.Cleanup(s.channels.Close)
	must(t, s.doors.setChannel("mcp", ChannelConfig{On: true, Server: "texts"}))
	s.channels.open("mcp")
	_, out := callAPI(t, s, "POST", "/api/channels/mcp/pair", nil)
	_, code, _ := strings.Cut(out, `"code":"`)
	note := func(chat, text string) *jsonrpc.Request {
		return &jsonrpc.Request{Method: channelNote, Params: jsonOf(map[string]any{"content": text, "meta": map[string]string{"chat_id": chat}})}
	}
	other := &jsonrpc.Request{Method: "notifications/message"}
	c := &overheard{mcp.Connection(&script{note("+1", "hello"), note("+2", code[:8]), other}), func(p json.RawMessage) {
		s.channels.bridged("elsewhere", p)
		if s.doors.channel("mcp").User != "" {
			t.Error("another server was listened to")
		}
		s.channels.bridged("texts", p)
	}}
	if m, err := c.Read(t.Context()); err != nil || m != jsonrpc.Message(other) {
		t.Error("the rest goes to the SDK:", m, err)
	}
	if got := s.doors.channel("mcp"); got.User != "+2" || got.To != "+2" {
		t.Error(got)
	}
}

func TestWhen(t *testing.T) {
	at := time.Date(2026, 2, 27, 10, 17, 30, 0, time.UTC) // a Friday
	for when, want := range map[string]string{
		"*/15 * * * *":        "02-27 10:30",
		"0 9 * * mon-fri":     "03-02 09:00",
		"30 8,18 * * *":       "02-27 18:30",
		"0 0 29 2 *":          "02-29 00:00", // 2028
		"0 12 1 * sun":        "03-01 12:00",
		"5 4 13 * 5":          "03-06 04:05", // the 13th or a Friday
		"@daily":              "02-28 00:00",
		"@every 90m":          "02-27 11:47",
		"0 0 1 jan *":         "01-01 00:00",
		"10-12 10 * * 7":      "03-01 10:10",
		"17 10 * * *":         "02-28 10:17",
		"0-59/20 23 28 feb *": "02-28 23:00",
	} {
		w, err := parseWhen(when)
		if err != nil {
			t.Error(when, err)
		} else if got := w.next(at).Format("01-02 15:04"); got != want {
			t.Errorf("%s: %s, want %s", when, got, want)
		}
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* * 0 * *", "0 0 30 2 *", "5-1 * * * *", "*/0 * * * *", "@every 5s", "@every x", "a * * * *", "@never"} {
		if _, err := parseWhen(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
	if zone, err := time.LoadLocation("Europe/Berlin"); err == nil { // 02:30 does not exist on 2026-03-29
		w, _ := parseWhen("30 2 * * *")
		if got := w.next(time.Date(2026, 3, 28, 12, 0, 0, 0, zone)); got.Before(time.Date(2026, 3, 29, 3, 0, 0, 0, zone)) {
			t.Error("the clock change:", got)
		}
	}
}

func TestSchedule(t *testing.T) {
	f := newFake(t, "openai", "m1")
	f.reply = func(st *stream, req map[string]any) { st.text("Report: nothing new") }
	s := testServer(t, f.URL)
	t.Setenv("LLAMABOARD_AS_APP", "1") // the test program then behaves as the app, see TestMain
	if _, err := s.eps.put(Endpoint{Name: "work", URL: f.URL + "/v1", Kind: kindOpenAI}); err != nil {
		t.Fatal(err)
	}
	go s.tasks.loop()
	t.Cleanup(s.tasks.Close)
	events, cancel := s.bus.Subscribe()
	defer cancel()
	if code, _ := callAPI(t, s, "PUT", "/api/schedules/new", Schedule{Name: "x", When: "never", Prompt: "y"}); code == 200 {
		t.Error("a wrong time was accepted")
	}
	if code, out := callAPI(t, s, "PUT", "/api/schedules/new", Schedule{Name: "Daily report", When: "@daily", Prompt: "Report please", Mode: modePlan, Model: "work:m1"}); code != 200 || !strings.Contains(out, `"next":`) {
		t.Fatal(out)
	}
	id := s.tasks.list()[0].ID
	if code, out := callAPI(t, s, "POST", "/api/schedules/"+id+"/run", nil); code != 200 {
		t.Fatal(out)
	}
	eventually(t, "the run", func() bool { return len(s.tasks.list()[0].Runs) == 1 })
	if r := s.tasks.list()[0].Runs[0]; r.Code != 0 || r.Text != "Report: nothing new" || r.Session == "" {
		t.Errorf("%+v", r)
	}
	if !strings.Contains(strings.Join(texts(f.sent()[0]), " "), "Report please") {
		t.Error("the prompt did not arrive")
	}
	told := false
	for !told {
		select {
		case e := <-events:
			told = strings.Contains(string(e), `"type":"schedule"`) && strings.Contains(string(e), "nothing new")
		case <-time.After(5 * time.Second):
			t.Fatal("nobody was told")
		}
	}

	// one that is due starts by itself; a paused one does not; a running one can be stopped
	hold := make(chan struct{})
	defer close(hold)
	f.reply = func(st *stream, _ map[string]any) {
		select {
		case <-hold:
		case <-st.r.Context().Done():
		}
	}
	due := func() {
		s.tasks.mu.Lock()
		s.tasks.due[id] = time.Now().Add(-time.Minute)
		s.tasks.mu.Unlock()
		s.tasks.wake()
	}
	callAPI(t, s, "POST", "/api/schedules/"+id+"/pause", nil)
	due()
	time.Sleep(50 * time.Millisecond)
	if s.tasks.list()[0].State != "" {
		t.Error("a paused task ran")
	}
	callAPI(t, s, "POST", "/api/schedules/"+id+"/resume", nil)
	due()
	eventually(t, "the start", func() bool { return s.tasks.list()[0].State == "running" })
	callAPI(t, s, "POST", "/api/schedules/"+id+"/stop", nil)
	eventually(t, "the stop", func() bool { r := s.tasks.list()[0].Runs; return len(r) == 2 && r[0].Code == exitCancelled })
	if _, out := callAPI(t, s, "DELETE", "/api/schedules/"+id, nil); out != "[]\n" && out != "[]" {
		t.Error(out)
	}
}

func TestBrowser(t *testing.T) {
	var asked []string
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/list" {
			io.WriteString(w, `[{"id":"AAAA1111","type":"page","title":"Dev","url":"http://localhost:3000/"},{"id":"BBBB2222","type":"page","title":"Mail","url":"https://mail.example/inbox"},{"id":"CCCC","type":"service_worker"},{"id":"../x","type":"page"}]`)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			_, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var in struct {
				ID     int
				Method string
				Params struct{ Expression string }
			}
			json.Unmarshal(b, &in)
			result := `{}`
			switch in.Method {
			case "Network.enable":
				for _, e := range []string{`{"method":"Runtime.consoleAPICalled","params":{"type":"error","args":[{"type":"string","value":"broken"},{"type":"object","description":"Object"}]}}`,
					`{"method":"Network.requestWillBeSent","params":{"requestId":"9.1","request":{"method":"GET","url":"http://localhost:3000/api"},"type":"Fetch"}}`,
					`{"method":"Network.responseReceived","params":{"requestId":"9.1","response":{"status":500,"mimeType":"application/json"}}}`} {
					c.Write(r.Context(), websocket.MessageText, []byte(e))
				}
			case "Runtime.evaluate":
				asked = append(asked, in.Params.Expression)
				if result = `{"result":{"type":"string","value":"hello"}}`; strings.Contains(in.Params.Expression, "boom") {
					result = `{"result":{"type":"object"},"exceptionDetails":{"text":"Uncaught","exception":{"type":"object","description":"Error: boom"}}}`
				}
			case "Network.getResponseBody":
				result = `{"body":"{\"why\":\"no database\"}"}`
			}
			c.Write(r.Context(), websocket.MessageText, jsonOf(map[string]any{"id": in.ID, "result": json.RawMessage(result)}))
		}
	}))
	defer web.Close()
	s := testServer(t, newFake(t, "single", "m").URL)
	t.Cleanup(s.browser.close)
	sess := files(t, s, nil)
	sess.Mode = modeAuto
	r := s.agents.newRun(sess, SendReq{Agent: true, unattended: true})
	call := func(args string) string {
		c := ToolCall{ID: "1"}
		c.Function.Name, c.Function.Arguments = "browser", args
		return r.call(t.Context(), sess, c).Content
	}
	if out := call(`{"op":"tabs"}`); !strings.Contains(out, "unknown") && !strings.Contains(out, "no tool") && !strings.Contains(out, "error: ") {
		t.Error("the connector is off, but:", out)
	}
	port := web.Listener.Addr().String()
	port = port[strings.LastIndexByte(port, ':')+1:]
	if code, out := callAPI(t, s, "POST", "/api/access/browser", map[string]any{"port": json.Number(port)}); code != 200 || !strings.Contains(out, `"tabs":2`) {
		t.Fatal(out)
	}
	for args, want := range map[string]string{
		`{"op":"tabs"}`:                        "BBBB2222  Mail",
		`{"op":"text"}`:                        "hello", // the single local page needs no id
		`{"op":"dom","query":"a[href=\"x\"]"}`: "hello",
		`{"op":"console","id":"AAAA"}`:         "error: broken Object",
		`{"op":"network"}`:                     "9.1  GET http://localhost:3000/api  500",
		`{"op":"network","query":"9.1"}`:       "no database",
		`{"op":"text","id":"BBBB"}`:            "needs the user's approval",
		`{"op":"eval","text":"1+1"}`:           "needs the user's approval",
		`{"op":"text","id":"ZZ"}`:              "name one tab",
	} {
		if out := call(args); !strings.Contains(out, want) {
			t.Errorf("%s: %s", args, out)
		}
	}
	if out, err := s.browse(t.Context(), Args{Op: "eval", Text: "boom()"}); err == nil || !strings.Contains(err.Error(), "Error: boom") {
		t.Error(out, err)
	}
	if !slices.ContainsFunc(asked, func(x string) bool { return strings.Contains(x, `document.querySelector("a[href=\"x\"]")`) }) {
		t.Error("the selector is not quoted:", asked)
	}
}
