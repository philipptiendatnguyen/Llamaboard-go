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
	Budget  bool     `json:"budget"`            // takes a token limit for reasoning
	Try     bool     `json:"try"`               // nothing is known, so send the value and see
}

// Effort is a tier worked out for one model.
type Effort struct {
	Tier      string  `json:"tier"`
	Level     string  `json:"level,omitempty"`      // sent as reasoning_effort
	Budget    int     `json:"budget,omitempty"`     // sent as thinking_budget_tokens
	MaxTokens int     `json:"max_tokens,omitempty"` // only Low cuts the reply itself
	Reserve   int     `json:"reserve"`              // context kept free for reasoning and reply
	Steps     int     `json:"steps"`                // tool steps before a run stops
	Times     float64 `json:"times"`                // Reserve compared with Medium
	Directive string  `json:"directive,omitempty"`
	Note      string  `json:"note"`
}

const defaultEffort = "medium"

type tier struct {
	name       string
	levels     []string // reasoning_effort values, best match first
	cap, steps int
	share      float64 // of the context
	directive  string
}

var tiers = []tier{
	{"low", []string{"low", "minimal"}, 1024, 10, .25, "Answer directly and briefly, without background nobody asked for."},
	{"medium", []string{"medium"}, 8192, 25, .25, ""},
	{"high", []string{"high"}, 16384, 40, .375, "Think the problem through step by step before you answer."},
	{"extra", []string{"xhigh", "high"}, 32768, 60, .5, "Think the problem through step by step, then check your answer for mistakes before you finish it."},
	{"max", []string{"max", "xhigh", "high"}, 65536, 100, .625, "Work the problem through thoroughly: compare approaches, verify every step, and say what you could not confirm."},
}

func validEffort(name string) bool {
	return slices.ContainsFunc(tiers, func(t tier) bool { return t.name == name })
}

// planEffort works a tier out for a model. An unknown name means Medium.
func planEffort(name string, info ServerInfo) Effort {
	at := slices.IndexFunc(tiers, func(t tier) bool { return t.name == name })
	if at < 0 {
		at = 1
	}
	t, th := tiers[at], info.Think
	room := func(t tier) int { return min(t.cap, int(float64(info.budget())*t.share)) }
	e := Effort{Tier: t.name, Reserve: room(t), Steps: t.steps, Directive: t.directive}
	e.Times = math.Round(10*float64(e.Reserve)/float64(max(1, room(tiers[1])))) / 10
	if t.name == "low" {
		e.MaxTokens = e.Reserve
	}
	e.Level = th.level(at)
	if th.Budget && e.Level != "none" {
		e.Budget = max(256, e.Reserve*3/4)
	}
	e.Note = e.describe(th)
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
	case at == 0 && th.Thinks && th.Switch:
		return "none"
	case len(named) > 0: // the model has its own scale
		return named[int(math.Round(float64(at)/float64(len(tiers)-1)*float64(len(named)-1)))]
	}
	return ""
}

func (e Effort) describe(th ThinkCaps) string {
	var how []string
	switch {
	case e.Level == "none":
		how = append(how, "turns the model's reasoning off")
	case e.Level != "":
		how = append(how, "sends reasoning_effort "+e.Level)
	}
	if e.Budget > 0 {
		how = append(how, fmt.Sprintf("limits reasoning to %d tokens", e.Budget))
	}
	how = append(how, fmt.Sprintf("keeps %d tokens free for the answer", e.Reserve), fmt.Sprintf("allows %d tool steps", e.Steps))
	note := strings.Join(how, ", ")
	note = strings.ToUpper(note[:1]) + note[1:] + "."
	switch {
	case th.Try && len(th.Refused) > 0 && e.Level == "" && e.Tier != defaultEffort:
		note += " This server refuses reasoning_effort, so the tier works through instructions and limits."
	case th.Try && e.Level != "":
		note += " If the server refuses that value, the tier falls back to instructions and limits."
	case !th.Known && !th.Try:
		note += " Whether the model can reason is known once it is loaded."
	case th.Known && !th.Thinks:
		note += " This model has no reasoning control, so the tier works through instructions and limits."
	}
	return note
}

// apply adds the tier to a request. Limits the user typed in win.
func (e Effort) apply(req map[string]any, kind string) {
	if e.Level != "" {
		req["reasoning_effort"] = e.Level
	}
	if e.Budget > 0 && kind == kindLlama {
		req["thinking_budget_tokens"] = e.Budget
	}
	if _, set := req["max_tokens"]; !set && e.MaxTokens > 0 {
		req["max_tokens"] = e.MaxTokens
	}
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
	case "write", "edit", "multi_edit":
		u.dirty = u.dirty || !failed
	case "shell":
		if !failed {
			u.dirty = false
		}
	}
}
