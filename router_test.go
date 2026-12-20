package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRouterPollingNeverLoadsAndRemembersTheModel(t *testing.T) {
	status := "loaded"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("model") != "" && q.Get("autoload") != "false" {
			t.Error("poll may load the model:", r.URL)
		}
		if r.URL.Path == "/models" {
			io.WriteString(w, `{"data":[{"id":"m1","status":{"value":"`+status+`"}}]}`)
			return
		}
		io.WriteString(w, `{"role":"router"}`)
	}))
	defer srv.Close()
	u, err := NewUpstream(srv.URL, "")
	must(t, err)
	_, err = u.Info()
	must(t, err)
	status = "unloaded"
	info, err := u.Info()
	must(t, err)
	if info.Model != "" || u.routedModel() != "m1" {
		t.Fatal(info.Model, u.routedModel())
	}
	g := httptest.NewRequest("GET", "/slots", nil)
	u.routeRequest("/slots", g)
	if g.URL.Query().Get("autoload") != "false" {
		t.Fatal(g.URL)
	}
}
