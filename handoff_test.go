package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// talk builds a chat of n exchanges, all answered by one model.
func talk(n int, model string, size int) *Session {
	s := &Session{Meta: Meta{ID: "s", Root: "/p"}}
	parent := ""
	add := func(m *Msg) {
		m.ID, m.Parent = fmt.Sprintf("m%03d", len(s.Msgs)), parent
		s.Msgs, s.Head, parent = append(s.Msgs, m), m.ID, m.ID
	}
	for i := range n {
		add(&Msg{Role: "user", Content: fmt.Sprintf("Question %d about parsers. ", i) + strings.Repeat("some detail here. ", size)})
		add(&Msg{Role: "assistant", Model: model, Content: fmt.Sprintf("Answer %d: use a lexer. ", i) + strings.Repeat("because it is simple. ", size)})
	}
	return s
}

func build(s *Session, depth, model string, budget int) (assembled, error) {
	path := append(s.path(s.Head), &Msg{ID: "next", Parent: s.Head, Role: "user", Content: "And now?"})
	return assemble(assembleIn{sess: s, path: path, depth: depth, system: "Be brief.", model: model, budget: budget, hard: budget})
}

func TestDepthsKeepWhatTheyPromise(t *testing.T) {
	long := talk(40, "/models/Alpha.gguf", 12)
	long.Msgs[0].Content = "You must never use regular expressions. " + long.Msgs[0].Content
	long.Facts = []Fact{{Kind: "decision", Text: "The parser is written in Go."}}
	sent := map[string]int{}
	for _, d := range depths {
		a, err := build(long, d, "/models/Alpha.gguf", 8000)
		must(t, err)
		b, err := build(long, d, "/models/Alpha.gguf", 8000)
		must(t, err)
		if fmt.Sprint(a.Msgs) != fmt.Sprint(b.Msgs) {
			t.Error(d, "is not deterministic")
		}
		sent[d] = a.Sent
		all := flat(a.Msgs)
		if a.Sent > 8000 || !strings.HasSuffix(all, "And now?\n") || !strings.Contains(all, "Answer 39") {
			t.Errorf("%s: %d tokens, newest turn kept %v", d, a.Sent, strings.Contains(all, "Answer 39"))
		}
		if a.Turns != 41 || a.Kept < 1 || a.Kept > a.Turns {
			t.Errorf("%s: %d turns, %d kept", d, a.Turns, a.Kept)
		}
		if got := strings.Contains(a.Ledger, "The parser is written in Go."); got != (d != depthOff) {
			t.Errorf("%s: pinned decision present = %v", d, got)
		}
		if d == depthFull || d == depthUltra {
			if !a.Shortened || !strings.Contains(a.Ledger, "Earlier turns, shortened") || !strings.Contains(a.Ledger, "never use regular expressions") {
				t.Errorf("%s: ledger misses the older turns or the rule:\n%s", d, a.Ledger)
			}
		}
	}
	if !(sent[depthOff] > sent[depthFull] && sent[depthLite] > sent[depthFull] && sent[depthFull] > sent[depthUltra]) {
		t.Error("deeper memory must send less", sent)
	}
	// However little room there is, a model that joins late learns what the chat is about.
	long.Msgs[0].Content = "The project is called Kestrel. " + long.Msgs[0].Content
	for _, d := range depths[1:] {
		a, err := build(long, d, "m", 3000)
		must(t, err)
		if !strings.Contains(a.Ledger, "called Kestrel") || a.Sent > 3000 {
			t.Errorf("%s: %d tokens, first message lost:\n%s", d, a.Sent, a.Ledger)
		}
	}
	// A chat that fits is sent word for word by off and lite.
	short := talk(3, "m", 1)
	for _, d := range []string{depthOff, depthLite} {
		a, err := build(short, d, "m", 8000)
		must(t, err)
		if a.Shortened || a.Ledger != "" || len(a.Msgs) != 8 || a.Kept != 4 {
			t.Errorf("%s changed a short chat: %+v", d, a)
		}
	}
}

