// One answer in the making: settles server and model, builds the request, streams the reply and runs the tools.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// run is one turn of a session with the model, server and effort behind it.
type run struct {
	rt        *Runtime
	sid, turn string
	in        SendReq
	agent     bool
	choice    Choice
	prompt    string // the session's own system prompt, else the general one
	up        *Upstream
	info      ServerInfo
	model     string
	effort    Effort
	ultra     *ultra
	told      *sync.Map // notices the user has seen
	allow     []string  // the only tools it may use; empty for all
	skill     string    // the skill the user started
	lead      string    // the session this one works for
	name      string    // what the user knows a helper as
	found     []Skill   // what skills returns
}

func (rt *Runtime) newRun(s *Session, in SendReq) *run {
	r := &run{rt: rt, sid: s.ID, in: in, agent: in.Agent || s.Ultra, choice: s.Choice, prompt: cmp.Or(s.System, in.System), told: &sync.Map{}}
	if m, _ := in.Params["model"].(string); r.choice.Model == "" {
		r.choice.Model = m
	}
	if s.Ultra {
		r.ultra = &ultra{readOnly: s.Mode == "plan"}
	}
	if s.Job != nil {
		r.lead, r.name, r.allow, r.skill = s.Job.Lead, s.Title, s.Job.Tools, s.Job.Skill
	}
	if k := in.skill; k != nil {
		r.skill, r.allow = k.Name, k.Tools
		r.aimSkill(k)
	}
	return r
}

// prepare settles which server and model answer, loading the model where the server allows it.
func (r *run) prepare(ctx context.Context) (err error) {
	if r.up, err = r.rt.srv.eps.get(r.choice.Endpoint); err != nil {
		return err
	}
	if r.info, err = r.up.ready(ctx, r.choice.Model, r.phase); err != nil {
		return err
	}
	r.model, r.effort = r.info.Model, planEffort(r.choice.Effort, r.info)
	if n := r.in.MaxSteps; n > 0 {
		r.effort.Steps = min(n, 1000)
	}
	if r.info.Asleep {
		r.phase("Waking " + shortModel(r.model) + "…")
	}
	return nil
}

// phase tells the page what a run is waiting for.
func (r *run) phase(text string) {
	r.rt.srv.bus.Emit(r.sid, "phase", map[string]string{"text": text})
}

// stamp records on a message who was asked and how.
func (r *run) stamp(m *Msg) {
	m.Model, m.Endpoint = cmp.Or(r.model, r.choice.Model), r.choice.Endpoint
	if r.up != nil {
		m.Endpoint = r.up.ep.ID
	}
	m.Effort, m.Mode = cmp.Or(r.effort.Tier, r.choice.Effort, defaultEffort), "chat"
	switch {
	case r.ultra != nil:
		m.Mode = "ultracode"
	case r.agent:
		m.Mode = "agent"
	}
}

func (r *run) system(s *Session, tools []ToolDef, nctx int) string {
	var b strings.Builder
	fill := strings.NewReplacer("{{date}}", time.Now().Format("2006-01-02"), "{{model}}", shortModel(r.model))
	for _, part := range []string{fill.Replace(r.prompt), r.effort.Directive} {
		if part != "" {
			b.WriteString(part + "\n\n")
		}
	}
	if len(tools) == 0 {
		return strings.TrimSpace(b.String())
	}
	if r.ultra != nil {
		b.WriteString(ultraDirective + "\n\n")
	}
	fmt.Fprintf(&b, "You are a coding agent in %s. Permission mode: %s. You reach its files and commands yourself, through tools: never ask the user to paste a file or run a command. "+
		"Read a file before you change it. After a change, run the test or command that shows whether it works, and go on until it does. Paths are relative to the project.\n", s.Root, s.Mode)
	if len(s.Dirs) > 0 {
		b.WriteString("You may also use, with full paths: " + strings.Join(s.Dirs, ", ") + "\n")
	}
	if r.lead != "" {
		b.WriteString("You work for another agent, which reads only your last message. Finish the task you are given, then answer with what it needs to know: results, files with lines, open questions.\n")
	}
	if r.rt.srv.store().hasTasks() {
		b.WriteString("The project has a task board that all agents share: the board tool.\n")
	}
	if s.Mode == modePlan && r.lead != "" {
		b.WriteString("Change nothing.\n")
	} else if s.Mode == modePlan {
		b.WriteString("Change nothing. Look at what matters, then save a plan with the plan tool: goal, steps, files, how to check the result.\n")
	}
	if r.byText() {
		b.WriteString(describeTools(tools))
	} else {
		b.WriteString("If you cannot emit native tool calls, reply with only: " + callForm + "\n")
	}
	if more := r.later(s, tools); len(more) > 0 {
		b.WriteString("More tools, which tool_search has to load before their first use: " + clip(strings.Join(more, ", "), max(400, nctx/8)) + "\n")
	}
	if mem := r.rt.Memory(s.source()); mem != "" {
		b.WriteString("\n" + clip(mem, max(1000, nctx/2)) + "\n") // about 1/8 of the context
	}
	if skills := slices.DeleteFunc(slices.Clone(r.skills(s)), func(k Skill) bool { return !k.Auto }); len(skills) > 0 {
		b.WriteString("\nSkills:\n")
		for _, k := range skills {
			fmt.Fprintf(&b, "- %s: %s\n", k.Name, clip(k.Description, 100))
		}
	}
	return b.String()
}

