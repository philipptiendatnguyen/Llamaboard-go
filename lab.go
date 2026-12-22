// Side-by-side comparison and a small speed benchmark. Neither writes to a session.
package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Lab tracks the runs that can still be stopped.
type Lab struct {
	mu   sync.Mutex
	runs map[string][]context.CancelFunc
}

func (l *Lab) open(n int) (id string, ctxs []context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.runs == nil {
		l.runs = map[string][]context.CancelFunc{}
	}
	id = randID(4)
	for range n {
		ctx, cancel := context.WithCancel(context.Background())
		ctxs, l.runs[id] = append(ctxs, ctx), append(l.runs[id], cancel)
	}
	return
}

// stop cancels one lane, or every lane when the number is negative.
func (l *Lab) stop(id string, lane int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.runs[id]
	if !ok || lane >= len(c) {
		return errors.New("this run has already ended")
	}
	for i, cancel := range c {
		if lane < 0 || i == lane {
			cancel()
		}
	}
	return nil
}

func (l *Lab) close(id string) {
	l.stop(id, -1)
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.runs, id)
}

func (l *Lab) busy() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.runs) > 0 }

// Lane is one model of a comparison.
type Lane struct {
	Choice
	System string `json:"system"`
	Params Params `json:"params"`
}

// aim points a run without a session at a model. It does not load the model first: a router that keeps one
// model at a time would throw out the one the other lane is using. The request itself makes it swap in turn.
func (rt *Runtime) aim(c Choice, system string, params Params) (*run, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	up, err := rt.srv.eps.get(c.Endpoint)
	if err != nil {
		return nil, err
	}
	info, err := up.Recent()
	if err != nil {
		return nil, fmt.Errorf("no answer from %s: %w", up.ep.Name, err)
	}
	if info.Mode == "router" && c.Model != "" && c.Model != info.Model {
		e := find(info.Models, c.Model)
		if e.ID == "" && info.Kind != kindOpenAI {
			return nil, fmt.Errorf("%s is not on this server", shortModel(c.Model))
		}
		if info.Model, info.NCtx = c.Model, e.NCtx; info.Kind != kindOpenAI {
			info.Think = ThinkCaps{} // describes the model that is loaded now, not this one
		}
	}
	return &run{rt: rt, in: SendReq{Params: params}, prompt: system, choice: c, up: up, info: info, model: info.Model,
		effort: planEffort(c.Effort, info)}, nil
}

// ask builds a request with a single question.
func (r *run) ask(prompt string) request {
	msgs := []map[string]any{{"role": "user", "content": prompt}}
	if sys := r.system(&Session{}, nil, 0); sys != "" {
		msgs = append([]map[string]any{{"role": "system", "content": sys}}, msgs...)
	}
	return request{up: r.up, info: r.info, model: r.model, effort: r.effort, msgs: msgs, params: r.in.Params}
}

// Compare sends one prompt to several models at once and reports each lane as events.
func (rt *Runtime) Compare(prompt string, lanes []Lane) (string, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("empty message")
	}
	if len(lanes) < 2 || len(lanes) > 4 {
		return "", errors.New("a comparison needs 2 to 4 models")
	}
	runs := make([]*run, len(lanes))
	for i, l := range lanes {
		var err error
		if runs[i], err = rt.aim(l.Choice, l.System, l.Params); err != nil {
			return "", err
		}
	}
	lab := &rt.srv.lab
	id, ctxs := lab.open(len(lanes))
	var wg sync.WaitGroup
	for i, r := range runs {
		emit := func(state string, data map[string]any) {
			data["id"], data["lane"], data["state"] = id, i, state
			rt.srv.bus.Emit("", "lane", data)
		}
		wg.Go(func() {
			emit("start", map[string]any{"model": r.model, "endpoint": r.up.ep.Name, "note": r.effort.Note})
			q := r.ask(prompt)
			q.onDelta = func(text, reasoning string) { emit("delta", map[string]any{"text": text, "reasoning": reasoning}) }
			q.onLive = func(l Live) { emit("live", map[string]any{"live": l}) }
			m, err := rt.complete(ctxs[i], q)
			out := map[string]any{"text": m.Content, "reasoning": m.Reasoning, "stats": m.Stats}
			switch {
			case errors.Is(err, context.Canceled):
				emit("stopped", out)
			case err != nil:
				out["error"] = redact(err.Error())
				emit("error", out)
			default:
				emit("done", out)
			}
		})
	}
	go func() { wg.Wait(); lab.close(id) }()
	return id, nil
}

