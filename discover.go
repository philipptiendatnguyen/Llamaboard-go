// Discovery of running llama-server instances, local GGUF files and the server binary.
package main

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type GGUF struct {
	Name, Path, Mmproj string
	Size               int64
}

// modelDirs lists where GGUF files are usually kept. env is os.Getenv in production.
func modelDirs(goos, home, exeDir, cwd string, env func(string) string, custom []string) []string {
	var d []string
	add := func(base string, parts ...string) {
		if base != "" {
			d = append(d, filepath.Join(append([]string{base}, parts...)...))
		}
	}
	d = append(d, custom...)
	add(env("LLAMA_CACHE"))
	add(env("HF_HOME"), "hub")
	switch goos {
	case "windows":
		add(env("LOCALAPPDATA"), "llama.cpp") // includes its cache folder
		d = append(d, `C:\llama\models`)
	case "darwin":
		add(home, "Library", "Caches", "llama.cpp")
	default:
		add(env("XDG_CACHE_HOME"), "llama.cpp")
	}
	add(home, ".cache", "llama.cpp")
	add(home, ".cache", "huggingface", "hub")
	add(home, "models")
	add(cwd, "models")
	add(exeDir, "models")
	return d
}

var splitPart = regexp.MustCompile(`-(\d{5})-of-\d{5}$`)

// maxDepth directory levels below a root: enough for hub/models--x/snapshots/<hash>/file.gguf.
const maxDepth = 3

// scanGGUF finds models under dirs, deduplicated by real path, with projectors paired to their base model.
func scanGGUF(dirs []string) []GGUF {
	seen, names := map[string]bool{}, map[string]int{}
	var models []GGUF
	proj := map[string][]string{} // folder -> mmproj files
	for _, root := range dirs {
		root = filepath.Clean(root)
		filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable or missing folders are not fatal
			}
			rel, _ := filepath.Rel(root, p)
			if e.IsDir() {
				if rel != "." && strings.Count(rel, string(filepath.Separator)) >= maxDepth {
					return fs.SkipDir
				}
				return nil
			}
			base := e.Name()
			if !strings.EqualFold(filepath.Ext(base), ".gguf") {
				return nil
			}
			real, err := filepath.EvalSymlinks(p)
			if err != nil || seen[real] {
				return nil
			}
			st, err := os.Stat(real)
			if err != nil || st.IsDir() {
				return nil
			}
			seen[real] = true
			if strings.Contains(strings.ToLower(base), "mmproj") {
				proj[filepath.Dir(p)] = append(proj[filepath.Dir(p)], p)
				return nil
			}
			name := base[:len(base)-len(".gguf")]
			if m := splitPart.FindStringSubmatch(name); m != nil {
				if m[1] != "00001" {
					return nil
				}
				name = splitPart.ReplaceAllString(name, "")
			}
			name = strings.Map(func(r rune) rune { // the name becomes an INI section header
				if r == '[' || r == ']' || r < ' ' {
					return '_'
				}
				return r
			}, name)
			if names[name]++; names[name] > 1 {
				name += "-" + strconv.Itoa(names[name])
			}
			models = append(models, GGUF{Name: name, Path: p, Size: st.Size()})
			return nil
		})
	}
	for i := range models {
		models[i].Mmproj = pairProjector(models[i].Path, proj[filepath.Dir(models[i].Path)], models)
	}
	return models
}

func tokens(path string) []string {
	s := strings.ToLower(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	return strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
}

func shared(a, b []string) (n int) {
	for _, t := range a {
		if t != "mmproj" && t != "f16" && slices.Contains(b, t) {
			n++
		}
	}
	return
}

// pairProjector gives a lone projector to a folder's only model; otherwise names must overlap.
func pairProjector(model string, projectors []string, all []GGUF) string {
	siblings := 0
	for _, m := range all {
		if filepath.Dir(m.Path) == filepath.Dir(model) {
			siblings++
		}
	}
	if len(projectors) == 1 && siblings == 1 {
		return projectors[0]
	}
	best, score := "", 1 // one shared word such as a quant tag is not evidence
	for _, p := range projectors {
		if n := shared(tokens(p), tokens(model)); n > score {
			best, score = p, n
		}
	}
	return best
}

var instructName = regexp.MustCompile(`(?i)instruct|coder|chat|(^|[-_.])it($|[-_.])`)

// pickModel prefers the last used model, then the smallest instruct or coder model, then the smallest.
func pickModel(models []GGUF, last string) string {
	var best *GGUF
	rank := func(m *GGUF) int {
		n := strings.ToLower(m.Name)
		switch {
		case strings.Contains(n, "embed") || strings.Contains(n, "rerank"):
			return 2
		case instructName.MatchString(n):
			return 0
		}
		return 1
	}
	for i := range models {
		m := &models[i]
		if m.Name == last {
			return m.Name
		}
		if best == nil || rank(m) < rank(best) || rank(m) == rank(best) && m.Size < best.Size {
			best = m
		}
	}
	if best == nil {
		return ""
	}
	return best.Name
}

// presetINI registers every model for llama-server --models-preset. cache is a folder for prompts that a model
// leaves behind when it goes to sleep, or empty. Every model gets its own part of it.
func presetINI(models []GGUF, cache string) string {
	var b strings.Builder
	b.WriteString("version = 1\n")
	for i, m := range models {
		b.WriteString("\n[" + m.Name + "]\nmodel = " + filepath.ToSlash(m.Path) + "\n")
		if m.Mmproj != "" {
			b.WriteString("mmproj = " + filepath.ToSlash(m.Mmproj) + "\n")
		}
		if dir := filepath.Join(cache, strconv.Itoa(i)); cache != "" && os.MkdirAll(dir, 0o700) == nil { // it must exist
			b.WriteString("cache-disk = " + filepath.ToSlash(dir) + "\n")
		}
	}
	return b.String()
}

// findServerBin returns llama-server, or the multi-tool "llama" which needs the "serve" argument.
func findServerBin(saved, exeDir, home string, env func(string) string, look func(string) (string, error)) string {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	isFile := func(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }
	if saved != "" && isFile(saved) {
		return saved
	}
	dirs := []string{exeDir}
	if runtime.GOOS == "windows" {
		dirs = append(dirs, `C:\llama`, filepath.Join(env("LOCALAPPDATA"), "Microsoft", "WindowsApps"))
	} else {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin")
	}
	for _, name := range []string{"llama-server", "llama"} {
		if p, err := look(name); err == nil {
			return p
		}
		for _, d := range dirs {
			if p := filepath.Join(d, name+ext); d != "" && isFile(p) {
				return p
			}
		}
	}
	return ""
}

func isMultiTool(bin string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(bin)), ".exe") == "llama"
}

