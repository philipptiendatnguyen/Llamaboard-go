// Effort tiers: what each one changes in a request, within what the server in use supports.
package main

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// ThinkCaps is how much control the model in use gives over its reasoning.
type ThinkCaps struct {
	Known   bool     `json:"known"`             // the server has described the model
	Thinks  bool     `json:"thinks"`            // it reasons before it answers
	Levels  []string `json:"levels,omitempty"`  // reasoning_effort values it tells apart
	Refused []string `json:"refused,omitempty"` // values it answers with an error
	Switch  bool     `json:"switch"`            // reasoning can be turned off
	Cap     string   `json:"cap,omitempty"`     // request field that limits reasoning in tokens
	Most    int      `json:"most,omitempty"`    // largest limit that field took, 0 when nothing was refused
	Loose   bool     `json:"loose,omitempty"`   // it took a limit and reasoned past it
	Try     bool     `json:"try"`               // nothing is known, so send the value and see
	Adapt   bool     `json:"-"`                 // Anthropic: the model decides itself how long to think, within a level
}

// The request fields that limit reasoning in tokens. Every server has its own.
const (
	capLlama = "thinking_budget_tokens" // llama.cpp
	capVLLM  = "thinking_token_budget"  // vLLM
	capOpen  = "reasoning"              // OpenRouter: an object with max_tokens
	capQwen  = "thinking_budget"        // Alibaba Model Studio and SiliconFlow, next to enable_thinking

	capAnthropic = "budget_tokens"  // Anthropic models without adaptive thinking
	capGemini    = "thinkingBudget" // Gemini 2.5
)

// capRange is the smallest and the largest limit a field takes. With less room than the smallest, reasoning is
// turned off.
func capRange(field string) (low, high int) {
	switch field {
	case capOpen, capAnthropic:
		return 1024, math.MaxInt32
	case capGemini:
		return 512, 24576 // what every 2.5 model takes
	case capQwen:
		return 128, 32768
	}
	return 64, math.MaxInt32 // a sentence or two of reasoning is worth nothing
}

// Room is what one request leaves of the context.
type Room struct {
	Ctx    int  `json:"n_ctx"`
	Used   int  `json:"used"`   // instructions, tools, history and the new message
	Exact  bool `json:"exact"`  // counted by the server, else estimated
	Margin int  `json:"margin"` // for what the count can miss
	Free   int  `json:"free"`
}

func roomFor(nctx, used int, exact bool) Room {
	m := min(256, nctx/32)
	if !exact {
		m += used / 10
	}
	return Room{nctx, used, exact, m, max(0, nctx-used-m)}
}

// answerFloor is the room a complete answer needs, code included, within a context or limit of n tokens.
func answerFloor(n int) int { return min(4096, n/5) }

// What holds a model to a limit for its reasoning.
const (
	byCap     = "cap"     // the server ends it at a number of tokens
	byLevel   = "level"   // the server gets a level but no number
	byPrompt  = "prompt"  // only instructions
	byDefault = "default" // nothing is sent: the server does what it always does
	byNothing = "off"     // there is no reasoning
	byUnknown = "unknown" // the model has to be loaded first
)

// Effort is a tier worked out for one model and, after fit, for one request.
type Effort struct {
	Tier      string `json:"tier"`
	Level     string `json:"level,omitempty"` // sent as reasoning_effort
	Cap       string `json:"cap,omitempty"`   // request field that carries Think to the server
	Control   string `json:"control"`
	Think     int    `json:"think"`  // most tokens for reasoning, 0 when no limit reaches the server
	Answer    int    `json:"answer"` // tokens kept for the answer
	Steps     int    `json:"steps"`  // tool steps before a run stops
	Directive string `json:"directive,omitempty"`
	Note      string `json:"note"`
}

const defaultEffort = "medium"

// effortLevels are the values servers know for reasoning_effort.
var effortLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