func TestPromptPrefixStaysTheSameBetweenTurns(t *testing.T) {
	for _, d := range []string{depthLite, depthFull, depthUltra} {
		moved := 0
		var before []map[string]any
		for n := 10; n < 40; n++ {
			a, err := build(talk(n, "m", 12), d, "m", 6000)
			must(t, err)
			if before != nil && (len(a.Msgs) < len(before)-1 || fmt.Sprint(a.Msgs[:len(before)-1]) != fmt.Sprint(before[:len(before)-1])) {
				moved++
			}
			before = a.Msgs
		}
		if moved > 12 { // most turns must only add to the prompt, or the server's cache is worth nothing
			t.Errorf("%s rewrote the prompt %d times in 30 turns", d, moved)
		}
	}
}

func TestHandoffNamesTheOtherModel(t *testing.T) {
	s := talk(2, "org/Alpha-7B.gguf", 1)
	call := ToolCall{ID: "c1"}
	call.Function.Name = "todo"
	call.Function.Arguments = `{"todos":[{"text":"Write the lexer","status":"done"},{"text":"Write the parser","status":"pending"}]}`
	run := ToolCall{ID: "c2"}
	run.Function.Name, run.Function.Arguments = "shell", `{"command":"go test"}`
	s.Msgs[3].Calls = []ToolCall{call, run}
	s.Msgs = append(s.Msgs, &Msg{ID: "t1", Parent: s.Head, Role: "tool", CallID: "c1", Name: "todo", Content: "ok"},
		&Msg{ID: "t2", Parent: "t1", Role: "tool", CallID: "c2", Name: "shell", Content: "FAIL\nerror: exit status 1"})
	s.Head = "t2"

	a, err := build(s, depthLite, "org/Beta-3B.gguf", 8000)
	must(t, err)
	for _, want := range []string{"written by Alpha-7B", "on Beta-3B answers", "1 of 2 plan steps are open: Write the parser", "Still failing: shell go test failed"} {
		if !strings.Contains(a.Handoff, want) {
			t.Errorf("handoff misses %q: %s", want, a.Handoff)
		}
	}
	all := flat(a.Msgs)
	if !strings.Contains(all, "Answer 0") || !strings.Contains(all, "Answer 1") {
		t.Error("the other model's replies are gone")
	}
	if same, _ := build(s, depthLite, "org/Alpha-7B.gguf", 8000); same.Handoff != "" {
		t.Error("a note without a model change:", same.Handoff)
	}
	if off, _ := build(s, depthOff, "org/Beta-3B.gguf", 8000); off.Handoff != "" || strings.Contains(flat(off.Msgs), "Session note") {
		t.Error("off must add nothing")
	}

	// The notes of earlier changes stay where they were, so the prompt before them does not change.
	more := talk(2, "org/Alpha-7B.gguf", 1)
	more.Msgs = append(more.Msgs, &Msg{ID: "u9", Parent: more.Head, Role: "user", Content: "Go on."},
		&Msg{ID: "a9", Parent: "u9", Role: "assistant", Model: "org/Beta-3B.gguf", Content: "Beta here."})
	more.Head = "a9"
	third, err := build(more, depthLite, "org/Gamma-1B.gguf", 8000)
	must(t, err)
	if n := strings.Count(flat(third.Msgs), "[Session note:"); n != 2 || !strings.Contains(third.Handoff, "Gamma-1B") {
		t.Errorf("%d notes, newest %q", n, third.Handoff)
	}
}