type Hardware struct {
	RAM   uint64
	Cores int
}

var weakGPU = regexp.MustCompile(`(?i)uhd|iris|radeon\(tm\) graphics|radeon graphics|llvmpipe`)

// discreteGPU reads `--list-devices` output; integrated and software devices do not count.
func discreteGPU(list string) bool {
	_, after, ok := strings.Cut(list, "Available devices:")
	if !ok {
		return false
	}
	for _, l := range strings.Split(after, "\n") {
		if l = strings.TrimSpace(l); l != "" && l != "(none)" && !weakGPU.MatchString(l) {
			return true
		}
	}
	return false
}

// offered returns a flag with its values if the binary's --help lists it, and nothing otherwise.
func offered(help, flag string, v ...string) []string {
	for rest, ok := help, true; ok; {
		if _, rest, ok = strings.Cut(rest, flag); ok && !strings.HasPrefix(rest, "-") { // not just the start of a longer one
			return append([]string{flag}, v...)
		}
	}
	return nil
}

// tight reports a computer where a model and what surrounds it have to share little memory. "16 GB" machines
// report a little under or over 16 GiB.
func (h Hardware) tight() bool { return h.RAM <= 17<<30 }

// frugalArgs keeps a server small. idle is the number of minutes without work after which it lets go of the model.
func frugalArgs(help string, hw Hardware, idle int) []string {
	old := "1024" // MB for prompts of other chats; the server's own default is 8192
	var a []string
	if hw.tight() {
		old = "256"
		a = offered(help, "--no-repack") // or it keeps most of the model a second time, in another layout
	}
	a = append(a, offered(help, "--cache-ram", old)...)
	if idle > 0 && offered(help, "--sleep-idle-seconds") != nil {
		if offered(help, "--cache-disk") != nil {
			a = append(a, offered(help, "--cache-disk-max-size", "1024")...)
		}
		a = append(a, "--sleep-idle-seconds", strconv.Itoa(60*idle))
	}
	return a
}

// serverArgs tunes the router.
func serverArgs(bin, port, preset, help, devices string, hw Hardware) []string {
	var a []string
	if isMultiTool(bin) {
		a = []string{"serve"}
	}
	a = append(a, "--host", "127.0.0.1", "--port", port, "--models-preset", preset)
	add := func(flag string, v ...string) { a = append(a, offered(help, flag, v...)...) }
	add("--models-max", "1")
	add("--metrics")
	add("--jinja")
	if hw.Cores > 0 {
		add("--threads", strconv.Itoa(hw.Cores))
	}
	ctx := "8192"
	if hw.tight() {
		ctx = "4096"
	}
	add("--ctx-size", ctx)
	add("--flash-attn", "on")
	add("--cache-type-k", "q8_0")
	add("--cache-type-v", "q8_0")
	if !discreteGPU(devices) {
		add("--gpu-layers", "0")
	}
	return a
}

func runOutput(bin string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if isMultiTool(bin) {
		args = append([]string{"serve"}, args...)
	}
	c := exec.CommandContext(ctx, bin, args...)
	hideWindow(c)
	out, _ := c.CombinedOutput()
	return string(out)
}

// probe checks all candidates at once and returns the first reachable one in list order.
func probe(ctx context.Context, urls []string, key string) string {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	ok := make([]chan bool, len(urls))
	for i, u := range urls {
		ok[i] = make(chan bool, 1)
		go func() { ok[i] <- isLlama(ctx, strings.TrimRight(u, "/"), key) }()
	}
	for i := range urls {
		if <-ok[i] {
			return urls[i]
		}
	}
	return ""
}

// isLlama requires /health plus /props or /models, so an unrelated web server is not mistaken for it.
func isLlama(ctx context.Context, base, key string) bool {
	get := func(path string) bool {
		req, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
		if err != nil {
			return false
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		res.Body.Close()
		return res.StatusCode == 200 && strings.Contains(res.Header.Get("Content-Type"), "json")
	}
	return get("/health") && (get("/props") || get("/models"))
}
