package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// crew is a model whose lead and helpers follow a script each. A script gets the number of the step and the last message.
func crew(t *testing.T, lead, helper func(s *stream, step int, last string)) (*fake, *Server) {
	f := newFake(t, "single", "m")
	f.nctx = 32768
	f.reply = func(s *stream, req map[string]any) {
		msgs := texts(req)
		step := 0
		for i := len(msgs) - 1; i > 0 && !strings.HasPrefix(msgs[i], "user: "); i-- {
			if strings.HasPrefix(msgs[i], "assistant: ") {
				step++
			}
		}
		if last := msgs[len(msgs)-1]; strings.Contains(msgs[0], "You work for another agent") {
			helper(s, step, last)
		} else {
			lead(s, step, last)
		}
	}
	return f, testServer(t, f.URL)
}

func project(t *testing.T, s *Server, list map[string]string) *Session {
	t.Helper()
	sess := files(t, s, list)
	for _, a := range [][]string{{"init", "-q", "-b", "main"}, {"config", "core.autocrlf", "false"}, {"config", "user.email", "t@example.test"}, {"config", "user.name", "T"}, {"add", "-A"}, {"commit", "-qm", "one"}} {
		_, err := git(sess.Root, "", a...)
		must(t, err)
	}
	return sess
}

func disk(sess *Session, name string) string {
	b, err := os.ReadFile(filepath.Join(sess.Root, name))
	if err != nil {
		return "none"
	}
	return string(b)
}

