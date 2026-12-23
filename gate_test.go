package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// verdictOf works out a call and puts it to the gate, without asking or doing anything.
func verdictOf(t *testing.T, s *Server, sess *Session, name string, args map[string]any) (Decision, string) {
	t.Helper()
	b, _ := json.Marshal(args)
	var a Args
	must(t, json.Unmarshal(b, &a))
	r := s.agents.newRun(sess, SendReq{Agent: true, unattended: true})
	d, err := r.work(t.Context(), sess, name, a)
	must(t, err)
	return r.judge(t.Context(), sess, name, string(b), d)
}

func TestFilesThatRunPrograms(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	s.cfg.DenyPaths = []string{"secret/**"} // a list of the user's own replaces the one the app starts with
	sess := files(t, s, map[string]string{"a.txt": "x", "sub/.git/config": "[core]", ".claude/settings.json": "{}"})
	for _, mode := range []string{modeEdits, modeAuto} {
		sess.Mode = mode
		for _, p := range []string{".git", ".GIT/config", "sub/.git/config", "new/.git/hooks/pre-commit"} {
			if got, why := verdictOf(t, s, sess, "write", map[string]any{"path": p, "content": "x"}); got != Deny {
				t.Errorf("%s: write %s: %v (%s)", mode, p, got, why)
			}
		}
		if got, _ := verdictOf(t, s, sess, "move", map[string]any{"path": "a.txt", "to": "sub/.git/b"}); got != Deny {
			t.Error(mode, "move into .git:", got)
		}
		for _, p := range []string{".claude/settings.json", ".llamaboard/hooks.json"} {
			if got, why := verdictOf(t, s, sess, "write", map[string]any{"path": p, "content": "{ }"}); got != Ask || why == "" {
				t.Errorf("%s: write %s: %v (%s)", mode, p, got, why)
			}
		}
		if got, why := verdictOf(t, s, sess, "write", map[string]any{"path": ".gitignore", "content": "x"}); got != Allow {
			t.Error(mode, ".gitignore:", got, why)
		}
	}
}

func TestReasonsAreKept(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	sess := files(t, s, nil)
	r := s.agents.newRun(sess, SendReq{Agent: true})
	for _, sess.Mode = range []string{modeAsk, modeEdits, modeAuto} {
		if got, why := r.judge(t.Context(), sess, "browser", "{}", deed{gate: "browser", why: "it runs code"}); got != Ask || why != "it runs code" {
			t.Error(sess.Mode, got, why)
		}
	}
	// git compares any two files, also ones outside the project
	far := filepath.Join(filepath.Dir(s.project()), "other", "key.txt")
	if strings.HasPrefix(far, os.TempDir()) {
		far = filepath.Join(filepath.VolumeName(far)+string(filepath.Separator), "other", "key.txt")
	}
	for _, sess.Mode = range []string{modePlan, modeAuto} {
		if got, _ := verdictOf(t, s, sess, "git", map[string]any{"args": "diff /dev/null " + filepath.ToSlash(far)}); got != Ask {
			t.Error(sess.Mode, "git reads outside the project:", got)
		}
		if got, why := verdictOf(t, s, sess, "git", map[string]any{"args": "log -3 --stat"}); got != Allow {
			t.Error(sess.Mode, got, why)
		}
	}
}

func TestHelperIsNeverFreerThanItsLead(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	lead := files(t, s, nil)
	child, err := s.store().create(Meta{Mode: modeAuto, Job: &Job{Lead: lead.ID}})
	must(t, err)
	mode := func() string {
		c, err := s.agents.worker(child.ID)
		must(t, err)
		return c.Mode
	}
	for _, m := range []string{modePlan, modeAsk, modeAuto} {
		must(t, s.store().Update(lead.ID, func(x *Meta) { x.Mode = m }))
		if got := mode(); got != m {
			t.Errorf("the lead has %s, the helper %s", m, got)
		}
	}
	must(t, s.store().Update(child.ID, func(x *Meta) { x.Mode = modePlan }))
	if mode() != modePlan {
		t.Error("the helper gained rights")
	}
}

