// Checkpoints for commands. A file tool knows which files it changes; a command does not say. So the app looks at the
// workspace before and after it runs and keeps the old content of whatever changed.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	shadowFiles = 10_000   // a workspace with more files gets no checkpoints for commands
	shadowBytes = 64 << 20 // neither does one with more text than this
	shadowEach  = 1 << 20  // larger files are left out
)

var errTooLarge = errors.New("this folder is too large for checkpoints of commands; edits by the file tools can still be undone")

// shadow holds a copy of the files of one workspace. The copies lie in a single file, which is much faster than
// one each, and the app throws it away when it starts again.
type shadow struct {
	mu    sync.Mutex
	pack  string // path
	size  int64
	files map[string]copied
}

type copied struct{ at, size, mod int64 } // at is -1 for a file that was left out

// view is what the workspace held at one moment.
type view struct {
	root  string
	pack  string
	files map[string]copied
}

func (st *Store) shadowOf(root string) *shadow {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.shadows == nil {
		st.shadows = map[string]*shadow{}
	}
	if st.shadows[root] == nil {
		if len(st.shadows) > 7 { // worktrees of finished agents
			clear(st.shadows)
		}
		st.shadows[root] = &shadow{}
	}
	return st.shadows[root]
}

// workFiles lists the files of a workspace that belong to the project, without what git ignores.
func workFiles(ctx context.Context, cfg *Config, root string) (out []string, err error) {
	add := func(p string) bool {
		if p != "" && !matchAny(cfg.DenyPaths, p) {
			out = append(out, p)
		}
		return len(out) <= shadowFiles
	}
	if list, err := git(root, "", "ls-files", "-z", "--cached", "--others", "--exclude-standard"); err == nil {
		for p := range strings.SplitSeq(list, "\x00") {
			if !add(p) {
				break
			}
		}
	} else if err := walk(ctx, root, func(_ fs.FS, p string) bool { return add(p) }); err != nil {
		return nil, err
	}
	if len(out) > shadowFiles {
		return nil, errTooLarge
	}
	return out, nil
}

// look brings the copies up to date and returns them.
func (st *Store) look(ctx context.Context, cfg *Config, root string) (*view, error) {
	list, err := workFiles(ctx, cfg, root)
	if err != nil {
		return nil, err
	}
	w := st.shadowOf(root)
	w.mu.Lock()
	defer w.mu.Unlock()
	pack, err := os.OpenFile(w.pack, os.O_RDWR, 0) // not kept open: Windows could not delete it then
	if err != nil || w.size > 3*shadowBytes {
		pack.Close()
		if err := os.MkdirAll(st.dir, 0o700); err != nil {
			return nil, err
		}
		if pack, err = os.CreateTemp(st.dir, "shadow-*"); err != nil {
			return nil, err
		}
		w.pack, w.size, w.files = pack.Name(), 0, nil // views may still use the old file, so prune deletes it later
	}
	defer pack.Close()
	now := make(map[string]copied, len(list))
	total := int64(0)
	for _, p := range list {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		abs := filepath.Join(root, filepath.FromSlash(p))
		fi, err := os.Lstat(abs)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		c := copied{at: -1, size: fi.Size(), mod: fi.ModTime().UnixNano()}
		if old, ok := w.files[p]; ok && old.size == c.size && old.mod == c.mod {
			now[p] = old
			if old.at >= 0 {
				total += c.size
			}
			continue
		}
		if c.size <= shadowEach {
			if total += c.size; total > shadowBytes {
				return nil, errTooLarge
			}
			b, err := os.ReadFile(abs)
			if err != nil { // locked by another program
				now[p] = c
				continue
			}
			if _, err := pack.WriteAt(b, w.size); err != nil {
				return nil, err
			}
			c.at, c.size = w.size, int64(len(b))
			w.size += c.size
		}
		now[p] = c
	}
	w.files = now
	return &view{root, w.pack, now}, nil
}

// since works out what changed after the view was taken. lost names changed files it has no copy of.
func (v *view) since(ctx context.Context, cfg *Config) (out []*change, lost []string, err error) {
	list, err := workFiles(ctx, cfg, v.root)
	if err != nil {
		return nil, nil, err
	}
	pack, err := os.Open(v.pack)
	if err != nil {
		return nil, nil, err
	}
	defer pack.Close()
	compare := func(p string) {
		old, had := v.files[p]
		c := &change{place: place{v.root, p, p}, exists: had}
		fi, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(p)))
		switch {
		case errors.Is(err, fs.ErrNotExist) && !had, err == nil && !fi.Mode().IsRegular():
			return
		case errors.Is(err, fs.ErrNotExist):
			c.gone = true
		case err != nil, had && old.size == fi.Size() && old.mod == fi.ModTime().UnixNano():
			return
		}
		if had && old.at < 0 {
			lost = append(lost, p)
			return
		}
		if had {
			c.before = make([]byte, old.size)
			if _, err := pack.ReadAt(c.before, old.at); err != nil {
				lost = append(lost, p)
				return
			}
		}
		if c.big = !c.gone && fi.Size() > shadowEach; !c.gone && !c.big {
			if c.next, err = os.ReadFile(filepath.Join(v.root, filepath.FromSlash(p))); err == nil && had && bytes.Equal(c.next, c.before) {
				return
			}
		}
		out = append(out, c)
	}
	seen := make(map[string]bool, len(list))
	for _, p := range list {
		if !seen[p] { // git names a file with conflicts more than once
			seen[p] = true
			compare(p)
		}
	}
	for p := range v.files {
		if !seen[p] {
			compare(p)
		}
	}
	slices.SortFunc(out, func(a, b *change) int { return strings.Compare(a.rel, b.rel) })
	return out, lost, nil
}

// record keeps the old content of changed files as part of the checkpoint of a turn.
func (st *Store) record(sid, turn string, list []*change) error {
	recs := []rec{}
	for _, c := range list {
		s := Snap{Msg: turn, Path: c.rel, Root: c.root, Existed: c.exists}
		if c.exists {
			var err error
			if s.SHA, err = st.putBlob(c.before); err != nil {
				return err
			}
		}
		recs = append(recs, rec{T: "snap", Snap: &s})
	}
	if len(recs) == 0 {
		return nil
	}
	return st.append(sid, recs...)
}

// watched runs a command and records what it changed in the workspace.
func (r *run) watched(ctx context.Context, s *Session, out *Msg, do func() error) error {
	st, cfg := r.rt.srv.store(), r.rt.srv.cfg
	before, err := st.look(ctx, cfg, s.Root)
	if err != nil && ctx.Err() == nil {
		r.notice(err.Error())
	}
	failed := do()
	if before == nil {
		return failed
	}
	list, lost, err := before.since(context.WithoutCancel(ctx), cfg)
	if err == nil {
		sid, turn := r.owner(s)
		err = st.record(sid, turn, list)
	}
	switch {
	case err != nil:
		r.notice("What this command changed could not be recorded, so it cannot be undone here: " + err.Error())
	case len(lost) > 0:
		r.notice(fmt.Sprintf("Changed, but too large to undo: %s", clip(strings.Join(lost, ", "), 300)))
	}
	if len(list) > 0 {
		out.Diff = previewOf(s, list[:min(len(list), 100)])
	}
	return failed
}

// notice tells the user something about a run that the model does not need to know. Each text appears once a run.
func (r *run) notice(text string) {
	if _, seen := r.told.LoadOrStore(text, true); seen {
		return
	}
	r.rt.srv.bus.Emit(r.sid, "notice", map[string]string{"text": redact(text)})
}