// assemble builds the next request. share drops below 1 after a server found the last one too long.
func (r *run) assemble(s *Session, path []*Msg, tools []ToolDef, share float64) (assembled, error) {
	nctx := int(float64(r.info.budget()) * share)
	count, lacks := r.up.counter(r.model), r.senses()
	schema := count.of(schemas(tools))
	if lacks.calls = r.byText() || len(tools) == 0; lacks.calls {
		schema = 0 // the tools are part of the instructions
	}
	notes := r.rt.srv.store().pinnedNotes()
	if len(tools) > 0 {
		notes = nil // agents read the whole project memory
	}
	reserve := r.reserve(nctx)
	a, err := assemble(assembleIn{sess: s, path: path, depth: depthOr(r.choice.Memory), system: r.system(s, tools, nctx),
		model: r.model, notes: notes, budget: nctx - reserve - schema, hard: nctx - schema - 64, count: count,
		lacks: lacks})
	a.limit = nctx - reserve/2
	return a, err
}

// senses says what the model cannot take in, and whose reasoning it may get back.
func (r *run) senses() senses {
	lacks := func(b *bool) bool { return b != nil && !*b }
	x := senses{sight: lacks(r.info.Vision), hearing: lacks(r.info.Audio)}
	if dialects[r.info.Kind].decode != nil {
		x.replay = r.up.ep.ID + "/" + r.model
	}
	return x
}

// reserve is the room a request keeps free for the reply: what the user set as its limit, else enough for a
// complete answer.
func (r *run) reserve(nctx int) int {
	if n := r.in.Params.longest(); n > 0 {
		return min(n, nctx/2)
	}
	return r.effort.hold(nctx, r.up.counts(r.info.Kind))
}

// build assembles the next request and measures what it leaves free. History is cut by an estimate. When the
// server counts so much more that a reply has no room, the count corrects the estimate and history is cut again.
func (r *run) build(ctx context.Context, s *Session, tools []ToolDef, share float64) (assembled, request, error) {
	ctx, cancel := context.WithTimeout(ctx, r.rt.patience())
	defer cancel()
	began := time.Now()
	for again := false; ; again = true {
		a, err := r.assemble(s, s.path(s.Head), tools, share)
		if err != nil {
			return a, request{}, err
		}
		q := r.request(a, tools)
		q.began, q.room = began, r.up.measure(ctx, q, true)
		cut := q.room.Exact && q.room.Used > a.limit
		if q.room.Exact {
			r.up.learn(r.model, len(a.sent)+len(schemas(tools)), q.room.Used, cut)
		}
		if again || !cut {
			return a, q, nil
		}
	}
}

func (r *run) request(a assembled, tools []ToolDef) request {
	if r.byText() {
		tools = nil
	}
	return request{up: r.up, info: r.info, model: r.model, effort: r.effort, sid: r.sid, msgs: a.Msgs, tools: tools, params: r.in.Params,
		onDelta: func(text, reasoning string) {
			r.rt.srv.bus.Emit(r.sid, "delta", map[string]string{"text": text, "reasoning": reasoning})
		}}
}