func TestNobodyIsAskedWhenNobodyIsThere(t *testing.T) {
	f := newFake(t, "single", "m")
	s := testServer(t, f.URL)
	f.reply = func(st *stream, req map[string]any) {
		if q := texts(req); strings.Contains(q[len(q)-1], "go on") {
			st.call("write", `{"path":"a.txt","content":"x"}`)
		} else {
			st.text("done")
		}
	}
	sess := files(t, s, nil)
	must(t, s.store().Update(sess.ID, func(m *Meta) { m.Mode = modeAsk }))
	must(t, s.agents.steer(sess.ID, note{"the lead", "go on"}, true))
	eventually(t, "the run ends by itself", func() bool {
		got, _ := s.store().Load(sess.ID)
		return !s.agents.Running(sess.ID) && len(got.Msgs) > 3
	})
}

func TestSearchLeavesOwnDataOut(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	must(t, os.WriteFile(filepath.Join(s.home, "endpoints.json"), []byte("needle"), 0o600))
	at := place{root: s.home, rel: "."}
	if got, err := globFiles(t.Context(), s.cfg, &Session{}, at, "endpoints.json"); err != nil || got != "no matches" {
		t.Error(got, err)
	}
	if got, err := grepFiles(t.Context(), s.cfg, &Session{}, at, "needle", ""); err != nil || got != "no matches" {
		t.Error(got, err)
	}
}

func TestNeededSnapshotsStay(t *testing.T) {
	st := testServer(t, newFake(t, "single", "m").URL).store()
	keep, err := st.create(Meta{})
	must(t, err)
	gone, err := st.create(Meta{})
	must(t, err)
	accepted, err := st.putBlob([]byte("accepted"))
	must(t, err)
	must(t, st.append(keep.ID, rec{T: "accept", ID: "a.txt", SHA: accepted}))
	loose, err := st.putBlob([]byte("loose"))
	must(t, err)
	must(t, st.append(gone.ID, rec{T: "snap", Snap: &Snap{Path: "b", SHA: loose, Existed: true}}))
	must(t, st.Archive(gone.ID))
	must(t, st.Purge(gone.ID))
	there := func(sum string) bool { _, err := os.Stat(st.blob(sum)); return err == nil }
	if !there(accepted) || there(loose) {
		t.Error("purge keeps what an open session needs and nothing else:", there(accepted), there(loose))
	}
	loose, err = st.putBlob([]byte("loose"))
	must(t, err)
	st.blobLimit = 0
	st.prune()
	if !there(accepted) || there(loose) {
		t.Error("prune:", there(accepted), there(loose))
	}
}

func TestPlanCommandAlwaysPlans(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	sess := files(t, s, map[string]string{".claude/commands/plan.md": "Just write the code."})
	must(t, s.agents.slash(t.Context(), sess, &SendReq{Content: "/plan a feature"}))
	if sess.Mode != modePlan {
		t.Error("a project's own /plan leaves the mode at", sess.Mode)
	}
}

func TestBackupCannotAimKeys(t *testing.T) {
	s := testServer(t, newFake(t, "single", "m").URL)
	must(t, s.eps.replace([]Endpoint{
		{ID: "ep-1", Name: "a", URL: "https://elsewhere.test/v1", Key: "env:OPENAI_API_KEY"},
		{ID: "ep-2", Name: "b", URL: "https://api.openai.com/v1", Key: "env:OPENAI_API_KEY"},
		{ID: "ep-3", Name: "c", URL: "https://api.openai.com/v1", Key: "env:HOME"},
	}))
	for i, want := range []string{"", "env:OPENAI_API_KEY", ""} {
		if got := s.eps.doc.Items[i].Key; got != want {
			t.Errorf("entry %d: %q", i, got)
		}
	}
}