func offeredTo(req map[string]any) (names []string) {
	tools, _ := req["tools"].([]any)
	for _, x := range tools {
		names = append(names, x.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	return
}

func TestAgentWithItsOwnContext(t *testing.T) {
	f, s := crew(t, func(s *stream, step int, last string) {
		if step == 0 {
			s.call("task", `{"prompt":"What is in a.txt?","description":"Look","tools":["task","read"]}`)
			return
		}
		s.text("It says: " + last)
	}, func(s *stream, step int, last string) {
		if step == 0 {
			s.call("read", `{"path":"a.txt"}`)
			return
		}
		s.text("alpha found")
	})
	sess := files(t, s, map[string]string{"a.txt": "alpha"})
	now := say(t, s, sess.ID, SendReq{Content: "a secret of the lead", Agent: true})
	if text, _ := now.lastWords(); !strings.Contains(text, "alpha found") || strings.Contains(text, "did not finish") {
		t.Error("the lead got:", text)
	}
	helper := f.sent()[1]
	if all := strings.Join(texts(helper), "\n"); strings.Contains(all, "a secret of the lead") {
		t.Error("the helper sees the lead's conversation:", all)
	}
	if got := offeredTo(helper); !slices.Equal(got, []string{"read"}) {
		t.Error("tools of the helper:", got)
	}
	_, list := callAPI(t, s, "GET", "/api/sessions", nil)
	var metas []Meta
	if must(t, json.Unmarshal([]byte(list), &metas)); len(metas) != 1 {
		t.Error("the sidebar lists helpers:", list)
	}
	staff := s.agents.staff(sess.ID)
	if len(staff) != 1 || staff[0].State != "done" || staff[0].Name != "Look" || staff[0].Tokens == 0 || staff[0].Worktree {
		t.Errorf("%+v", staff)
	}
	must(t, s.agents.archive(sess.ID))
	if left, _ := s.store().List(); len(left) != 0 {
		t.Error("the helper stayed behind:", left)
	}
	must(t, s.agents.restore(sess.ID))
	if back, _ := s.store().List(); len(back) != 2 {
		t.Error("restored:", back)
	}
	must(t, s.agents.archive(sess.ID))
	must(t, s.agents.purge(sess.ID))
	if gone, _ := s.store().Archived(); len(gone) != 0 {
		t.Error("purge left", gone)
	}
}

func TestAgentToolsNeverWiden(t *testing.T) {
	_, s := crew(t, nil, nil)
	sess := project(t, s, map[string]string{"a.txt": "a"})
	r := &run{rt: s.agents, sid: sess.ID, agent: true}
	hire := func(a Args) *Job {
		t.Helper()
		child, err := r.hire(sess, a)
		must(t, err)
		t.Cleanup(func() { s.unsplit(child.Job, child.Root) })
		return child.Job
	}
	if j := hire(Args{Prompt: "x", Tools: []string{"task", "agents", "nonsense"}}); !slices.Equal(j.Tools, lookers) {
		t.Error("nothing usable was asked for, so it may only look:", j.Tools)
	}
	if j := hire(Args{Prompt: "x"}); !slices.Equal(j.Tools, lookers) || j.Base != "" {
		t.Error("the default is to look:", j)
	}
	if j := hire(Args{Prompt: "x", Worktree: true}); len(j.Tools) != 0 || j.Base == "" {
		t.Error("in a copy it gets every tool:", j)
	}
	if j := hire(Args{Prompt: "x", Background: true, Tools: []string{"write"}}); j.Base == "" {
		t.Error("one that writes meanwhile needs a copy:", j)
	}
	r.allow = []string{"read", "task"}
	if j := hire(Args{Prompt: "x", Worktree: true}); !slices.Equal(j.Tools, []string{"read"}) {
		t.Error("a helper may do no more than its lead:", j.Tools)
	}
	r.allow = nil
	sess.Mode = modePlan
	if j := hire(Args{Prompt: "x", Worktree: true}); j.Base != "" {
		t.Error("nobody writes in plan mode, so no copy is needed:", j)
	}
}

func TestAgentWorktree(t *testing.T) {
	_, s := crew(t, func(s *stream, step int, last string) {
		if step == 0 && strings.Contains(last, "start") {
			s.call("task", `{"prompt":"Change things","worktree":true}`)
			return
		}
		s.text(last)
	}, func(s *stream, step int, last string) {
		switch step {
		case 0:
			s.call("edit", `{"path":"both.txt","old":"two","new":"TWO"}`)
			s.call("write", `{"path":"new/file.txt","content":"new\n"}`)
			s.call("delete", `{"path":"gone.txt"}`)
			s.call("read", `{"path":".env"}`)
			s.call("read", `{"path":"loose.txt"}`)
		case 1:
			s.text("changed: " + last)
		}
	})
	sess := project(t, s, map[string]string{"both.txt": "one\r\ntwo\r\nthree\r\n4\r\n5\r\n6\r\nseven\r\n", "gone.txt": "bye\n", "kept.txt": "k\n"})
	files(t, s, map[string]string{"loose.txt": "not in git yet", ".env": "TOKEN=abc"}) // the copy starts from what is there now
	now := say(t, s, sess.ID, SendReq{Content: "start", Agent: true})
	text, _ := now.lastWords()
	if !strings.Contains(text, "not in git yet") || !strings.Contains(text, "changed 3 files") {
		t.Error("report:", text)
	}
	if disk(sess, "gone.txt") != "bye\n" || disk(sess, "new/file.txt") != "none" {
		t.Error("the helper changed the project itself")
	}
	child, err := s.agents.helper(sess.ID, s.agents.staff(sess.ID)[0].ID)
	must(t, err)
	if disk(child, "both.txt") != "one\r\nTWO\r\nthree\r\n4\r\n5\r\n6\r\nseven\r\n" || disk(child, ".env") != "none" {
		t.Errorf("the copy: %q, .env %q", disk(child, "both.txt"), disk(child, ".env"))
	}
	if out := mustGit(sess.Root, "status", "--short"); strings.Contains(out, "A ") || !strings.Contains(out, "?? loose.txt") {
		t.Error("the user's index was touched:", out)
	}
	if out := mustGit(sess.Root, "for-each-ref"); strings.Count(out, "\n") != 1 {
		t.Error("branches were added:", out)
	}

	files(t, s, map[string]string{"both.txt": "one\r\ntwo\r\nthree\r\n4\r\n5\r\n6\r\nSEVEN\r\n"}) // meanwhile the user goes on
	code, out := callAPI(t, s, "POST", "/api/sessions/"+sess.ID+"/agents/"+shortID(child.ID)+"/merge", nil)
	if code != 200 {
		t.Fatal(out)
	}
	if got := disk(sess, "both.txt"); got != "one\r\nTWO\r\nthree\r\n4\r\n5\r\n6\r\nSEVEN\r\n" {
		t.Errorf("merged: %q", got)
	}
	if disk(sess, "gone.txt") != "none" || disk(sess, "new/file.txt") != "new\n" || disk(sess, "kept.txt") != "k\n" {
		t.Error("the merge is not complete")
	}
	if _, err := os.Stat(child.Root); err == nil || strings.Count(mustGit(sess.Root, "worktree", "list"), "\n") != 1 {
		t.Error("the copy is still there")
	}
	if code, out := callAPI(t, s, "POST", "/api/sessions/"+sess.ID+"/agents/"+shortID(child.ID)+"/send", map[string]string{"text": "more"}); code == 200 {
		t.Error("it has no folder to work in any more:", out)
	}
	_, err = s.store().Rewind(sess.ID, now.Msgs[0].ID, false)
	if must(t, err); disk(sess, "gone.txt") != "bye\n" || disk(sess, "new/file.txt") != "none" || !strings.Contains(disk(sess, "both.txt"), "two") {
		t.Error("rewinding does not undo the merge")
	}
}

func TestAgentMergeConflict(t *testing.T) {
	_, s := crew(t, nil, nil)
	sess := project(t, s, map[string]string{"text.txt": "a\nb\nc\n", "gone.txt": "x\n", "pic.bin": "\x00\x01", "same.txt": "s\n"})
	r := &run{rt: s.agents, sid: sess.ID, turn: "t", agent: true}
	child, err := r.hire(sess, Args{Prompt: "x", Worktree: true})
	must(t, err)
	write := func(root string, list map[string]string) {
		for n, text := range list {
			must(t, os.WriteFile(filepath.Join(root, n), []byte(text), 0o644))
		}
	}
	write(child.Root, map[string]string{"text.txt": "a\nagent\nc\n", "gone.txt": "changed\n", "pic.bin": "\x00\x02", "same.txt": "both\n"})
	write(sess.Root, map[string]string{"text.txt": "a\nlead\nc\n", "pic.bin": "\x00\x03", "same.txt": "both\n"})
	must(t, os.Remove(filepath.Join(sess.Root, "gone.txt")))
	call := ToolCall{ID: "1"}
	call.Function.Name, call.Function.Arguments = "agents", `{"op":"merge","id":"`+shortID(child.ID)+`"}`
	text := r.call(t.Context(), sess, call).Content
	if !strings.Contains(text, "Resolve the marks") || !strings.Contains(text, "Not merged") || !strings.Contains(text, "gone.txt") || !strings.Contains(text, "pic.bin") {
		t.Error(text)
	}
	if got := disk(sess, "text.txt"); got != "a\n<<<<<<< project\nlead\n=======\nagent\n>>>>>>> agent\nc\n" {
		t.Errorf("%q", got)
	}
	if disk(sess, "pic.bin") != "\x00\x03" || disk(sess, "gone.txt") != "none" || disk(child, "pic.bin") != "\x00\x02" {
		t.Error("what could not be merged has to stay on both sides")
	}
	must(t, s.agents.discard(child))
	if disk(child, "pic.bin") != "none" {
		t.Error("discard left the copy")
	}
	if s.unsplit(&Job{Base: "x", Origin: sess.Root}, sess.Root) == nil {
		t.Error("only folders of agents may be removed")
	}
}

func TestAgentInTheBackground(t *testing.T) {
	hold := make(chan struct{})
	var heard atomic.Bool
	_, s := crew(t, func(s *stream, step int, last string) {
		switch {
		case strings.Contains(last, "has finished] it is done"):
			heard.Store(true)
			s.text("The agent is done.")
		case step == 0:
			s.call("task", `{"prompt":"Take your time","description":"Slow","background":true}`)
		default:
			close(hold)
			s.text("Meanwhile I am done.")
		}
	}, func(s *stream, step int, last string) {
		<-hold
		s.text("it is done")
	})
	sess := files(t, s, nil)
	say(t, s, sess.ID, SendReq{Content: "go", Agent: true, unattended: true}) // nobody sends a next message, so the run waits for the helper
	if !heard.Load() {
		t.Error("the lead never heard of the result")
	}
}

func TestAgentAsksThroughItsLead(t *testing.T) {
	_, s := crew(t, func(s *stream, step int, last string) {
		if step == 0 {
			s.call("task", `{"prompt":"Write a file","tools":["write"]}`)
			return
		}
		s.text(last)
	}, func(s *stream, step int, last string) {
		if step == 0 {
			s.call("write", `{"path":"x.txt","content":"x"}`)
			return
		}
		s.text("written")
	})
	sess := files(t, s, nil)
	must(t, s.store().Update(sess.ID, func(m *Meta) { m.Mode = modeAsk }))
	must(t, s.agents.Send(sess.ID, SendReq{Content: "first", Agent: true}))
	asked := func(tool string) (out map[string]any) {
		t.Helper()
		eventually(t, "a question about "+tool, func() bool {
			for _, p := range s.agents.Pending(sess.ID) {
				if out = p.(map[string]any); out["tool"] == tool {
					return true
				}
			}
			return false
		})
		return
	}
	q := asked("write")
	if q["agent"] != "Write a file" || q["from"] == "" {
		t.Error("the question does not say who asks:", q)
	}
	if st := s.agents.staff(sess.ID); len(st) != 1 || st[0].State != "waiting" {
		t.Errorf("%+v", st)
	}
	must(t, s.agents.Reply(q["id"].(string), Reply{Allow: true}))
	eventually(t, "the end", func() bool { return !s.agents.Running(sess.ID) })
	if disk(sess, "x.txt") != "x" {
		t.Error("the answer did not reach the helper")
	}
	now, err := s.store().Load(sess.ID)
	must(t, err)
	if len(now.Snaps) != 1 || now.Snaps[0].Msg != now.Msgs[0].ID { // a shared folder: rewinding the lead undoes it
		t.Error("the change belongs to the lead's turn:", now.Snaps)
	}

	must(t, os.Remove(filepath.Join(sess.Root, "x.txt")))
	must(t, s.agents.Send(sess.ID, SendReq{Content: "again", Agent: true}))
	q = asked("write")
	s.agents.Cancel(sess.ID)
	eventually(t, "both to stop", func() bool { return !s.agents.AnyRunning() })
	if st := s.agents.staff(sess.ID); st[0].State != "stopped" && st[1].State != "stopped" {
		t.Errorf("stopping the lead stops the helper it waits for: %+v", st)
	}
}

func TestBoard(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	do := func(in boardReq) []Card {
		t.Helper()
		code, out := callAPI(t, s, "POST", "/api/board", in)
		if code != 200 {
			t.Fatal(out)
		}
		var list []Card
		must(t, json.Unmarshal([]byte(out), &list))
		return list
	}
	list := do(boardReq{Op: "add", Text: "Write the parser"})
	id := list[0].ID
	if !s.store().hasTasks() {
		t.Error("the board has a task")
	}
	_, err := s.agents.move("one", "First", boardReq{Op: "take", ID: id})
	must(t, err)
	s.agents.runs["one"] = func() {}
	if _, err := s.agents.move("two", "Second", boardReq{Op: "take", ID: id}); err == nil || !strings.Contains(err.Error(), "First") {
		t.Error("two sessions took the same task:", err)
	}
	delete(s.agents.runs, "one")
	if _, err := s.agents.move("two", "Second", boardReq{Op: "take", ID: id}); err != nil {
		t.Error("the first one is gone, so the task is free:", err)
	}
	if list = do(boardReq{Op: "done", ID: id, Note: "works"}); list[0].Status != "done" || list[0].Note != "works" || s.store().hasTasks() {
		t.Error(list)
	}
	if list = do(boardReq{Op: "remove", ID: id}); len(list) != 0 {
		t.Error(list)
	}
	if code, _ := callAPI(t, s, "POST", "/api/board", boardReq{Op: "take", ID: "x"}); code == 200 {
		t.Error("there is no such task")
	}
}