// wire converts transcript messages to the OpenAI request format.
func wire(path []*Msg, lacks senses) []map[string]any {
	out := []map[string]any{}
	asText := map[string]bool{}
	answered := map[string]bool{}
	turn := -1 // reasoning goes back to its author only while the author is still at it
	for i, m := range path {
		switch m.Role {
		case "tool":
			answered[m.CallID] = true
		case "user", "summary":
			turn = i
		}
	}
	// Many chat templates insist on alternating roles, so neighbouring user messages become one.
	user := func(content any) {
		if n := len(out); n > 0 && out[n-1]["role"] == "user" {
			out[n-1]["content"] = joinContent(out[n-1]["content"], content)
			return
		}
		out = append(out, map[string]any{"role": "user", "content": content})
	}
	for at, m := range path {
		switch m.Role {
		case "summary":
			user("Summary of the conversation so far:\n" + m.Content)
		case "tool":
			if asText[m.CallID] {
				user("<tool_response name=\"" + m.Name + "\">\n" + m.Content + "\n</tool_response>")
			} else {
				out = append(out, map[string]any{"role": "tool", "tool_call_id": m.CallID, "content": m.Content})
			}
		case "assistant":
			_, text := cutThink(m.Content) // reasoning is for the reader, not for the next model
			calls := []ToolCall{}
			for _, c := range m.Calls {
				if m.TextCalls {
					asText[c.ID] = true
				} else if lacks.calls {
					asText[c.ID] = true
					text += "\n<tool_call>" + string(jsonOf(map[string]any{"name": c.Function.Name, "arguments": argsJSON(c)})) + "</tool_call>"
				} else if answered[c.ID] { // a cancelled run can leave calls without results
					calls = append(calls, c)
				}
			}
			if text == "" && len(m.Calls) == 0 {
				text = "(stopped before answering)"
			}
			w := map[string]any{"role": "assistant", "content": text}
			if len(calls) > 0 {
				w["tool_calls"] = calls
			}
			if at > turn && lacks.replay != "" && lacks.replay == m.Endpoint+"/"+m.Model && len(calls) == len(m.Calls) && m.Replay != nil {
				w[replayKey] = m.Replay
			}
			out = append(out, w)
		case "user":
			text := m.Content
			var parts []map[string]any
			for _, a := range m.Attachments {
				switch {
				case a.Type == "image" && lacks.sight || a.Type == "audio" && lacks.hearing:
					text += "\n\n[" + a.Type + " attached: " + a.Name + ". This model cannot open it.]"
				case a.Type == "image":
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:" + a.Mime + ";base64," + a.Data}})
				case a.Type == "audio":
					f := "wav"
					if strings.Contains(a.Mime, "mpeg") || strings.Contains(a.Mime, "mp3") {
						f = "mp3"
					}
					parts = append(parts, map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": a.Data, "format": f}})
				default:
					text += "\n\n```" + a.Name + "\n" + a.Data + "\n```"
				}
			}
			var content any = text
			if len(parts) > 0 {
				content = append([]map[string]any{{"type": "text", "text": text}}, parts...)
			}
			user(content)
		}
	}
	return out
}

// joinContent puts the contents of two user messages into one.
func joinContent(a, b any) any {
	if x, ok := a.(string); ok {
		if y, ok := b.(string); ok {
			return x + "\n\n" + y
		}
	}
	list := func(c any) []map[string]any {
		if s, ok := c.(string); ok {
			return []map[string]any{{"type": "text", "text": s}}
		}
		return c.([]map[string]any)
	}
	return slices.Concat(list(a), list(b))
}

type callPart struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type delta struct {
	Content   string     `json:"content"`
	Reasoning string     `json:"reasoning_content"` // llama.cpp, vLLM, DeepSeek
	Thinking  string     `json:"reasoning"`         // Ollama, OpenRouter
	Calls     []callPart `json:"tool_calls"`
}

type choice struct {
	Delta  delta  `json:"delta"`
	Finish string `json:"finish_reason"`
}

type chunk struct {
	Choices  []choice          `json:"choices"`
	Usage    *Usage            `json:"usage"`
	Timings  *Timings          `json:"timings"`
	Progress *Progress         `json:"prompt_progress"`
	Error    json.RawMessage   `json:"error"`
	Replay   []json.RawMessage `json:"-"` // from a dialect: the reply in the server's own words
}

// Progress is how far llama-server has read the prompt.
type Progress struct {
	Total     int `json:"total"`
	Cache     int `json:"cache"`
	Processed int `json:"processed"`
}

// request is one completion: what to send, to whom, and who watches.
type request struct {
	up      *Upstream
	info    ServerInfo
	model   string
	effort  Effort
	sid     string // session that shows the live numbers; empty for background work
	msgs    []map[string]any
	tools   []ToolDef
	params  Params
	prefill bool // the last message is the start of the reply
	cold    bool // measure without the server's prompt cache
	rough   bool // estimate its size instead of having the server count it
	plain   bool // no reasoning
	room    Room // what it leaves of the context; complete works it out when it is missing
	began   time.Time
	onDelta func(text, reasoning string)
	onLive  func(Live)
}

// longest is the limit the user set for the whole reply, 0 without one.
func (p Params) longest() int {
	switch v := p["max_tokens"].(type) {
	case float64:
		return max(0, int(v))
	case int:
		return max(0, v)
	}
	return 0
}

// fitted is the effort for this one request. userCap is the user's own limit for reasoning, 0 without one.
func (q request) fitted(userCap int) Effort {
	longest := q.params.longest()
	if m := q.info.MaxOut; m > 0 && (longest == 0 || m < longest) {
		longest = m
	}
	if q.plain {
		userCap = -1
	}
	q.info.Think = q.up.corrected(q.model, q.info.Think) // an earlier step can have shown more
	return planEffort(q.effort.Tier, q.info).fit(q.room, q.info.Think, longest, userCap)
}

// Sampling fields: the first list works with every OpenAI-style server, the second is llama.cpp's own.
var (
	commonFields = []string{"temperature", "top_p", "seed", "max_tokens", "stop"}
	llamaFields  = []string{"top_k", "min_p", "repeat_penalty", "grammar", "json_schema"}
)

func (q request) body() map[string]any {
	req := map[string]any{"messages": q.msgs, "stream": true, "stream_options": map[string]any{"include_usage": true}}
	llama := q.info.Kind == kindLlama
	set := func(k string) any {
		if v, ok := q.params[k]; ok && v != nil && v != "" {
			return v
		}
		return nil
	}
	for _, k := range commonFields {
		if v := set(k); v != nil {
			req[k] = v
		}
	}
	if llama {
		req["timings_per_token"], req["return_progress"], req["cache_prompt"] = true, true, !q.cold
		for _, k := range llamaFields {
			if v := set(k); v != nil {
				req[k] = v
			}
		}
	} else if v := set("json_schema"); v != nil {
		req["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "reply", "schema": v}}
	}
	if q.model != "" {
		req["model"] = q.model
	}
	if len(q.tools) > 0 {
		req["tools"] = q.tools
	}
	q.effort.apply(req)
	if q.info.Kind == kindResponses && q.effort.Control != byNothing {
		req["reasoning_summary"] = "auto"
	}
	if q.prefill && llama {
		req["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	for _, k := range slices.Collect(maps.Keys(req)) {
		if q.up.refuses(q.model, k) {
			yield(req, k)
		}
	}
	return req
}

// optional are the fields a request can do without when a server turns them down. The limits for reasoning come
// first: a complaint that names one of them is not about reasoning_effort.
var optional = []string{capLlama, capVLLM, capQwen, "enable_thinking", capOpen, capAnthropic, capGemini, "reasoning_summary",
	"reasoning_effort", "max_tokens", "temperature", "top_p", "seed", "stop", "stream_options", "response_format"}

// yield gives in to a server that refuses a field and says what it did.
func yield(req map[string]any, field string) string {
	v := req[field]
	delete(req, field)
	if field == "max_tokens" { // newer OpenAI models renamed it
		req["max_completion_tokens"] = v
		return "The server wants max_completion_tokens instead of max_tokens."
	}
	return "The server refused " + field + ". Sent without it."
}

// refusedField finds the optional field an error message complains about.
func refusedField(err error, req map[string]any) string {
	if code := statusOf(err); code != http.StatusBadRequest && code != http.StatusUnprocessableEntity {
		return ""
	}
	if _, long := overflow(err); long {
		return ""
	}
	for _, k := range optional {
		words := k
		switch k {
		case "reasoning_effort":
			words = "reasoning|reasoning_effort|think|thinking|thinkingLevel|output_config|effort"
		case "reasoning_summary":
			words = "summary|summaries"
		case "max_tokens":
			words = "max_tokens|max_output_tokens|maxOutputTokens"
		case capGemini:
			words = "thinking.?budget"
		}
		if _, sent := req[k]; sent && regexp.MustCompile(`(?i)\b(`+words+`)\b`).MatchString(err.Error()) {
			return k
		}
	}
	return ""
}

var (
	number    = regexp.MustCompile(`\d+`)
	levelName = regexp.MustCompile(`(?i)\b(` + strings.Join(effortLevels, "|") + `)\b`)
)

// giveIn changes the field a server refused, remembers it for this model and says what it did.
func (q request) giveIn(req map[string]any, field string, err error) string {
	if field == "reasoning_effort" && levelName.MatchString(err.Error()) { // without a word about the value it does not know the parameter
		level, _ := req[field].(string)
		q.up.refuse(q.model, effortPrefix+level)
		delete(req, field)
		if (level == "xhigh" || level == "max") && !q.up.refuses(q.model, effortPrefix+"high") {
			req[field] = "high"
		}
		return "The server refused reasoning effort " + level + "."
	}
	var se *statusError
	if limit := limitIn(req, field); limit > 0 && field == q.effort.Cap && errors.As(err, &se) {
		most := 0
		low, _ := capRange(field)
		for _, w := range number.FindAllString(se.Msg, -1) { // models differ in the largest limit they take, and the message names it
			if n, _ := strconv.Atoi(w); n >= low && n < limit {
				most = max(most, n)
			}
		}
		if most > 0 {
			q.up.refuse(q.model, capPrefix+strconv.Itoa(most))
			setLimit(req, field, most)
			return fmt.Sprintf("The server takes at most %d tokens for the reasoning.", most)
		}
	}
	q.up.refuse(q.model, field)
	return yield(req, field)
}

// shrink takes back room that an estimate gave to the reasoning, after the server found the request too long. It
// reports whether there was any, so that history is only shortened when nothing else helps.
func (q request) shrink(req map[string]any) bool {
	limit := limitIn(req, capOpen)
	if q.effort.Cap != capOpen || limit == 0 || q.params.longest() > 0 {
		return false
	}
	delete(req, "max_tokens")
	delete(req, capOpen)
	if low, _ := capRange(capOpen); limit/2 >= low {
		setLimit(req, capOpen, limit/2)
		req["max_tokens"] = limit/2 + min(q.effort.Answer, limit/2)
	}
	return true
}

// open sends the request, waits while the server is starting or busy, and drops fields it refuses.
func (rt *Runtime) open(ctx context.Context, q request, req map[string]any, x *Exchange) (*http.Response, error) {
	note := func(text string) {
		if q.sid != "" {
			rt.srv.bus.Emit(q.sid, "phase", map[string]string{"text": text})
		}
	}
	for waits := 0; ; {
		path, native := "/v1/chat/completions", req
		if d := dialects[q.info.Kind]; d.encode != nil {
			path, native = d.encode(q, req)
		}
		b, err := json.Marshal(native)
		if err != nil {
			return nil, err
		}
		x.sending(path, b)
		res, err := q.up.do(ctx, "POST", path, b)
		x.answered(res, err)
		if err == nil {
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if forget(err, req) { // the server no longer accepts its own reasoning; it can work without it
			continue
		}
		if k := refusedField(err, req); k != "" { // every round removes or lowers a field, so this ends
			note(q.giveIn(req, k, err))
			continue
		}
		if _, long := overflow(err); long && q.shrink(req) {
			continue
		}
		var se *statusError
		errors.As(err, &se)
		busy := se != nil && (se.Code == http.StatusServiceUnavailable || se.Code == http.StatusTooManyRequests)
		pause := backoff(waits)
		switch {
		case busy && se.Code == http.StatusServiceUnavailable && q.info.Kind == kindLlama: // Stop or the idle limit ends this
			note("The server is loading its model…")
			pause = time.Second
		case (busy || isDial(err)) && waits < retries:
			if se != nil {
				pause = max(se.Wait, pause)
			}
			note(fmt.Sprintf("The server is not ready. Trying again in %.0f s…", math.Ceil(pause.Seconds())))
		default:
			return nil, err
		}
		waits++
		if err := sleep(ctx, pause); err != nil {
			return nil, err
		}
	}
}

// ticking calls tick whenever data arrives.
type ticking struct {
	io.Reader
	tick func()
}

func (t ticking) Read(p []byte) (int, error) {
	n, err := t.Reader.Read(p)
	if n > 0 {
		t.tick()
	}
	return n, err
}

// patience is how long a server may stay silent.
func (rt *Runtime) patience() time.Duration {
	return time.Duration(rt.srv.prefs.num("timeout_s", 300, 10, 3600)) * time.Second
}

// thinkCap is the user's own limit for reasoning, 0 without one.
func (rt *Runtime) thinkCap() int { return rt.srv.prefs.num("think_cap", 0, 0, 1<<20) }

// complete streams one model reply. On cancel it returns what arrived so far plus the error.
func (rt *Runtime) complete(ctx context.Context, q request) (*Msg, error) {
	m := &Msg{Role: "assistant", Model: q.model}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	limit := rt.patience()
	idle := time.AfterFunc(limit, func() {
		stop(fmt.Errorf("the server sent nothing for %.0f seconds; the limit is in Settings", limit.Seconds()))
	})
	defer idle.Stop()

	mt := newMeter(time.Now)
	if !q.began.IsZero() { // waiting for the count is waiting for the reply
		mt.start = q.began
	}
	if q.room.Ctx == 0 {
		q.room = q.up.measure(ctx, q, !q.rough && !q.prefill)
	}
	q.effort = q.fitted(rt.thinkCap())
	if q.prefill && q.info.Kind == kindLlama { // a reply cannot be continued with its reasoning switched on
		q.effort.Level, q.effort.Cap, q.effort.Control = "", "", byNothing
	}
	req := q.body()
	x := rt.srv.inspect.begin(q)
	var content, reasoning strings.Builder
	var last Timings
	var usage *Usage
	finish := ""
	calls := map[int]*ToolCall{}
	read := readChunk
	if d := dialects[q.info.Kind]; d.decode != nil {
		read = d.decode()
	}
	res, err := rt.open(ctx, q, req, x)
	if err == nil {
		err = readSSE(ticking{res.Body, func() { idle.Reset(limit) }}, func(data []byte) error {
			x.chunk(data)
			c, err := read(data)
			if err != nil {
				return fmt.Errorf("the server sent a broken chunk: %w", err)
			}
			if c.Replay != nil {
				m.Replay = c.Replay
			}
			if len(c.Error) > 0 && string(c.Error) != "null" {
				return errors.New("the server stopped with an error: " + explain(http.StatusInternalServerError, data))
			}
			if c.Timings != nil {
				last = *c.Timings
				q.up.mu.Lock()
				q.up.timings = last
				q.up.mu.Unlock()
			}
			if c.Usage != nil {
				usage = c.Usage
			}
			if c.Progress != nil && q.sid != "" {
				rt.srv.bus.Emit(q.sid, "progress", c.Progress)
			}
			text, thought, called := "", "", ""
			for _, ch := range c.Choices {
				text += ch.Delta.Content
				thought += ch.Delta.Reasoning + ch.Delta.Thinking
				finish = cmp.Or(ch.Finish, finish)
				for _, d := range ch.Delta.Calls {
					t := calls[d.Index]
					if t == nil {
						t = &ToolCall{ID: cmp.Or(d.ID, "call_"+randID(4)), Type: "function"}
						calls[d.Index] = t
					}
					t.Function.Name += d.Function.Name
					t.Function.Arguments += d.Function.Arguments
					called += d.Function.Name + d.Function.Arguments
				}
			}
			mt.add(text, thought, called, c.Timings)
			if text != "" || thought != "" {
				content.WriteString(text)
				reasoning.WriteString(thought)
				if q.onDelta != nil {
					q.onDelta(text, thought)
				}
			}
			if l, ok := mt.due(); ok {
				if q.sid != "" {
					rt.srv.bus.Emit(q.sid, "stream", l)
				}
				if q.onLive != nil {
					q.onLive(l)
				}
			}
			return nil
		})
		res.Body.Close()
		if wasCut(err) {
			err = &netError{"the server closed the connection before the reply was complete", err}
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if cause := context.Cause(ctx); err != nil && cause != nil {
		err = cause
	}
	m.Reasoning = reasoning.String()
	thought, answer := cutThink(content.String())
	if m.Content = answer; thought != "" {
		m.Reasoning = strings.TrimSpace(m.Reasoning + "\n" + thought)
	}
	m.Stats = mt.stats(last, usage)
	m.Stats.Control, m.Stats.ThinkCap = q.effort.sent(req)
	if n := m.Stats.ThinkCap; limitIn(req, q.effort.Cap) > 0 && m.Stats.ReasonN > n+n/2+256 {
		q.up.refuse(q.model, looseCap) // it took the limit and went past it
	}
	if finish == "length" {
		m.Stats.Finish = finish
	}
	m.Stats.Cost = q.up.price(q.model, m.Stats)
	for _, i := range slices.Sorted(maps.Keys(calls)) {
		m.Calls = append(m.Calls, *calls[i])
	}
	x.end(err, m.Stats)
	if m.Stats.GenN > 0 {
		rt.srv.tally.add(q.up.ep, q.model, m.Stats)
	}
	return m, err
}

// nudge is said once when the first reply to the user only talks about files. Small models do that in about one of
// six tasks, and nearly always go to work after it.
const nudge = "No tool was used, so nothing has been done yet. Do it yourself now: reply with a tool call. Only if this needs no tool at all, answer it directly."

// unchanged stands in for a result that is in the request already.
const unchanged = "Same result as before, shown above. Nothing has changed, so do not look again. Take the next step now: change the file, or run the command."

var quoted = regexp.MustCompile("`([^`\\s]+)`")

// namesFile reports a text that quotes the name of a file in the project.
func namesFile(root, text string) bool {
	return slices.ContainsFunc(quoted.FindAllStringSubmatch(text, 20), func(m []string) bool {
		p := filepath.FromSlash(m[1])
		if !filepath.IsLocal(p) {
			return false
		}
		fi, err := os.Stat(filepath.Join(root, p))
		return err == nil && fi.Mode().IsRegular()
	})
}

func (r *run) loop(ctx context.Context) error {
	rt := r.rt
	if err := r.prepare(ctx); err != nil {
		return err
	}
	last, same := "", 0
	broken := map[string]int{}
	seen, idle := map[string]string{}, 0 // what the looking tools returned, and how often in a row that was known
	share := 1.0
	for step := 0; step < r.effort.Steps; step++ {
		rt.mu.Lock()
		notes := rt.inbox[r.sid]
		delete(rt.inbox, r.sid)
		rt.mu.Unlock()
		s, err := rt.worker(r.sid)
		if err != nil {
			return err
		}
		if step == 0 && r.ultra != nil && len(s.Todos) > 0 && len(openTodos(s.Todos)) == 0 { // the last task's finished plan
			if err := rt.setTodos(r.sid, nil); err != nil {
				return err
			}
			s.Todos = nil
		}
		for _, n := range notes {
			m := &Msg{Parent: s.Head, Role: "user", Content: n.String()}
			if r.stamp(m); n.from != "" {
				m.Auto, m.Name = true, "news"
			}
			if err := rt.add(r.sid, m); err != nil {
				return err
			}
			if !m.Auto { // what changes from here on belongs to this message
				r.turn = m.ID
			}
			s.Msgs, s.Head = append(s.Msgs, m), m.ID
		}
		tools := r.tools(s)
		req, q, err := r.build(ctx, s, tools, share)
		if err != nil {
			return err
		}
		saved := r.saved(ctx, req)
		m, cerr := rt.complete(ctx, q)
		if fit, long := overflow(cerr); long && m.Content+m.Reasoning == "" && share > .1 {
			share *= fit // the estimate was too low: send less of the history
			step--
			continue
		}
		if len(q.tools) > 0 && m.Content+m.Reasoning == "" && refusesTools(cerr) {
			r.up.refuse(r.model, toolsField)
			r.phase("This server takes no tools. Describing them in words…")
			step--
			continue
		}
		m.Parent = s.Head
		r.stamp(m)
		m.Stats.SavedN, m.Stats.SavedEst = saved()
		r.learn(req, tools, m.Stats)
		if len(tools) > 0 && len(m.Calls) == 0 && cerr == nil {
			if m.Calls = textCalls(m.Content, r.offer(s)); m.Calls == nil && isLocalHost(r.up.host()) {
				m.Calls = closingCall(m.Content, s.path(s.Head), r.offer(s))
			}
			m.TextCalls = m.Calls != nil
		}
		if m.Stats.Finish != "length" { // a call that was cut off is reported as it is, not mended
			for i, c := range m.Calls {
				m.Calls[i], _ = fixCall(r.offer(s), c)
			}
		}
		if m.Content != "" || m.Reasoning != "" || len(m.Calls) > 0 {
			if err := rt.add(r.sid, m); err != nil {
				return err
			}
		}
		if cerr != nil {
			return cerr
		}
		if len(m.Calls) == 0 {
			if m.ID == "" {
				return errors.New("the model gave no answer")
			}
			if r.in.unattended && m.Stats.Finish == "length" { // else the user sees it and can have it continued
				return errors.New("the answer was cut off at the token limit")
			}
			name, text := "ultracode", ""
			if r.ultra != nil {
				text = r.ultra.next(s.Todos, m.Content)
			} else if x := s.find(s.Head); len(tools) > 0 && isLocalHost(r.up.host()) && x != nil && x.Role == "user" && !x.Auto && namesFile(s.Root, m.Content) {
				name, text = "nudge", nudge
			}
			if text == "" {
				return nil
			}
			n := &Msg{Parent: m.ID, Role: "user", Name: name, Auto: true, Content: text}
			r.stamp(n)
			if err := rt.add(r.sid, n); err != nil {
				return err
			}
			continue
		}
		parent := m.ID
		key := ""
		for _, c := range m.Calls {
			key += c.Function.Name + c.Function.Arguments
		}
		if key == last {
			same++
		} else {
			last, same = key, 0
		}
		if same == 2 { // small models can loop on a failing call until the step limit
			return errors.New("stopped: the model repeated the same tool call three times")
		}
		stuck := false
		for _, c := range m.Calls {
			res := r.call(ctx, s, c)
			res.Parent, res.Role, res.CallID, res.Name = parent, "tool", c.ID, c.Function.Name
			k := c.Function.Name + c.Function.Arguments
			if !lookTools[c.Function.Name] {
				idle = 0
			} else if text := res.Content; seen[k] != text {
				seen[k], idle = text, 0
			} else if strings.Contains(req.sent, text) { // small models read the same files over and over
				res.Content, idle = unchanged, idle+1
			}
			if err := rt.add(r.sid, res); err != nil {
				return err
			}
			parent = res.ID
			if r.ultra != nil {
				r.ultra.saw(c.Function.Name, res.Content)
			}
			if strings.HasPrefix(res.Content, "error: ") {
				broken[k]++
				stuck = stuck || broken[k] == 3
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if idle > 4 {
			return errors.New("stopped: the model keeps looking at things it has seen already")
		}
		if stuck { // catches edit/read/edit loops that the consecutive check misses
			return errors.New("stopped: the same tool call failed three times")
		}
	}
	if r.in.MaxSteps > 0 {
		return stepLimit(fmt.Sprintf("stopped after %d tool steps, the limit set for this run", r.effort.Steps))
	}
	return stepLimit(fmt.Sprintf("stopped after %d tool steps, the limit at %s effort", r.effort.Steps, r.effort.Tier))
}

type stepLimit string

func (e stepLimit) Error() string { return string(e) }

// learn improves the token estimate for this model. Images would distort it: their cost is not in the text.
func (r *run) learn(req assembled, tools []ToolDef, st *Stats) {
	for _, m := range req.Msgs {
		if _, parts := m["content"].([]map[string]any); parts {
			return
		}
	}
	r.up.learn(r.model, len(req.sent)+len(schemas(tools)), st.PromptN+st.CacheN, false)
}

// schemas is the text the tool definitions add to a prompt.
func schemas(tools []ToolDef) string {
	if len(tools) == 0 {
		return ""
	}
	b, _ := json.Marshal(tools)
	return string(b)
}

// saved counts, while the reply is being written, the prompt tokens the session memory left out.
func (r *run) saved(ctx context.Context, a assembled) func() (int, bool) {
	if !a.Shortened {
		return func() (int, bool) { return 0, false }
	}
	type result struct {
		n   int
		est bool
	}
	c := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		full, ok1 := r.up.count(ctx, r.model, a.full)
		sent, ok2 := r.up.count(ctx, r.model, a.sent)
		c <- result{max(0, full-sent), !ok1 || !ok2}
	}()
	return func() (int, bool) { v := <-c; return v.n, v.est }
}

// extend asks the model to carry on from a reply and stores the longer text as a sibling branch.
func (rt *Runtime) extend(ctx context.Context, sid string, s *Session, old *Msg, in SendReq) error {
	r := rt.newRun(s, in)
	r.agent, r.ultra = false, nil
	if err := r.prepare(ctx); err != nil {
		return err
	}
	if !r.info.Caps.Continue {
		return errors.New("this server cannot continue a reply; ask for the rest in a new message")
	}
	a, err := r.assemble(s, s.path(old.ID), nil, 1)
	if err != nil {
		return err
	}
	if err := rt.srv.store().append(sid, rec{T: "head", ID: old.Parent}); err != nil {
		return err
	}
	rt.srv.bus.Emit(sid, "delta", map[string]string{"text": old.Content, "reasoning": old.Reasoning})
	q := r.request(a, nil)
	q.prefill = true
	m, cerr := rt.complete(ctx, q)
	m.Parent = old.Parent
	m.Content = old.Content + strings.TrimPrefix(m.Content, old.Content) // some servers echo the prefix
	m.Reasoning = old.Reasoning + m.Reasoning
	r.stamp(m)
	if m.Content == old.Content && m.Reasoning == old.Reasoning { // nothing new arrived
		if err := rt.srv.store().append(sid, rec{T: "head", ID: old.ID}); err != nil {
			return err
		}
		return cmp.Or(cerr, errors.New("the model had nothing to add"))
	}
	if err := rt.add(sid, m); err != nil {
		return err
	}
	return cerr
}

func (rt *Runtime) setTodos(sid string, todos []Todo) error {
	if todos == nil {
		todos = []Todo{}
	}
	if err := rt.srv.store().append(sid, rec{T: "todo", Todos: todos}); err != nil {
		return err
	}
	rt.srv.bus.Emit(sid, "todo", todos)
	return nil
}

// compact has the model write a summary that later requests start from.
func (rt *Runtime) compact(ctx context.Context, sid string) error {
	s, err := rt.srv.store().Load(sid)
	if err != nil {
		return err
	}
	r := rt.newRun(s, SendReq{})
	if err := r.prepare(ctx); err != nil {
		return err
	}
	var b strings.Builder
	for _, m := range wire(s.path(s.Head), senses{sight: true, hearing: true}) {
		c, _ := m["content"].(string)
		fmt.Fprintf(&b, "%s: %s\n", m["role"], clip(c, 1200))
	}
	if b.Len() == 0 {
		return errors.New("nothing to compact")
	}
	r.phase("Writing a summary…")
	room := r.info.budget()
	msgs := []map[string]any{{"role": "user", "content": "Summarize this session for continuing the work: goal, decisions, files changed, open items. Be brief.\n\n" + clip(b.String(), room*2)}}
	m, err := rt.complete(ctx, request{up: r.up, info: r.info, model: r.model, msgs: msgs, rough: true, plain: true,
		params: Params{"max_tokens": min(800, room/5), "temperature": 0.2}})
	if err != nil {
		return err
	}
	if strings.TrimSpace(m.Content) == "" {
		return errors.New("model returned an empty summary; history kept")
	}
	r.stamp(m)
	m.Role, m.Parent, m.Reasoning, m.Calls, m.Stats = "summary", s.Head, "", nil, nil
	return rt.add(sid, m)
}

func (rt *Runtime) Compact(sid string) error {
	if _, err := rt.srv.store().Load(sid); err != nil {
		return err
	}
	return rt.start(sid, nil, func(ctx context.Context) error { return rt.compact(ctx, sid) })
}

// peek is a run that is only looked at: it loads no model and works without a server. Without an id it is a chat
// that does not exist yet.
func (rt *Runtime) peek(sid string, in SendReq) (*Session, *run, error) {
	s, err := &Session{Meta: Meta{Root: rt.srv.project(), Mode: rt.srv.cfg.Mode}}, error(nil)
	if sid != "" {
		if s, err = rt.srv.store().Load(sid); err != nil {
			return nil, nil, err
		}
	}
	if in.Choice != nil {
		if err := in.Choice.check(); err != nil {
			return nil, nil, err
		}
		s.Choice = *in.Choice
	}
	r := rt.newRun(s, in)
	if r.up, err = rt.srv.eps.get(r.choice.Endpoint); err != nil {
		r.up = rt.srv.up()
	}
	r.info = r.up.about(r.up.known(), r.choice.Model)
	r.model = cmp.Or(r.info.Model, r.choice.Model)
	r.effort = planEffort(r.choice.Effort, r.info)
	return s, r, nil
}

// Budget works out for every tier what the next message would leave free and how the reply would share it. Only
// the tier in use is counted by the server; the others differ from it by little, and that is estimated.
func (rt *Runtime) Budget(ctx context.Context, sid string, in SendReq) (any, error) {
	s, r, err := rt.peek(sid, in)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tools := r.tools(s)
	view := append(slices.Clone(s.path(s.Head)), &Msg{ID: "next", Role: "user", Content: in.Content, Attachments: in.Attachments})
	next := func() request {
		a, _ := r.assemble(s, view, tools, 1) // a request that is too long has no room left, and that is the answer
		return r.request(a, tools)
	}
	mine := r.effort.Tier
	q := next()
	room, rough := r.up.measure(ctx, q, r.info.Caps.Tokenize && r.up.awake(r.model)), r.up.measure(ctx, q, false).Used
	efforts := []Effort{}
	for _, t := range tiers {
		r.effort = planEffort(t.name, r.info)
		q := next()
		q.room = roomFor(room.Ctx, max(0, room.Used+r.up.measure(ctx, q, false).Used-rough), room.Exact)
		efforts = append(efforts, q.fitted(rt.thinkCap()))
	}
	return map[string]any{"model": r.model, "known": r.info.NCtx > 0, "room": room, "limit": r.in.Params.longest(), "tier": mine, "efforts": efforts,
		"think": r.info.Think}, nil
}

// Recall shows the shared memory of a session: what is pinned, what the next request would hold, and what
// each depth saves.
func (rt *Runtime) Recall(ctx context.Context, sid string, agent bool) (any, error) {
	s, r, err := rt.peek(sid, SendReq{Agent: agent})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	path := s.path(s.Head)
	view, extra := path, 0
	if n := len(path); n == 0 || path[n-1].Role != "user" { // stand-in for the message to come
		view, extra = append(slices.Clone(path), &Msg{ID: "next", Role: "user"}), 1
	}
	tools := r.tools(s)
	depth := depthOr(r.choice.Memory)
	modes, full := map[string]any{}, -1
	fixed, exact := r.up.count(ctx, r.model, schemas(tools))
	var now assembled
	for _, d := range depths {
		r.choice.Memory = d
		a, err := r.assemble(s, view, tools, 1)
		if full < 0 {
			n, ok := r.up.count(ctx, r.model, a.full)
			full, exact = n+fixed, exact && ok
		}
		sent, ok := r.up.count(ctx, r.model, a.sent)
		exact = exact && ok
		sent += fixed
		v := map[string]any{"sent": sent, "saved": 0, "turns": a.Turns - extra, "kept": a.Kept - extra, "shortened": a.Shortened}
		if a.Shortened { // the same text can differ by a token
			v["saved"] = max(0, full-sent)
		}
		if err != nil {
			v["error"] = err.Error()
		}
		modes[d] = v
		if d == depth {
			now = a
		}
	}
	return map[string]any{"depth": depth, "model": r.model, "n_ctx": r.info.NCtx, "reserve": r.reserve(r.info.budget()), "full": full, "exact": exact,
		"modes": modes, "ledger": now.Ledger, "handoff": now.Handoff, "facts": append([]Fact{}, s.Facts...), "plan": s.Todos,
		"files": append([]string{}, changed(path)...), "failing": append([]string{}, failing(path, nil)...)}, nil
}

// Context accounts for the next request: what each part of it takes, what is left, and how the reply may use that.
func (rt *Runtime) Context(ctx context.Context, sid string, agent bool) (any, error) {
	s, r, err := rt.peek(sid, SendReq{Agent: agent})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	exact := true
	count := func(text string) int {
		if text == "" {
			return 0
		}
		n, ok := r.up.count(ctx, r.model, text)
		exact = exact && ok
		return n
	}
	tools := r.tools(s)
	view := s.path(s.Head)
	a, aerr := r.assemble(s, view, tools, 1)
	q := r.request(a, tools)
	q.room = r.up.measure(ctx, q, r.info.Caps.Tokenize && r.up.awake(r.model))

	system, hist, results := "", "", ""
	for i, m := range a.Msgs {
		text := flat([]map[string]any{m})
		switch {
		case i == 0 && m["role"] == "system":
			system = text
		case m["role"] == "tool":
			results += text
		default:
			hist += text
		}
	}
	guide, notes := "", ""
	if len(tools) > 0 {
		all := clip(rt.guidance(s.source())+rt.noted(), max(1000, r.info.budget()/2)) // as the instructions hold it
		guide, notes, _ = strings.Cut(all, "## MEMORY.md\n")
	}
	described := schemas(q.tools)
	if r.byText() {
		described = describeTools(tools)
	}
	toolsN, guideN, notesN, ledgerN := count(described), count(guide), count(notes), count(a.Ledger)
	rest := count(system) - guideN - notesN - ledgerN
	if r.byText() {
		rest -= toolsN
	}
	later := r.later(s, tools)
	parts := []map[string]any{{"name": "system", "tokens": max(0, rest)}, {"name": "instructions", "tokens": guideN}, {"name": "notes", "tokens": notesN},
		{"name": "tools", "tokens": toolsN}, {"name": "ledger", "tokens": ledgerN}, {"name": "history", "tokens": count(hist)}, {"name": "tool results", "tokens": count(results)}}
	e := q.fitted(rt.thinkCap())
	out := map[string]any{"n_ctx": r.info.NCtx, "model": r.model, "parts": parts, "exact": exact && q.room.Exact, "room": q.room, "effort": e,
		"think": e.Think, "answer": e.Answer, "depth": depthOr(r.choice.Memory), "shortened": a.Shortened, "deferred": later, "by_text": r.byText()}
	if len(later) > 0 {
		out["deferred_tokens"] = max(0, count(schemas(r.offer(s)))-count(schemas(tools)))
	}
	if aerr != nil {
		out["error"] = aerr.Error()
	}
	return out, nil
}
