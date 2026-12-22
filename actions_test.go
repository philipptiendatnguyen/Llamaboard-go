package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDeleteAndReviseKeepTheTranscript(t *testing.T) {
	st := NewStore(t.TempDir(), t.TempDir())
	s, err := st.create(Meta{})
	must(t, err)
	for _, m := range []*Msg{{ID: "u1", Role: "user", Content: "q"}, {ID: "a1", Parent: "u1", Role: "assistant", Content: "r", Stats: &Stats{GenN: 3}},
		{ID: "u2", Parent: "a1", Role: "user", Content: "q2"}, {ID: "a2", Parent: "u2", Role: "assistant", Content: "r2"}} {
		must(t, st.append(s.ID, rec{T: "msg", Msg: m}))
	}
	must(t, st.Revise(s.ID, "a2", "changed"))
	got, err := st.Load(s.ID)
	must(t, err)
	if h := got.find(got.Head); h.Content != "changed" || h.Parent != "u2" || got.find("a2") == nil {
		t.Fatal("revise must add a sibling", h)
	}
	must(t, st.Delete(s.ID, got.Head))
	got, err = st.Load(s.ID)
	must(t, err)
	if got.Head != "a2" {
		t.Fatal("deleting a branch must fall back to its sibling", got.Head)
	}
	must(t, st.Delete(s.ID, "u2"))
	got, err = st.Load(s.ID)
	must(t, err)
	if got.Head != "a1" || len(got.Msgs) != 2 || got.find("a1").Stats.GenN != 3 || len(got.Checkpoints()) != 1 {
		t.Fatal(got.Head, len(got.Msgs))
	}
	if st.Delete(s.ID, "u2") == nil || st.Revise(s.ID, "u1", "x") == nil {
		t.Fatal("accepted a missing or non-reply message")
	}
}

func TestCompleteRecordsStats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			io.WriteString(w, `{}`)
			return
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"hi"}}],"timings":{"cache_n":30,"prompt_n":10,"predicted_n":2,"predicted_per_second":4.5,"prompt_per_second":60}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	s, err := newServer("127.0.0.1:0", "test-token-0123456789", srv.URL, t.TempDir())
	must(t, err)
	var text strings.Builder
	m, err := s.agents.complete(context.Background(), request{up: s.up(), info: ServerInfo{Kind: kindLlama}, onDelta: func(d, _ string) { text.WriteString(d) }})
	must(t, err)
	st := m.Stats
	if st == nil || st.CacheN != 30 || st.PromptN != 10 || st.GenN != 2 || st.GenPS != 4.5 || st.TTFTMs < 1 || text.String() != "hi" {
		t.Fatalf("%+v %q", st, text.String())
	}
}

func TestBatchDrainsQueueIntoOneArray(t *testing.T) {
	q := make(chan []byte, 4)
	q <- []byte("2")
	q <- []byte("3")
	if got := string(batch([]byte("1"), q)); got != "[1,2,3]" {
		t.Fatal(got)
	}
}

func TestFailedContinueKeepsTheReply(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			w.WriteHeader(500)
		}
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	s, err := newServer("127.0.0.1:0", "test-token-0123456789", srv.URL, t.TempDir())
	must(t, err)
	sess, err := s.store().create(Meta{})
	must(t, err)
	for _, m := range []*Msg{{ID: "u1", Role: "user", Content: "q"}, {ID: "a1", Parent: "u1", Role: "assistant", Content: "half"}} {
		must(t, s.store().append(sess.ID, rec{T: "msg", Msg: m}))
	}
	sess, err = s.store().Load(sess.ID)
	must(t, err)
	if s.agents.extend(context.Background(), sess.ID, sess, sess.find("a1"), SendReq{}) == nil {
		t.Fatal("expected the server error")
	}
	got, err := s.store().Load(sess.ID)
	must(t, err)
	if got.Head != "a1" || len(got.Msgs) != 2 {
		t.Fatal(got.Head, len(got.Msgs))
	}
}