type tier struct {
	name      string
	levels    []string // reasoning_effort values, best match first
	think     float64  // share of what the answer leaves over
	answer    float64  // share of the free context
	most      int      // longest answer to plan for
	hold      int      // most room to take from the history
	steps     int
	directive string
}

var tiers = []tier{
	{"low", []string{"low", "minimal"}, .15, .10, 4096, 1024, 10, "Answer directly and briefly, without background nobody asked for."},
	{"medium", []string{"medium"}, .35, .12, 8192, 8192, 25, ""},
	{"high", []string{"high"}, .60, .15, 12288, 8192, 40, "Think the problem through step by step before you answer."},
	{"extra", []string{"xhigh", "high"}, .80, .15, 16384, 8192, 60, "Think the problem through step by step, then check your answer for mistakes before you finish it."},
	{"max", []string{"max", "xhigh", "high"}, 1, .15, 16384, 8192, 100, "Work the problem through thoroughly: compare approaches, verify every step, and say what you could not confirm."},
}

// tierAt finds a tier. An unknown name means Medium.
func tierAt(name string) int {
	if at := slices.IndexFunc(tiers, func(t tier) bool { return t.name == name }); at >= 0 {
		return at
	}
	return tierAt(defaultEffort)
}

func validEffort(name string) bool { return tiers[tierAt(name)].name == name }

// planEffort settles what a tier sends to a model. The numbers depend on the request and come from fit.
func planEffort(name string, info ServerInfo) Effort {
	at, th := tierAt(name), info.Think
	t := tiers[at]
	e := Effort{Tier: t.name, Cap: th.Cap, Steps: t.steps, Directive: t.directive}
	if th.Cap == "" || th.Cap == capLlama || th.Cap == capVLLM { // the others take a number or a level, not both
		e.Level = th.level(at)
	}
	return e
}

// hold is the room the history has to leave free: enough for a complete answer. Reasoning takes what is left
// over and never pushes history out. counted says that the server will count the finished request.
func (e Effort) hold(nctx int, counted bool) int {
	return min(answerFloor(nctx)+roomFor(nctx, nctx, counted).Margin, tiers[tierAt(e.Tier)].hold, nctx/4)
}

// fit divides the free context between reasoning and answer. longest limits the whole reply and most the
// reasoning; 0 means nobody has set a limit. A negative most leaves the reasoning out.
func (e Effort) fit(room Room, th ThinkCaps, longest, most int) Effort {
	t := tiers[tierAt(e.Tier)]
	free, floor := room.Free, answerFloor(room.Ctx)
	if longest > 0 {
		free, floor = min(free, longest), min(floor, answerFloor(longest))
	}
	e.Answer = min(free, max(floor, min(t.most, int(t.answer*float64(free)))))
	low, high := capRange(e.Cap)
	if th.Most > 0 {
		high = min(high, th.Most)
	}
	if most > 0 {
		high = min(high, most)
	}
	e.Think = min(int(t.think*float64(free-e.Answer)), high)
	if e.Think < low || most < 0 {
		e.Think = 0
	}
	tight := e.Think == 0
	if tight && e.Cap == capOpen && !th.Switch { // this model cannot skip it, so ask for as little as possible
		e.Cap = ""
	}
	if tight && e.Cap == "" { // no limit to send, so the level has to say it
		if e.Level = th.level(0); th.Switch {
			e.Level = "none"
		}
	}
	switch {
	case !th.Known && !th.Try:
		e.Control = byUnknown
	case th.Known && !th.Thinks, e.Level == "none", tight && e.Cap != "":
		e.Control = byNothing
	case e.Cap != "":
		e.Control = byCap
	case e.Level != "":
		e.Control = byLevel
	case e.Directive != "":
		e.Control = byPrompt
	default:
		e.Control = byDefault
	}
	if e.Cap == "" || tight { // nobody holds the model to a number
		e.Think, e.Answer = 0, free
	}
	e.Note = e.describe(th, tight && most >= 0, most > 0)
	return e
}

