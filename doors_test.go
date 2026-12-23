package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// knock sends a request through a real door.
func knock(t *testing.T, d *door, host, token, method, path, body string) (int, string) {
	t.Helper()
	r, err := http.NewRequest(method, "http://127.0.0.1:"+d.port+path, bytes.NewReader([]byte(body)))
	must(t, err)
	if host != "" {
		r.Host = host
	}
	r.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(r)
	must(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(t, err)
	return res.StatusCode, string(b)
}

func TestLocalAPI(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	t.Cleanup(s.doors.closeAll)
	if s.access()["api"].(map[string]any)["on"] != false {
		t.Fatal("the API must be off at first")
	}
	must(t, s.openAPI(true, 0, false))
	d := s.doors.api
	sess := files(t, s, map[string]string{"a.txt": "alpha"})
	ask := func(method, params string) string {
		t.Helper()
		code, out := knock(t, d, "", d.token, "POST", "/api/rpc", `{"jsonrpc":"2.0","id":7,"method":"`+method+`","params":`+params+`}`)
		if code != 200 || !strings.Contains(out, `"id":7`) {
			t.Error(method, code, out)
		}
		return out
	}

	if code, _ := knock(t, d, "", "wrong", "GET", "/api/sessions", ""); code != 401 {
		t.Error("a wrong token gave", code)
	}
	if code, _ := knock(t, d, "evil.example", d.token, "GET", "/api/sessions", ""); code != 403 {
		t.Error("a foreign host name gave", code)
	}
	for _, p := range []string{"GET /api/secrets", "GET /api/vault", "POST /api/prefs", "POST /api/term", "GET /api/access", "GET /api/backup", "PUT /api/mcp/x", "POST /api/hooks/trust", "GET /"} {
		verb, path, _ := strings.Cut(p, " ")
		if code, _ := knock(t, d, "", d.token, verb, path, ""); code != 404 && code != 405 {
			t.Error(p, "is open:", code)
		}
	}

	if out := ask("sessions.list", "{}"); !strings.Contains(out, sess.ID) {
		t.Error(out)
	}
	f.reply = func(s *stream, _ map[string]any) { s.text("the answer") }
	if out := ask("sessions.send", `{"id":"`+sess.ID+`","content":"hi","wait":true}`); !strings.Contains(out, `"result":"the answer"`) {
		t.Error("waiting for the answer:", out)
	}
	if out := ask("tools.call", `{"s":"`+sess.ID+`","name":"read","args":{"path":"a.txt"}}`); !strings.Contains(out, "alpha") {
		t.Error("tool:", out)
	}
	if out := ask("tools.call", `{"s":"`+sess.ID+`","name":"read","args":{"path":".git/config"}}`); !strings.Contains(out, "error: ") {
		t.Error("the gate holds for scripts too:", out)
	}
	if out := ask("tools.list", `{"s":"`+sess.ID+`"}`); !strings.Contains(out, `"grep"`) {
		t.Error("tools:", out)
	}
	if out := ask("nothing", "{}"); !strings.Contains(out, "-32601") {
		t.Error(out)
	}
	if out := ask("sessions.get", "{}"); !strings.Contains(out, "-32602") {
		t.Error(out)
	}
	if out := ask("sessions.get", `{"id":"../../x"}`); !strings.Contains(out, "-32000") {
		t.Error(out)
	}
	_, out := knock(t, d, "", d.token, "POST", "/api/rpc", `[{"jsonrpc":"2.0","id":"a","method":"running"},{"jsonrpc":"2.0","method":"running"},{"x":1}]`)
	var batch []rpcReply
	if must(t, json.Unmarshal([]byte(out), &batch)); len(batch) != 2 || string(batch[0].ID) != `"a"` || batch[1].Error == nil {
		t.Error("batch:", out)
	}
	if code, out := knock(t, d, "", d.token, "POST", "/api/rpc", `{"jsonrpc":"2.0","method":"running"}`); code != 204 || out != "" {
		t.Error("a notification gets no answer:", code, out)
	}

	old := d.token
	must(t, s.openAPI(true, 0, false))
	if s.doors.api.token != old {
		t.Error("the token must stay the same until the user renews it")
	}
	must(t, s.openAPI(true, 0, true))
	if s.doors.api.token == old {
		t.Error("renewing kept the token")
	}
	if strings.Contains(redact("token "+old), old) {
		t.Error("the token is not known as a secret")
	}
}

func TestRemote(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	t.Cleanup(s.doors.closeAll)
	must(t, s.openRemote(true, 0, "https://phone.example"))
	d := s.doors.remote
	sess := files(t, s, nil)
	if code, out := knock(t, d, "phone.example", d.token, "GET", "/api/sessions", ""); code != 200 || !strings.Contains(out, sess.ID) {
		t.Error(code, out)
	}
	if code, _ := knock(t, d, "other.example", d.token, "GET", "/api/sessions", ""); code != 403 {
		t.Error("a foreign host name gave", code)
	}
	for _, p := range []string{"POST /api/sessions", "PATCH /api/sessions/" + sess.ID, "POST /api/sessions/" + sess.ID + "/send", "POST /api/tools/call", "POST /api/rpc", "GET /api/state", "GET /index.html"} {
		verb, path, _ := strings.Cut(p, " ")
		if code, _ := knock(t, d, "phone.example", d.token, verb, path, "{}"); code != 404 && code != 405 {
			t.Error(p, "is open:", code)
		}
	}
	if code, out := knock(t, d, "phone.example", "", "GET", "/", ""); code != 200 || !strings.Contains(out, "remote.js") {
		t.Error("the page:", code, clip(out, 200))
	}

	said := make(chan Reply, 1)
	go func() {
		r, _ := s.agents.wait(t.Context(), sess.ID, "approval", map[string]any{"tool": "shell"})
		said <- r
	}()
	eventually(t, "the question", func() bool { return len(s.agents.Pending(sess.ID)) == 1 })
	id := s.agents.Pending(sess.ID)[0].(map[string]any)["id"].(string)
	answer := `{"id":"` + id + `","allow":true,"always":true}`
	if code, _ := knock(t, d, "phone.example", d.token, "POST", "/api/approve", answer); code != 400 {
		t.Error("approving is off, but gave", code)
	}
	must(t, s.doors.change(func(a *accessFile) { a.Approve = true }))
	if code, out := knock(t, d, "phone.example", d.token, "POST", "/api/approve", answer); code != 200 {
		t.Error(out)
	}
	if r := <-said; !r.Allow || r.Always {
		t.Error("a phone allows one call, never all of them:", r)
	}

	old := *d
	must(t, s.openRemote(false, 0, ""))
	if _, err := http.Get("http://127.0.0.1:" + old.port + "/"); err == nil {
		t.Error("the door is still open")
	}
	must(t, s.openRemote(true, 0, "https://phone.example"))
	if s.doors.remote.token == old.token {
		t.Error("each opening needs a new pairing")
	}
	if s.openRemote(true, 0, "http://plain.example") == nil {
		t.Error("a tunnel has to be encrypted")
	}
}