// ---- benchmark ----

type BenchPrompt struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// The standard suite: a short answer, code, and a longer prompt that shows what the prompt cache is worth.
var benchSuite = []BenchPrompt{
	{"Short answer", "Explain in three sentences why the sky is blue."},
	{"Code", "Write a Python function that merges two sorted lists into one sorted list, then explain its running time."},
	{"Long prompt", "Summarise this log in five bullet points.\n\n" + strings.Repeat("09:14:02 worker-3 picked job 4821 from the queue, waited 312 ms for a database connection, wrote 1,204 rows and finished in 2.1 s without errors.\n", 16)},
}

type BenchRow struct {
	Prompt    string  `json:"prompt"`
	Cold      bool    `json:"cold"` // nothing of the prompt was in the server's cache
	TTFTMs    int64   `json:"ttft_ms"`
	GenTPS    float64 `json:"gen_tps"`
	PromptTPS float64 `json:"prompt_tps"`
	PromptN   int     `json:"prompt_n"`
	CacheN    int     `json:"cache_n"`
	GenN      int     `json:"gen_n"`
}

type BenchReport struct {
	Endpoint  string     `json:"endpoint"`
	Kind      string     `json:"kind"`
	Model     string     `json:"model"`
	TS        int64      `json:"ts"`
	MaxTokens int        `json:"max_tokens"`
	Rows      []BenchRow `json:"rows"`
	ColdTTFT  float64    `json:"cold_ttft_ms"`
	WarmTTFT  float64    `json:"warm_ttft_ms"`
	AvgTPS    float64    `json:"avg_tps"`
	P95TPS    float64    `json:"p95_tps"` // 95 % of the time the model was at least this fast
	Tokens    int        `json:"tokens"`
	Stopped   bool       `json:"stopped,omitempty"`
}

// tally works out the totals. speeds are the live readings of all runs.
func (b *BenchReport) tally(speeds []float64) {
	mean := func(cold bool) float64 {
		sum, n := 0.0, 0
		for _, r := range b.Rows {
			if r.Cold == cold && r.TTFTMs > 0 {
				sum, n = sum+float64(r.TTFTMs), n+1
			}
		}
		return sum / float64(max(1, n))
	}
	b.ColdTTFT, b.WarmTTFT = mean(true), mean(false)
	tokens, sec := 0, 0.0
	for _, r := range b.Rows {
		b.Tokens += r.PromptN + r.CacheN + r.GenN
		if r.GenTPS > 0 {
			tokens, sec = tokens+r.GenN, sec+float64(r.GenN)/r.GenTPS
		}
	}
	if sec > 0 {
		b.AvgTPS = float64(tokens) / sec
	}
	if len(speeds) > 0 {
		slices.Sort(speeds)
		b.P95TPS = speeds[int(math.Floor(.05*float64(len(speeds)-1)))]
	}
}

func (b *BenchReport) Markdown() string {
	var w strings.Builder
	fmt.Fprintf(&w, "# Benchmark: %s\n\n%s, %s, up to %d tokens per reply, %s\n\n", shortModel(b.Model), b.Endpoint, b.Kind, b.MaxTokens,
		time.Unix(b.TS, 0).Format("2006-01-02 15:04"))
	if b.Stopped {
		w.WriteString("Stopped early: the figures cover the runs below only.\n\n")
	}
	fmt.Fprintf(&w, "| | |\n|---|---:|\n| First token, cold | %.0f ms |\n| First token, warm | %.0f ms |\n| Average speed | %.1f tok/s |\n| Speed held 95 %% of the time | %.1f tok/s |\n| Tokens in total | %d |\n\n",
		b.ColdTTFT, b.WarmTTFT, b.AvgTPS, b.P95TPS, b.Tokens)
	w.WriteString("| Prompt | Cache | First token | Speed | Prompt speed | Prompt tokens | From cache | Generated |\n|---|---|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range b.Rows {
		cache := "warm"
		if r.Cold {
			cache = "cold"
		}
		fmt.Fprintf(&w, "| %s | %s | %d ms | %.1f tok/s | %.0f tok/s | %d | %d | %d |\n", strings.ReplaceAll(r.Prompt, "|", "\\|"), cache,
			r.TTFTMs, r.GenTPS, r.PromptTPS, r.PromptN+r.CacheN, r.CacheN, r.GenN)
	}
	return w.String()
}