// level picks the reasoning_effort value for a tier, or nothing when the model has no use for one.
func (th ThinkCaps) level(at int) string {
	t := tiers[at]
	if th.Try {
		for _, l := range t.levels {
			if at != 1 && l != "max" && !slices.Contains(th.Refused, l) { // Medium leaves the server's default alone
				return l
			}
		}
		return ""
	}
	for _, l := range t.levels {
		if slices.Contains(th.Levels, l) {
			return l
		}
	}
	named := slices.DeleteFunc(slices.Clone(th.Levels), func(l string) bool { return l == "none" || l == "minimal" })
	switch {
	case at == 0 && th.Thinks && th.Switch && th.Cap == "": // off is as close to Low as this model gets
		return "none"
	case len(named) > 0: // the model has its own scale
		return named[int(math.Round(float64(at)/float64(len(tiers)-1)*float64(len(named)-1)))]
	}
	return ""
}

// describe says in words what fit has settled. tight: there was no room for reasoning. wanted: the user set a limit.
func (e Effort) describe(th ThinkCaps, tight, wanted bool) string {
	var out []string
	say := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	switch {
	case e.Control == byUnknown && e.Think > 0:
		say("If this model reasons, the server ends it after %d tokens at the latest (%s).", e.Think, e.Cap)
	case e.Control == byUnknown:
		say("Whether this model reasons, and how it can be limited, is known once it is loaded.")
	case th.Known && !th.Thinks:
		say("This model does not reason before it answers, so the tier works through instructions and tool steps.")
	case e.Control == byNothing && tight:
		say("Reasoning is off: too little of the context is free.")
	case e.Control == byNothing:
		say("Reasoning is off.")
	case e.Control == byCap:
		say("The server ends the reasoning after %d tokens at the latest (%s). The model stops earlier when it is done.", e.Think, e.Cap)
	case th.Loose:
		say("This server took a limit for the reasoning but did not keep to it, so the model decides how long it thinks.")
	default:
		say("This server has no known limit for the reasoning, so the model decides how long it thinks.")
	}
	switch {
	case e.Control == byPrompt && len(th.Refused) > 0:
		say("It refuses reasoning_effort. Only the instructions of the tier guide it.")
	case e.Control == byPrompt:
		say("Only the instructions of the tier guide it.")
	case e.Level != "" && e.Level != "none":
		say("It is sent reasoning_effort %s.", e.Level)
	}
	if wanted && e.Think == 0 && e.Control != byNothing {
		say("The limit from Settings cannot be sent.")
	}
	if e.Think > 0 {
		say("%d tokens are kept for the answer.", e.Answer)
	}
	say("Up to %d tool steps.", e.Steps)
	return strings.Join(out, " ")
}

// apply adds the tier to a request.
func (e Effort) apply(req map[string]any) {
	if e.Level != "" {
		req["reasoning_effort"] = e.Level
	}
	switch e.Cap {
	case capLlama:
		req[capLlama] = max(1, e.Think) // it ignores 0, and 1 ends the reasoning before its first word
	case capVLLM:
		req[capVLLM] = e.Think
	case capOpen:
		req[capOpen] = map[string]any{"enabled": false}
		if e.Think > 0 {
			setLimit(req, capOpen, e.Think)
			if req["max_tokens"] == nil { // it has to be larger than the limit, and the default may not be
				req["max_tokens"] = e.Think + e.Answer
			}
		}
	case capQwen:
		if req["enable_thinking"] = e.Think > 0; e.Think > 0 {
			req[capQwen] = e.Think
		}
	case capAnthropic:
		if e.Think > 0 {
			req[capAnthropic] = e.Think
			req["max_tokens"] = e.Think + e.Answer // the limit for the reasoning counts towards it
		}
	case capGemini:
		req[capGemini] = e.Think // 0 turns it off
	}
}

