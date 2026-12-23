// The last requests to model servers as they crossed the wire, kept in memory for the inspector.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	keepExchanges = 16
	maxRequest    = 64 << 10
)

// Exchange is one completion request with everything that came back.
type Exchange struct {
	mu       sync.Mutex
	raw      ring
	start    time.Time
	hasKey   bool
	base     *url.URL
	ID       int               `json:"id"`
	Session  string            `json:"session"`
	Endpoint string            `json:"endpoint"`
	URL      string            `json:"url"`
	Model    string            `json:"model"`
	TS       int64             `json:"ts"`
	Attempts int               `json:"attempts"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`
	Chunks   int               `json:"chunks"`
	Bytes    int               `json:"bytes"`
	Ms       int64             `json:"ms"`
	Done     bool              `json:"done"`
	Error    string            `json:"error,omitempty"`
	Stats    *Stats            `json:"stats,omitempty"`
	Request  string            `json:"request,omitempty"`
}

type Inspector struct {
	mu   sync.Mutex
	next int
	list []*Exchange
}

func (i *Inspector) begin(q request) *Exchange {
	base, key := q.up.get()
	x := &Exchange{Session: q.sid, Endpoint: q.up.ep.Name, base: base, URL: base.Redacted(), Model: q.model,
		hasKey: key != "", start: time.Now(), TS: time.Now().Unix()}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.next++
	x.ID = i.next
	if i.list = append(i.list, x); len(i.list) > keepExchanges {
		i.list = append([]*Exchange{}, i.list[1:]...) // a fresh slice lets go of the oldest one
	}
	return x
}

func (x *Exchange) sending(path string, body []byte) {
	text := sanitize(body)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.URL = redact(at(x.base, path))
	x.Attempts++
	x.Request = text
}

func (x *Exchange) answered(res *http.Response, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.Error = ""; err != nil {
		x.Error = redact(err.Error())
	}
	if res == nil {
		return
	}
	x.Status, x.Headers = res.StatusCode, map[string]string{}
	for k, v := range res.Header {
		if k != "Set-Cookie" {
			x.Headers[k] = redact(strings.Join(v, ", "))
		}
	}
}

func (x *Exchange) chunk(data []byte) {
	x.mu.Lock()
	x.Chunks++
	x.Bytes += len(data)
	x.mu.Unlock()
	x.raw.Write(data)
	x.raw.Write([]byte{'\n'})
}

func (x *Exchange) end(err error, s *Stats) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.Done, x.Ms, x.Stats = true, time.Since(x.start).Milliseconds(), s
	if err != nil {
		x.Error = redact(err.Error())
	}
}

// view copies what may leave the lock. The long parts are only added for a single exchange.
func (x *Exchange) view(full bool) map[string]any {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.Done {
		x.Ms = time.Since(x.start).Milliseconds()
	}
	var out map[string]any
	b, _ := json.Marshal(x)
	json.Unmarshal(b, &out)
	if !full {
		delete(out, "request")
		return out
	}
	out["raw"], out["curl"] = redact(x.raw.String()), x.curl()
	return out
}

// curl repeats the request in a POSIX shell. The key is left for the reader to fill in.
func (x *Exchange) curl() string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	auth := ""
	if x.hasKey {
		auth = " \\\n  -H \"Authorization: Bearer $API_KEY\""
	}
	return fmt.Sprintf("curl -N %s \\\n  -H 'Content-Type: application/json'%s \\\n  -d %s", quote(x.URL), auth, quote(x.Request))
}

// sanitize drops secrets and shortens pictures and long texts. The result is still valid JSON.
func sanitize(body []byte) string {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return redact(clip(string(body), maxRequest))
	}
	for limit := 8000; ; limit /= 2 {
		b, _ := json.MarshalIndent(shorten(v, limit), "", "  ")
		if len(b) <= maxRequest || limit < 100 {
			return redact(string(b))
		}
	}
}

func shorten(v any, limit int) any {
	switch v := v.(type) {
	case string:
		if head, _, ok := strings.Cut(v, ";base64,"); ok && strings.HasPrefix(v, "data:") {
			return fmt.Sprintf("%s;base64,… (%d characters)", head, len(v))
		}
		return clip(v, limit)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = shorten(v[i], limit)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for k := range v {
			out[k] = shorten(v[k], limit)
		}
		return out
	}
	return v
}

func (s *Server) inspectRoutes(m *http.ServeMux) {
	in := s.inspect
	m.HandleFunc("GET /api/inspect", api(func(r *http.Request) (any, error) {
		in.mu.Lock()
		defer in.mu.Unlock()
		out := []any{}
		for _, x := range in.list {
			out = append(out, x.view(false))
		}
		return out, nil
	}))
	m.HandleFunc("GET /api/inspect/{id}", api(func(r *http.Request) (any, error) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		in.mu.Lock()
		defer in.mu.Unlock()
		for _, x := range in.list {
			if x.ID == id {
				return x.view(true), nil
			}
		}
		return nil, errors.New("this request is no longer kept")
	}))
	m.HandleFunc("DELETE /api/inspect", api(func(r *http.Request) (any, error) {
		in.mu.Lock()
		defer in.mu.Unlock()
		in.list = nil
		return nil, nil
	}))
}
