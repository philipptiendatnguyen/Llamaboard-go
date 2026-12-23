// The shared session memory: builds every request from the transcript, so a chat keeps its thread when it
// moves to another model or outgrows the context. Everything here is worked out from the transcript alone:
// the same history always gives the same prompt, and no model is asked to summarize behind the user's back.
package main

import (
	"crypto/sha256"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// How much of the history is shortened before it is sent.
const (
	depthOff   = "off"   // word for word, nothing added
	depthLite  = "lite"  // repeats removed; older turns shortened only when they no longer fit
	depthFull  = "full"  // recent turns word for word, older ones as a structured summary
	depthUltra = "ultra" // the last exchange and a short capsule
)

var depths = []string{depthOff, depthLite, depthFull, depthUltra}

const defaultDepth = depthLite

func depthOr(d string) string {
	if slices.Contains(depths, d) {
		return d
	}
	return defaultDepth
}

// window gives the token limits for a depth: history is cut once it passes high, then down to low. The gap
// keeps the start of the prompt unchanged for several turns, so the server can reuse its cache.
func window(depth string, avail int, cut bool) (high, low, ledger int) {
	share := func(f float64, limit int) int { return min(limit, int(float64(avail)*f)) }
	switch depth {
	case depthOff:
		return avail, share(.75, avail), 0
	case depthFull:
		return share(.6, 6000), share(.3, 3000), share(.25, 1500)
	case depthUltra:
		return share(.3, 2000), share(.1, 700), share(.12, 500)
	}
	high, ledger = avail, share(.2, 2000)
	if cut {
		high -= ledger
	}
	return high, share(.6, avail), ledger
}

// counter estimates tokens from bytes. Its value is bytes per token, learned from what servers count.
type counter float64

const (
	defaultRatio = 3.4
	imageTokens  = 800 // a guess: servers do not say what an image costs before they have read it
)

func (c counter) of(s string) int {
	if s == "" {
		return 0
	}
	if c <= 0 {
		c = defaultRatio
	}
	return int(math.Ceil(float64(len(s)) / float64(c)))
}

func (c counter) msg(m *Msg) int {
	n := 6 + c.of(m.Content)
	for _, a := range m.Attachments {
		if a.Type == "image" || a.Type == "audio" {
			n += imageTokens
		} else {
			n += 8 + c.of(a.Data)
		}
	}
	for _, t := range m.Calls {
		n += 12 + c.of(t.Function.Name) + c.of(t.Function.Arguments)
	}
	return n
}

func (c counter) all(msgs []*Msg) (n int) {
	for _, m := range msgs {
		n += c.msg(m)
	}
	return
}

type assembleIn struct {
	sess   *Session
	path   []*Msg // first message to the newest
	depth  string
	system string
	model  string   // the model that will answer
	notes  []string // pinned project notes
	budget int      // tokens to plan with, reply room and tool schemas already taken off
	hard   int      // tokens the prompt must stay under
	count  counter
	lacks  senses
}

// senses names the kinds of attachment a model cannot take, and as server/model whose own reasoning it may see again.
type senses struct {
	sight, hearing bool
	calls          bool // earlier tool calls have to be told in words
	replay         string
}

// assembled is a finished request with an account of what was left out.
type assembled struct {
	Msgs       []map[string]any
	Ledger     string // the block added to the system message, exactly as sent
	Handoff    string // the note before the newest message when the model changed
	Raw, Sent  int    // estimated tokens: everything word for word, and what is sent
	Turns      int
	Kept       int // turns sent word for word
	Shortened  bool
	full, sent string // text behind Raw and Sent, for an exact count
	limit      int    // tokens the whole request may come to before a reply has no room
}

// assemble builds the request: instructions, shared memory, recent turns and a note where the model changed.
func assemble(in assembleIn) (assembled, error) {
	var out assembled
	summary, view, gone := "", in.path, []*Msg(nil)
	for i := len(view) - 1; i >= 0; i-- {
		if view[i].Role == "summary" { // written on request by /compact
			summary, gone, view = view[i].Content, view[:i:i], view[i+1:]
			break
		}
	}
	if in.depth != depthOff {
		var repeats bool
		view, repeats = tidy(view)
		out.Shortened = repeats
	}
	pins := pinned(in.sess, in.notes, summary, in.depth)
	base := in.count.of(in.system) + in.count.of(pins) + 32
	avail := in.budget - base
	if avail < 128 {
		avail = max(128, in.hard-base)
	}

	turns := split(view)
	sizes := make([]int, len(turns))
	start, sum := 0, 0
	for i, t := range turns {
		sizes[i] = in.count.all(t)
		sum += sizes[i]
		if high, low, _ := window(in.depth, avail, start > 0); sum > high {
			for start < i && sum > low {
				sum -= sizes[start]
				start++
			}
		}
	}
	_, _, ledgerMax := window(in.depth, avail, true)
	gone = append(gone, slices.Concat(turns[:start]...)...)
	keep := slices.Concat(turns[start:]...)
	if room := avail - ledgerMax; start == len(turns)-1 && sum > room {
		var moved []*Msg
		keep, moved = trimTurn(keep, room, in.count)
		gone = append(gone, moved...)
		out.Shortened = true
	}
	out.Shortened = out.Shortened || len(gone) > 0
	for _, m := range gone {
		if m.Role == "user" && !m.Auto {
			out.Turns++
		}
	}
	for _, m := range keep {
		if m.Role == "user" && !m.Auto {
			out.Turns++
			out.Kept++
		}
	}
	if len(keep) > 0 && keep[0].Role != "user" { // the window starts inside a turn: repeat what was asked
		ask := &Msg{Role: "user", Content: "Continue."}
		for _, m := range gone {
			if m.Role == "user" && !m.Auto {
				ask = m
			}
		}
		keep = append([]*Msg{ask}, keep...)
	}

	if in.depth != depthOff {
		out.Ledger = ledger(pins, gone, in.path, ledgerMax, in.count)
		keep, out.Handoff = handoffs(keep, in)
	} else if pins != "" {
		out.Ledger = "<session_memory>\n" + pins + "</session_memory>"
	}
	system := strings.TrimSpace(in.system + "\n\n" + out.Ledger)
	out.Msgs = wire(keep, in.lacks)
	if system != "" {
		out.Msgs = append([]map[string]any{{"role": "system", "content": system}}, out.Msgs...)
	}
	out.Raw, out.Sent = in.count.of(in.system)+in.count.all(in.path), in.count.of(system)+in.count.all(keep)
	out.full, out.sent = in.system+"\n"+flat(wire(in.path, in.lacks)), flat(out.Msgs)
	if out.Sent > in.hard {
		return out, fmt.Errorf("this request needs about %d tokens and %s has room for %d: shorten the message or its attachments, or pick a model with a larger context",
			out.Sent, shortModel(in.model), in.hard)
	}
	return out, nil
}

// flat joins the text of a request for counting.
func flat(msgs []map[string]any) string {
	var b strings.Builder
	for _, m := range msgs {
		switch c := m["content"].(type) {
		case string:
			b.WriteString(c)
		case []map[string]any:
			for _, p := range c {
				if t, ok := p["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		if calls, ok := m["tool_calls"].([]ToolCall); ok {
			for _, t := range calls {
				b.WriteString(t.Function.Name + t.Function.Arguments)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// split groups a path into turns: a user message and everything written in answer to it.
func split(msgs []*Msg) (out [][]*Msg) {
	for _, m := range msgs {
		if len(out) == 0 || m.Role == "user" && !m.Auto {
			out = append(out, nil)
		}
		out[len(out)-1] = append(out[len(out)-1], m)
	}
	return
}

// tidy replaces tool output and attached text that repeats an earlier copy. The first copy stays where it is.
func tidy(msgs []*Msg) (out []*Msg, repeats bool) {
	seen := map[[32]byte]string{}
	repeat := func(text, name string) (string, bool) {
		if len(text) < 300 {
			return "", false
		}
		k := sha256.Sum256([]byte(text))
		first, ok := seen[k]
		if !ok {
			seen[k] = name
		}
		return first, ok
	}
	out = slices.Clone(msgs)
	for i, m := range msgs {
		c := *m
		changed := false
		if m.Role == "tool" {
			if first, ok := repeat(m.Content, m.Name); ok {
				c.Content, changed = "[same output as the earlier "+first+" call]", true
			}
		}
		for j, a := range m.Attachments {
			if a.Type == "image" || a.Type == "audio" {
				continue
			}
			if first, ok := repeat(a.Data, a.Name); ok {
				if !changed {
					c.Attachments, changed = slices.Clone(m.Attachments), true
				}
				c.Attachments[j].Data = "[same content as " + first + " above]"
			}
		}
		if changed {
			out[i], repeats = &c, true
		}
	}
	return out, repeats
}

// trimTurn makes one long turn fit: its oldest steps move to the ledger, then the longest tool output is cut. Like
// turns, steps go several at once, so that the server can reuse its cache for the steps that follow.
func trimTurn(turn []*Msg, room int, c counter) (keep, moved []*Msg) {
	after := func(i int) int { // the end of the step that starts at i
		for i++; i < len(turn) && turn[i].Role == "tool"; i++ {
		}
		return i
	}
	head := 0
	if turn[0].Role == "user" {
		head = 1
	}
	start, sum := head, c.all(turn[:head])
	for i := head; i < len(turn); i = after(i) {
		if sum += c.all(turn[i:after(i)]); sum > room {
			for start < i && sum > room*3/5 { // the newest step always stays
				sum -= c.all(turn[start:after(start)])
				start = after(start)
			}
		}
	}
	keep, moved = slices.Concat(turn[:head], turn[start:]), turn[head:start]
	for sum > room {
		at := -1
		for i, m := range keep {
			if m.Role == "tool" && len(m.Content) > 800 && (at < 0 || len(m.Content) > len(keep[at].Content)) {
				at = i
			}
		}
		if at < 0 {
			break
		}
		m := *keep[at]
		m.Content = clip(m.Content, len(m.Content)/2)
		sum -= c.msg(keep[at]) - c.msg(&m)
		keep[at] = &m
	}
	return
}

// pinned is the part of the memory the user wrote or asked for. It is never shortened.
func pinned(s *Session, notes []string, summary, depth string) string {
	var b strings.Builder
	if depth != depthOff {
		if s != nil && len(s.Facts) > 0 {
			b.WriteString("Pinned by the user:\n")
			for _, f := range s.Facts {
				fmt.Fprintf(&b, "- %s: %s\n", f.Kind, f.Text)
			}
		}
		if len(notes) > 0 {
			b.WriteString("Project notes:\n- " + strings.Join(notes, "\n- ") + "\n")
		}
	}
	if summary != "" {
		b.WriteString("Summary of the conversation before this point:\n" + strings.TrimSpace(summary) + "\n")
	}
	return b.String()
}

// ledger describes everything that is not sent word for word.
func ledger(pins string, gone, all []*Msg, limit int, c counter) string {
	gone = slices.DeleteFunc(slices.Clone(gone), func(m *Msg) bool { return m.Role == "summary" })
	if pins == "" && len(gone) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<session_memory>\nShared memory of this session, the same for every model that answers in it.\n" + pins)
	if len(gone) > 0 && limit > 0 {
		turns := split(gone)
		if c <= 0 {
			c = defaultRatio
		}
		left := int(float64(limit) * float64(c) * .8) // bytes, with a fifth kept for the lists below
		spare := left / 4                             // for the first words of turns that get no lines of their own
		lines := make([]string, len(turns))
		from := len(turns)
		for i := len(turns) - 1; i >= 0; i-- { // the newest get the most room
			text := digest(turns[i], i == 0 || i >= len(turns)-6 && left > limit)
			if len(text) > left-spare {
				break
			}
			left -= len(text)
			lines[i], from = text, i
		}
		fmt.Fprintf(&b, "Earlier turns, shortened (%d):\n", len(turns))
		if from > 0 {
			fmt.Fprintf(&b, "- %d older turns began with: %s\n", from, topics(turns[:from], left))
		}
		b.WriteString(strings.Join(lines[from:], ""))
		list := func(title string, items []string, most int) {
			if n := len(items); n > most {
				items = items[n-most:]
			}
			if len(items) > 0 {
				b.WriteString(title + ":\n- " + strings.Join(items, "\n- ") + "\n")
			}
		}
		few := 4 + limit/200
		list("Rules the user gave earlier", rules(gone), few)
		list("Files changed earlier", changed(gone), 2*few)
		list("Still failing", failing(all, gone), few/2)
	}
	b.WriteString("</session_memory>")
	return b.String()
}

var (
	fence    = regexp.MustCompile("(?s)```([\\w+#.-]*)[^\\n]*\\n(.*?)(?:```|$)")
	ruleWord = regexp.MustCompile(`(?i)\b(must|mustn't|never|always|do not|don't|avoid|make sure|required|only use|muss|müssen|darf nicht|dürfen nicht|nie|niemals|immer|auf keinen fall)\b`)
	sentence = regexp.MustCompile(`[^.!?\n]+[.!?]*`)
)

// gist shortens prose to its start and end, with code blocks reduced to a label.
func gist(text string, n int) string {
	text = fence.ReplaceAllStringFunc(text, func(f string) string {
		p := fence.FindStringSubmatch(f)
		return fmt.Sprintf(" [%s code, %d lines] ", strings.TrimSpace(p[1]), strings.Count(p[2], "\n"))
	})
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= n {
		return text
	}
	a, b := n*2/3, len(text)-n/3
	if i := strings.LastIndexByte(text[:a], ' '); i > a/2 {
		a = i
	}
	if i := strings.IndexByte(text[b:], ' '); i >= 0 && i < n/6 {
		b += i + 1
	}
	for a > 0 && !utf8.RuneStart(text[a]) {
		a--
	}
	for b < len(text) && !utf8.RuneStart(text[b]) {
		b++
	}
	return text[:a] + " … " + text[b:]
}

// digest describes one turn: what was asked, what the last reply came to, and what the tools did.
func digest(turn []*Msg, long bool) string {
	ask, answer, most := 120, 120, 3
	if long {
		ask, answer, most = 360, 420, 12
	}
	var b strings.Builder
	var last *Msg
	var tools []string
	calls := map[string]ToolCall{}
	for _, m := range turn {
		switch m.Role {
		case "user":
			if m.Auto {
				continue
			}
			b.WriteString("- User: " + gist(m.Content, ask))
			for _, a := range m.Attachments {
				b.WriteString(" [attached " + a.Name + "]")
			}
			b.WriteByte('\n')
		case "assistant":
			for _, c := range m.Calls {
				calls[c.ID] = c
			}
			if _, text := cutThink(m.Content); strings.TrimSpace(text) != "" {
				last = m
			}
		case "tool":
			tools = append(tools, did(m, calls[m.CallID]))
		}
	}
	if n := len(tools); n > most {
		tools = append([]string{fmt.Sprintf("%d earlier calls", n-most)}, tools[n-most:]...)
	}
	if len(tools) > 0 {
		b.WriteString("  Tools: " + strings.Join(tools, "; ") + "\n")
	}
	if last != nil {
		_, text := cutThink(last.Content)
		fmt.Fprintf(&b, "  %s: %s\n", shortModel(last.Model), gist(text, answer))
	}
	return b.String()
}

// topics names turns by their first words. The first message says what the chat is about and gets the most room.
func topics(turns [][]*Msg, room int) string {
	var out []string
	for i, t := range turns {
		if t[0].Role != "user" {
			continue
		}
		size := 40
		if i == 0 {
			size = 240
		}
		out = append(out, gist(t[0].Content, size))
	}
	most := max(1, (room-200)/48)
	if n := len(out); n > most {
		head := (most + 1) / 2
		out = append(slices.Clone(out[:head]), out[n-(most-head):]...)
	}
	return strings.Join(out, " | ")
}

// did names a tool call and its outcome in a few words.
func did(m *Msg, c ToolCall) string {
	a := argsOf(c)
	what := a.Path + a.Command + a.Args + a.Op + a.Pattern + a.URL + a.Query
	s := strings.TrimSpace(m.Name + " " + gist(what, 70))
	switch {
	case failed(m.Content):
		_, why, _ := strings.Cut(m.Content, "error: ")
		return s + " failed: " + gist(why, 90)
	case m.Diff != "":
		add, del := diffSize(m.Diff)
		return fmt.Sprintf("%s (+%d −%d)", s, add, del)
	case m.Name == "shell" || m.Name == "git":
		if l := lastLine(m.Content); l != "" {
			return s + " → " + gist(l, 90)
		}
	}
	return s
}

func failed(result string) bool {
	return strings.HasPrefix(result, "error: ") || strings.Contains(result, "\nerror: ")
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(s[strings.LastIndexByte(s, '\n')+1:])
}

func diffSize(d string) (add, del int) {
	for _, l := range strings.Split(d, "\n") {
		switch {
		case strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++"):
			add++
		case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---"):
			del++
		}
	}
	return
}

// rules collects sentences in which the user set a limit, newest last.
func rules(msgs []*Msg) (out []string) {
	for _, m := range msgs {
		if m.Role != "user" || m.Auto {
			continue
		}
		for _, s := range sentence.FindAllString(fence.ReplaceAllString(m.Content, "\n"), -1) {
			s = strings.Trim(strings.TrimSpace(s), "-*• ")
			if len(s) < 8 || len(s) > 220 || !ruleWord.MatchString(s) || slices.Contains(out, s) {
				continue
			}
			out = append(out, s)
		}
	}
	return
}

// changed lists edited files with their added and removed lines.
func changed(msgs []*Msg) (out []string) {
	type size struct{ add, del int }
	sum := map[string]size{}
	var order []string
	for _, m := range msgs {
		if m.Diff == "" {
			continue
		}
		for _, part := range strings.Split("\n"+m.Diff, "\n--- ")[1:] {
			name := diffPath(part)
			if _, ok := sum[name]; !ok {
				order = append(order, name)
			}
			_, part, _ = strings.Cut(part, "\n+++ ")
			add, del := diffSize(part)
			sum[name] = size{sum[name].add + add, sum[name].del + del}
		}
	}
	for _, name := range order {
		out = append(out, fmt.Sprintf("%s (+%d −%d)", name, sum[name].add, sum[name].del))
	}
	return
}

func diffPath(d string) string {
	for _, l := range strings.Split(d, "\n") {
		if p, ok := strings.CutPrefix(l, "+++ "); ok {
			return strings.TrimPrefix(strings.TrimSpace(p), "b/")
		}
	}
	return "file"
}

// failing lists calls whose last attempt in all went wrong. With only set, it skips those still sent word for word.
func failing(all, only []*Msg) (out []string) {
	calls, bad := map[string]ToolCall{}, map[string]*Msg{}
	var order []string
	for _, m := range all {
		for _, c := range m.Calls {
			calls[c.ID] = c
		}
		if m.Role != "tool" {
			continue
		}
		a := argsOf(calls[m.CallID])
		key := m.Name + " " + a.Path + a.Command + a.Args + a.Op
		if strings.HasPrefix(m.Name, "mcp__") {
			key = m.Name
		}
		if failed(m.Content) {
			if bad[key] == nil {
				order = append(order, key)
			}
			bad[key] = m
		} else {
			delete(bad, key)
		}
	}
	for _, key := range order {
		m := bad[key]
		if m == nil || only != nil && !slices.ContainsFunc(only, func(x *Msg) bool { return x.ID == m.ID }) {
			continue
		}
		if s := did(m, calls[m.CallID]); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return
}

// planAt is the todo list as the newest todo call in msgs left it.
func planAt(msgs []*Msg) []Todo {
	for i := len(msgs) - 1; i >= 0; i-- {
		for j := len(msgs[i].Calls) - 1; j >= 0; j-- {
			if c := msgs[i].Calls[j]; c.Function.Name == "todo" {
				return argsOf(c).Todos
			}
		}
	}
	return nil
}

// openState names what is unfinished, in one line.
func openState(before []*Msg) string {
	var parts []string
	plan := planAt(before)
	if open := openTodos(plan); len(open) > 0 {
		names := []string{}
		for _, t := range open[:min(4, len(open))] {
			names = append(names, gist(t.Text, 80))
		}
		parts = append(parts, fmt.Sprintf("%d of %d plan steps are open: %s.", len(open), len(plan), strings.Join(names, "; ")))
	}
	if bad := failing(before, nil); len(bad) > 0 {
		parts = append(parts, "Still failing: "+strings.Join(bad[max(0, len(bad)-3):], "; ")+".")
	}
	if files := changed(before); len(files) > 0 {
		parts = append(parts, "Files changed so far: "+strings.Join(files[max(0, len(files)-8):], ", ")+".")
	}
	return strings.Join(parts, " ")
}

// handoffs puts a note before every message at which another model took over. The notes depend only on what
// came before them, so earlier parts of the prompt never change.
func handoffs(keep []*Msg, in assembleIn) ([]*Msg, string) {
	keep = slices.Clone(keep)
	newest := ""
	last := -1
	for i, m := range keep {
		if m.Role == "user" && !m.Auto {
			last = i
		}
	}
	for i, m := range keep {
		if m.Role != "user" || m.Auto {
			continue
		}
		at := slices.IndexFunc(in.path, func(x *Msg) bool { return x.ID == m.ID })
		if at < 0 {
			continue
		}
		before := in.path[:at]
		from, to := writer(before, true), in.model
		if i != last {
			to = writer(in.path[at:], false)
		}
		note := ""
		if from != "" && to != "" && from != to {
			note = fmt.Sprintf("The replies above were written by %s. From here on %s answers in the same session. Build on that work, keep its decisions, and correct it only where it is wrong.",
				shortModel(from), shortModel(to))
			if s := openState(before); s != "" {
				note += " " + s
			}
		} else if i == last && len(openTodos(planAt(before))) > 0 && planAt(keep[:i]) == nil {
			note = openState(before) // the plan itself is no longer in the window
		}
		if note == "" {
			continue
		}
		note = "[Session note: " + note + "]"
		c := *m
		c.Content = note + "\n\n" + m.Content
		keep[i] = &c
		if i == last {
			newest = note
		}
	}
	return keep, newest
}

// writer names the model behind the nearest reply: the last one before a point, or the first one after it.
func writer(msgs []*Msg, back bool) string {
	for i := range msgs {
		m := msgs[i]
		if back {
			m = msgs[len(msgs)-1-i]
		}
		if m.Role == "assistant" && m.Model != "" {
			return m.Model
		}
	}
	return ""
}

// shortModel drops folders and the file ending from a model id.
func shortModel(id string) string {
	id = strings.TrimSuffix(path.Base(strings.ReplaceAll(id, `\`, "/")), ".gguf")
	if id == "" || id == "." || id == "/" {
		return "the model"
	}
	return id
}