// limitIn reads the limit for the reasoning from a request, 0 without one.
func limitIn(req map[string]any, field string) int {
	v := req[field]
	if o, ok := v.(map[string]any); ok {
		v = o["max_tokens"]
	}
	n, _ := v.(int)
	return n
}

func setLimit(req map[string]any, field string, n int) {
	if req[field] = n; field == capOpen {
		req[field] = map[string]any{"max_tokens": n}
	}
}

// sent reads from a request what holds the reasoning in the end. The server may have refused part of the plan.
func (e Effort) sent(req map[string]any) (control string, limit int) {
	level, off := req["reasoning_effort"], e.Cap == "" && e.Level == ""
	for _, k := range []string{e.Cap, "enable_thinking"} {
		off = off || k != "" && req[k] != nil
	}
	limit = limitIn(req, e.Cap)
	switch {
	case e.Control == byNothing && (off || level == "none"):
		return byNothing, 0
	case limit > 0:
		return byCap, limit
	case level != nil:
		return byLevel, 0
	case e.Directive != "":
		return byPrompt, 0
	}
	return byDefault, 0
}

const ultraDirective = `Work through this as a complete task, in phases:
1. Plan: call the todo tool with short, checkable steps.
2. Act: do one step at a time and update the todo list after each one.
3. Verify: run the tests or a quick check, and fix what fails.
4. Report: say what changed, what you checked and what is left.
Do not stop while steps are open unless you are blocked. If you are, say what you need.`

// ultra keeps an Ultracode run going until the plan is worked off, checked and reported.
type ultra struct {
	readOnly              bool // plan mode: plan only
	planned               bool // the todo tool was used in this run
	dirty                 bool // files changed since the last command that succeeded
	askedPlan, askedCheck bool
	askedReport, nudged   bool
	open, stalls          int
}

func todoDone(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "completed", "complete", "finished", "cancelled", "canceled", "skipped", "x":
		return true
	}
	return false
}

func openTodos(todos []Todo) (open []Todo) {
	for _, t := range todos {
		if !todoDone(t.Status) {
			open = append(open, t)
		}
	}
	return
}

// next returns what to tell a model that stopped calling tools, or nothing when the run is finished.
func (u *ultra) next(todos []Todo, reply string) string {
	open := openTodos(todos)
	say := func(s string) string { u.nudged = true; return s }
	if !u.planned && !u.askedPlan && len(open) == 0 {
		u.askedPlan = true
		return say("Write the plan first: call the todo tool with short, checkable steps. Then start on the first one.")
	}
	if u.readOnly {
		return ""
	}
	if len(open) > 0 {
		if u.open == 0 || len(open) < u.open {
			u.stalls = 0
		} else {
			u.stalls++
		}
		u.open = len(open)
		if u.stalls < 2 { // twice without progress means the model is stuck or finished without saying so
			return say(fmt.Sprintf("Continue with the next open step: %q. Update the todo list when it is done.", open[0].Text))
		}
	}
	if u.dirty && !u.askedCheck {
		u.askedCheck = true
		return say("Files changed since the last check. Run the tests or a quick command that shows the change works, and fix what fails.")
	}
	if u.nudged && !u.askedReport && len(strings.TrimSpace(reply)) < 80 {
		u.askedReport = true
		return say("Finish with a short report: what changed, what you checked and what is left.")
	}
	return ""
}

// saw records what a tool call means for the run.
func (u *ultra) saw(tool, result string) {
	failed := strings.HasPrefix(result, "error: ") || strings.Contains(result, "\nerror: ")
	switch tool {
	case "todo":
		u.planned = u.planned || !failed
	case "write", "edit", "multi_edit", "patch", "replace_all", "move", "delete":
		u.dirty = u.dirty || !failed
	case "shell":
		if !failed {
			u.dirty = false
		}
	}
}