type BenchReq struct {
	Choice
	Prompts   []BenchPrompt `json:"prompts"`
	Warm      int           `json:"warm"` // repeats of every prompt after its cold run
	MaxTokens int           `json:"max_tokens"`
}

// Bench runs the suite one request at a time and reports progress as events.
func (rt *Runtime) Bench(in BenchReq) (string, error) {
	if rt.AnyRunning() || rt.srv.lab.busy() {
		return "", errors.New("wait until the running replies are done; they would distort the figures")
	}
	if len(in.Prompts) == 0 {
		in.Prompts = benchSuite
	}
	if len(in.Prompts) > 20 {
		return "", errors.New("a benchmark takes up to 20 prompts")
	}
	in.Warm, in.MaxTokens = min(5, max(1, in.Warm)), min(2048, max(16, in.MaxTokens))
	in.Effort = "" // measured at the default, so that reports can be compared
	r, err := rt.aim(in.Choice, "", Params{"max_tokens": in.MaxTokens, "temperature": 0, "seed": 1})
	if err != nil {
		return "", err
	}
	id, ctxs := rt.srv.lab.open(1)
	go func() {
		defer rt.srv.lab.close(id)
		rep := &BenchReport{Endpoint: r.up.ep.Name, Kind: r.info.Kind, Model: r.model, TS: time.Now().Unix(), MaxTokens: in.MaxTokens, Rows: []BenchRow{}}
		speeds := []float64{}
		step, steps := 0, len(in.Prompts)*(1+in.Warm)
		var failed error
	suite:
		for _, p := range in.Prompts {
			text := "[" + randID(4) + "] " + p.Text // new every time, so no server has the prompt cached
			for i := range 1 + in.Warm {
				step++
				rt.srv.bus.Emit("", "bench", map[string]any{"id": id, "step": step, "steps": steps, "prompt": p.Name, "cold": i == 0, "report": rep})
				q := r.ask(text)
				q.cold = i == 0
				q.onLive = func(l Live) {
					if l.TPS > 0 {
						speeds = append(speeds, l.TPS)
					}
				}
				m, err := rt.complete(ctxs[0], q)
				if err != nil {
					failed = err
					break suite
				}
				s := m.Stats
				rep.Rows = append(rep.Rows, BenchRow{p.Name, i == 0, s.TTFTMs, s.GenPS, s.PromptPS, s.PromptN, s.CacheN, s.GenN})
			}
		}
		rep.Stopped = failed != nil
		rep.tally(speeds)
		out := map[string]any{"id": id, "done": true, "report": rep, "markdown": rep.Markdown()}
		if failed != nil && !errors.Is(failed, context.Canceled) {
			out["error"] = redact(failed.Error())
		}
		rt.srv.bus.Emit("", "bench", out)
	}()
	return id, nil
}

func (s *Server) labRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /api/compare", api(func(r *http.Request) (any, error) {
		in, err := body[struct {
			Prompt string
			Lanes  []Lane
		}](r)
		if err != nil {
			return nil, err
		}
		id, err := s.agents.Compare(in.Prompt, in.Lanes)
		return map[string]string{"id": id}, err
	}))
	m.HandleFunc("GET /api/bench", api(func(r *http.Request) (any, error) { return benchSuite, nil }))
	m.HandleFunc("POST /api/bench", api(func(r *http.Request) (any, error) {
		in, err := body[BenchReq](r)
		if err != nil {
			return nil, err
		}
		id, err := s.agents.Bench(in)
		return map[string]string{"id": id}, err
	}))
	m.HandleFunc("POST /api/lab/{id}/stop", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ Lane *int }](r)
		if err != nil {
			return nil, err
		}
		lane := -1
		if in.Lane != nil {
			lane = *in.Lane
		}
		return nil, s.lab.stop(r.PathValue("id"), lane)
	}))
}