func TestLongTurnIsCutToFit(t *testing.T) {
	s := &Session{Meta: Meta{ID: "s"}}
	s.Msgs = []*Msg{{ID: "u", Role: "user", Content: "Fix the build."}}
	parent := "u"
	for i := range 12 {
		c := ToolCall{ID: fmt.Sprint("c", i)}
		c.Function.Name, c.Function.Arguments = "read", fmt.Sprintf(`{"path":"f%d.go"}`, i)
		a := &Msg{ID: fmt.Sprint("a", i), Parent: parent, Role: "assistant", Model: "m", Calls: []ToolCall{c}}
		r := &Msg{ID: fmt.Sprint("r", i), Parent: a.ID, Role: "tool", Name: "read", CallID: c.ID, Content: strings.Repeat(fmt.Sprintf("line of file %d\n", i), 300)}
		s.Msgs, parent = append(s.Msgs, a, r), r.ID
	}
	in := assembleIn{sess: s, path: s.path(parent), depth: depthLite, system: "x", model: "m", budget: 3000, hard: 3800}
	a, err := assemble(in)
	must(t, err)
	if a.Sent > 3000 || a.Msgs[1]["content"] != "Fix the build." || !strings.Contains(a.Ledger, "f3.go") {
		t.Fatal(a.Sent, a.Msgs[1], a.Ledger)
	}
	if last := a.Msgs[len(a.Msgs)-1]; last["role"] != "tool" || !strings.Contains(last["content"].(string), "file 11") {
		t.Fatal("the newest step must stay", last)
	}
	for i, m := range a.Msgs { // servers refuse a tool result without its call
		if m["role"] == "tool" && a.Msgs[i-1]["role"] != "assistant" && a.Msgs[i-1]["role"] != "tool" {
			t.Fatal("orphaned tool result at", i)
		}
	}
	in.path = []*Msg{{ID: "u", Role: "user", Content: strings.Repeat("too long ", 4000)}}
	if _, err := assemble(in); err == nil || !strings.Contains(err.Error(), "larger context") {
		t.Fatal("an oversized message must be refused with advice, got", err)
	}
}

func TestRepeatsAreSentOnce(t *testing.T) {
	big := strings.Repeat("same file\n", 60)
	msgs := []*Msg{{ID: "1", Role: "tool", Name: "read", Content: big}, {ID: "2", Role: "user", Attachments: []Attachment{{Type: "text", Name: "a.txt", Data: big}}},
		{ID: "3", Role: "tool", Name: "read", Content: big}}
	out, repeats := tidy(msgs)
	if !repeats || out[0].Content != big || out[1].Attachments[0].Data == big || out[2].Content == big || msgs[2].Content != big {
		t.Fatal("wrong copy replaced, or the transcript was changed")
	}
}

func TestSummaryStartsTheWindow(t *testing.T) {
	s := talk(5, "m", 1)
	s.Msgs = append(s.Msgs, &Msg{ID: "sum", Parent: s.Head, Role: "summary", Content: "They chose a lexer."})
	s.Head = "sum"
	for _, d := range depths {
		a, err := build(s, d, "m", 8000)
		must(t, err)
		if !strings.Contains(a.Ledger, "They chose a lexer.") || slices.ContainsFunc(a.Msgs, func(m map[string]any) bool { return m["content"] == s.Msgs[1].Content }) {
			t.Errorf("%s: summary missing or old turns sent again: %s", d, a.Ledger)
		}
	}
}

func TestLongTurnIsCutInPieces(t *testing.T) {
	const room = 1000
	turn, cuts, first := []*Msg{{Role: "user", Content: "fix it"}}, 0, ""
	for i := range 60 {
		turn = append(turn, &Msg{ID: fmt.Sprint(i), Role: "assistant", Content: "step"}, &Msg{Role: "tool", Content: strings.Repeat("x", 300)})
		keep, moved := trimTurn(turn, room, 0)
		if keep[0] != turn[0] || keep[len(keep)-1] != turn[len(turn)-1] || len(keep)+len(moved) != len(turn) || keep[1].Role != "assistant" {
			t.Fatal(i, len(keep), len(moved))
		}
		if n := counter(0).all(keep); n > room {
			t.Fatal(i, n)
		}
		if keep[1].ID != first {
			cuts, first = cuts+1, keep[1].ID
		}
	}
	if cuts > 20 { // cutting one step at a time would make it 50
		t.Error("the start of the prompt changed", cuts, "times in 60 steps")
	}
	big := &Msg{Role: "tool", Content: strings.Repeat("y", 40000)}
	if keep, _ := trimTurn(append(turn, &Msg{Role: "assistant"}, big), room, 0); counter(0).all(keep) > room || len(big.Content) != 40000 {
		t.Error("a long output is cut in the request only")
	}
}
