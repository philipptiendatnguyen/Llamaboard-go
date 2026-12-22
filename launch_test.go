package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, path string, size int) string {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, make([]byte, size), 0o600))
	return path
}

func TestScanFindsCachesAndPairsProjectors(t *testing.T) {
	root := t.TempDir()
	cache, home := filepath.Join(root, "cache"), filepath.Join(root, "home")
	put(t, filepath.Join(cache, "tiny-instruct-Q4.gguf"), 10)
	put(t, filepath.Join(home, ".cache", "huggingface", "hub", "models--a--b", "snapshots", "abc", "llava-Q4.gguf"), 30)
	put(t, filepath.Join(home, ".cache", "huggingface", "hub", "models--a--b", "snapshots", "abc", "mmproj-llava-f16.gguf"), 5)
	multi := filepath.Join(home, "models")
	put(t, filepath.Join(multi, "gemma-3-4b-it.gguf"), 40)
	put(t, filepath.Join(multi, "qwen-vl-7b.gguf"), 50)
	put(t, filepath.Join(multi, "mmproj-qwen-vl-7b.gguf"), 5)
	put(t, filepath.Join(multi, "big-00001-of-00002.gguf"), 60)
	put(t, filepath.Join(multi, "big-00002-of-00002.gguf"), 60)
	put(t, filepath.Join(multi, "1", "2", "3", "4", "too-deep.gguf"), 1)

	// The Hugging Face cache links a named file to an extensionless blob.
	blob := put(t, filepath.Join(home, ".cache", "huggingface", "hub", "models--c--d", "blobs", "0af3"), 20)
	snap := filepath.Join(home, ".cache", "huggingface", "hub", "models--c--d", "snapshots", "abc")
	must(t, os.MkdirAll(snap, 0o700))
	linked := os.Symlink(blob, filepath.Join(snap, "linked-Q4.gguf")) == nil // needs rights on Windows

	env := func(k string) string { return map[string]string{"LLAMA_CACHE": cache}[k] }
	dirs := modelDirs("linux", home, "", "", env, []string{multi, multi})
	got := map[string]GGUF{}
	for _, m := range scanGGUF(dirs) {
		if _, dup := got[m.Name]; dup {
			t.Fatal("duplicate", m.Name)
		}
		got[m.Name] = m
	}
	for name, proj := range map[string]string{"tiny-instruct-Q4": "", "llava-Q4": "mmproj-llava-f16.gguf",
		"gemma-3-4b-it": "", "qwen-vl-7b": "mmproj-qwen-vl-7b.gguf", "big": ""} {
		m, ok := got[name]
		if !ok || (m.Mmproj == "") != (proj == "") || proj != "" && filepath.Base(m.Mmproj) != proj {
			t.Errorf("%s: found=%v projector=%q", name, ok, m.Mmproj)
		}
	}
	if _, ok := got["linked-Q4"]; linked != ok {
		t.Fatal("symlinked model: found =", ok)
	}
	if linked {
		delete(got, "linked-Q4")
	}
	if len(got) != 5 {
		t.Fatalf("got %d models: %v", len(got), got)
	}

	ini := presetINI([]GGUF{got["llava-Q4"]}, "")
	if !strings.HasPrefix(ini, "version = 1\n") || !strings.Contains(ini, "[llava-Q4]\nmodel = ") ||
		!strings.Contains(ini, "\nmmproj = ") || strings.Contains(ini, `\`) {
		t.Fatal(ini)
	}
	all := []GGUF{got["tiny-instruct-Q4"], got["gemma-3-4b-it"], got["llava-Q4"]}
	if pickModel(all, "") != "tiny-instruct-Q4" || pickModel(all, "llava-Q4") != "llava-Q4" || pickModel(nil, "") != "" {
		t.Fatal("pick")
	}
}

func TestServerArgsFollowHardwareAndHelp(t *testing.T) {
	help := "--models-max --metrics --jinja --threads --ctx-size --flash-attn --cache-type-k --cache-type-v --gpu-layers"
	a := strings.Join(serverArgs("llama-server", "1", "p.ini", help, "Available devices:\n  (none)\n", Hardware{RAM: 16 << 30, Cores: 6}), " ")
	for _, want := range []string{"--host 127.0.0.1", "--ctx-size 4096", "--threads 6", "--gpu-layers 0", "--flash-attn on"} {
		if !strings.Contains(a, want) {
			t.Error("missing", want, "in", a)
		}
	}
	b := serverArgs("/x/llama", "1", "p.ini", "--ctx-size --gpu-layers", "Available devices:\n  CUDA0: RTX 4090\n", Hardware{RAM: 64 << 30})
	if b[0] != "serve" || !slices.Contains(b, "8192") || slices.Contains(b, "--gpu-layers") || slices.Contains(b, "--metrics") {
		t.Fatal(b)
	}
	if discreteGPU("Available devices:\n  Vulkan0: Intel(R) UHD Graphics 770\n") {
		t.Fatal("integrated graphics counted")
	}
}

func TestServerIsStartedFrugally(t *testing.T) {
	small, big := Hardware{RAM: 16 << 30}, Hardware{RAM: 64 << 30}
	help := "-nr, --no-repack\n--cache-ram N\n--cache-disk PATH\n--cache-disk-max-size N\n--sleep-idle-seconds N\n"
	for _, c := range []struct {
		help string
		hw   Hardware
		idle int
		want string
	}{
		{help, small, 10, "--no-repack --cache-ram 256 --cache-disk-max-size 1024 --sleep-idle-seconds 600"},
		{help, big, 10, "--cache-ram 1024 --cache-disk-max-size 1024 --sleep-idle-seconds 600"},
		{help, small, 0, "--no-repack --cache-ram 256"}, // never asleep, so nothing goes to the disk
		{"--cache-disk-max-size N", small, 10, ""},
		{"an old build", small, 10, ""},
	} {
		if got := strings.Join(frugalArgs(c.help, c.hw, c.idle), " "); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
	if offered("--cache-disk-max-size N", "--cache-disk") != nil || offered("--cache-disk-max-size N\n--cache-disk PATH", "--cache-disk") == nil {
		t.Error("a longer flag is another flag")
	}
	dir := t.TempDir()
	ini := presetINI([]GGUF{{Name: "a", Path: "a.gguf"}, {Name: "b", Path: "b.gguf"}}, dir)
	for _, d := range []string{"0", "1"} { // llama-server exits when the folder is missing
		if st, err := os.Stat(filepath.Join(dir, d)); err != nil || !st.IsDir() || !strings.Contains(ini, "cache-disk = "+filepath.ToSlash(filepath.Join(dir, d))+"\n") {
			t.Error(d, err, ini)
		}
	}
}

func llamaStub(health int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/health" {
			w.WriteHeader(health)
		}
		io.WriteString(w, `{}`)
	}))
}

func TestProbeFallsBackInOrder(t *testing.T) {
	loading, good, other := llamaStub(503), llamaStub(200), llamaStub(200)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<html>") }))
	for _, s := range []*httptest.Server{loading, good, other, web} {
		defer s.Close()
	}
	urls := []string{"http://127.0.0.1:1", web.URL, loading.URL, good.URL, other.URL}
	if got := probe(context.Background(), urls, ""); got != good.URL {
		t.Fatal(got)
	}
	if got := probe(context.Background(), urls[:3], ""); got != "" {
		t.Fatal("accepted", got)
	}
}

func TestRouterRequestsNameTheLoadedModel(t *testing.T) {
	u, err := NewUpstream("http://127.0.0.1:1", "")
	must(t, err)
	u.routed = "m1"
	r := httptest.NewRequest("POST", "/tokenize", strings.NewReader(`{"content":"x"}`))
	u.routeRequest("/tokenize", r)
	b, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(b), `"model":"m1"`) || r.ContentLength != int64(len(b)) {
		t.Fatal(string(b))
	}
	load := map[string]any{"model": "m2"}
	u.addModel("/models/load", load)
	chat := map[string]any{"model": "m2"}
	u.addModel("/v1/chat/completions", chat)
	g := httptest.NewRequest("GET", "/props", nil)
	u.routeRequest("/props", g)
	if load["model"] != "m2" || chat["model"] != "m2" || g.URL.Query().Get("model") != "m1" {
		t.Fatal(load, chat, g.URL)
	}
}

// TestHelperSleep is the child process for the cleanup test.
func TestHelperSleep(t *testing.T) {
	if os.Getenv("ETUDE_TEST_SLEEP") == "1" {
		time.Sleep(time.Minute)
	}
}

func TestLauncherKillsOnlyItsChild(t *testing.T) {
	child := func() *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=TestHelperSleep")
		c.Env = append(os.Environ(), "ETUDE_TEST_SLEEP=1")
		return c
	}
	other := child()
	must(t, other.Start())
	defer func() { other.Process.Kill(); other.Wait() }()

	l := &Launcher{}
	c := child()
	must(t, l.spawn(c))
	if !l.alive() {
		t.Fatal("child not running")
	}
	l.Close()
	if l.alive() || c.ProcessState == nil {
		t.Fatal("child survived Close")
	}
	if other.ProcessState != nil {
		t.Fatal("unrelated process touched")
	}
	if l.spawn(child()) == nil {
		t.Fatal("spawned after Close")
	}
}
