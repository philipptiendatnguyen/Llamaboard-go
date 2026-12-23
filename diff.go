package main

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxFile = 8 << 20

// relPath turns a model- or user-supplied path into a slash path inside root.
// os.Root enforces the symlink sandbox at open time; this only normalizes and rejects early.
func relPath(root, p string) (string, error) {
	if p == "" {
		return "", errors.New("empty path")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	rel, err := filepath.Rel(root, filepath.Clean(p))
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return "", fmt.Errorf("path escapes project: %s", p)
	}
	if runtime.GOOS == "windows" && strings.Contains(rel, ":") {
		return "", fmt.Errorf("alternate data streams are not allowed: %s", p)
	}
	return filepath.ToSlash(rel), nil
}

// realRel resolves symlinks in the existing part of rel, so permission globs see the real target.
func realRel(root, rel string) (string, error) {
	abs, rest := filepath.Join(root, filepath.FromSlash(rel)), ""
	for {
		real, err := filepath.EvalSymlinks(abs)
		if err == nil {
			return relPath(root, filepath.Join(real, rest))
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(abs) == abs {
			return "", err
		}
		rest = filepath.Join(filepath.Base(abs), rest)
		abs = filepath.Dir(abs)
	}
}

func openFile(root, rel string) (*os.File, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("not a regular file: %s", rel)
	}
	return f, nil
}

func readFile(root, rel string) ([]byte, error) {
	f, err := openFile(root, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if len(b) > maxFile {
		return nil, fmt.Errorf("file larger than 8 MB: %s", rel)
	}
	return b, err
}

// writeFile writes atomically (temp + rename) inside the sandbox.
func writeFile(root, rel string, data []byte) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	name := filepath.FromSlash(rel)
	if err := r.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	mode := fs.FileMode(0o644)
	if st, err := r.Stat(name); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := name + ".etude-" + randID(4)
	if err := r.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := r.Rename(tmp, name); err != nil {
		r.Remove(tmp)
		return err
	}
	return nil
}

func removeFile(root, rel string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	err = r.Remove(filepath.FromSlash(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func writeAtomic(path string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp-" + randID(4)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Sync(), f.Close())
	for try := 0; err == nil; try++ {
		err = os.Rename(tmp, path)
		if err == nil {
			return nil
		}
		if runtime.GOOS == "windows" && try < 5 { // a virus scanner or sync client can hold the file for a moment
			time.Sleep(20 * time.Millisecond << try)
			err = nil
		}
	}
	os.Remove(tmp)
	return err
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// lines splits keeping "\n"; a final line without newline is kept as is.
func lines(s string) []string {
	if s == "" {
		return nil
	}
	out := strings.SplitAfter(s, "\n")
	if out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

type op struct {
	kind byte // ' ', '-', '+'
	a, b int
}

// myers returns the edit script from a to b. Very large rewrites fall back to replace-all.
func myers(a, b []string) []op {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	x, y := a[pre:len(a)-suf], b[pre:len(b)-suf]
	n, m := len(x), len(y)
	var mid []op
	maxD := min(n+m, 2000)
	v := make([]int, 2*maxD+2)
	var trace [][]int
	found := n+m == 0
	for d := 0; d <= maxD && !found; d++ {
		trace = append(trace, append([]int(nil), v[maxD-d:maxD+d+1]...))
		for k := -d; k <= d; k += 2 {
			var i int
			if k == -d || k != d && v[maxD+k-1] < v[maxD+k+1] {
				i = v[maxD+k+1]
			} else {
				i = v[maxD+k-1] + 1
			}
			for i < n && i-k < m && x[i] == y[i-k] {
				i++
			}
			v[maxD+k] = i
			if i >= n && i-k >= m {
				found = true
				break
			}
		}
	}
	if found {
		i, j := n, m
		for d := len(trace) - 1; d > 0; d-- {
			prev, k := trace[d], i-j // prev[k+d] is v[k] before round d
			var pk int
			if k == -d || k != d && prev[k-1+d] < prev[k+1+d] {
				pk = k + 1
			} else {
				pk = k - 1
			}
			pi := prev[pk+d]
			pj := pi - pk
			for i > pi && j > pj && x[i-1] == y[j-1] {
				i, j = i-1, j-1
				mid = append(mid, op{' ', i, j})
			}
			if pk == k+1 {
				j--
				mid = append(mid, op{'+', i, j})
			} else {
				i--
				mid = append(mid, op{'-', i, j})
			}
			i, j = pi, pj
		}
		for i > 0 && j > 0 {
			i, j = i-1, j-1
			mid = append(mid, op{' ', i, j})
		}
		for l, r := 0, len(mid)-1; l < r; l, r = l+1, r-1 {
			mid[l], mid[r] = mid[r], mid[l]
		}
	} else {
		for i := range x {
			mid = append(mid, op{'-', i, 0})
		}
		for j := range y {
			mid = append(mid, op{'+', n, j})
		}
	}
	out := make([]op, 0, pre+len(mid)+suf)
	for i := 0; i < pre; i++ {
		out = append(out, op{' ', i, i})
	}
	for _, o := range mid {
		out = append(out, op{o.kind, o.a + pre, o.b + pre})
	}
	for i := 0; i < suf; i++ {
		out = append(out, op{' ', len(a) - suf + i, len(b) - suf + i})
	}
	return out
}

type Hunk struct {
	Hash     string   `json:"hash"`
	OldStart int      `json:"old_start"` // 0-based line index
	OldLines int      `json:"old_lines"`
	NewStart int      `json:"new_start"`
	NewLines int      `json:"new_lines"`
	Lines    []string `json:"lines"` // prefixed with ' ', '-', '+'
}

func hunks(oldS, newS string, ctx int) []Hunk {
	a, b := lines(oldS), lines(newS)
	ops := myers(a, b)
	var out []Hunk
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(0, i-ctx)
		end := i
		for j := i; j < len(ops) && j-end <= 2*ctx; j++ {
			if ops[j].kind != ' ' {
				end = j
			}
		}
		end = min(len(ops), end+ctx+1)
		h := Hunk{OldStart: ops[start].a, NewStart: ops[start].b}
		for _, o := range ops[start:end] {
			switch o.kind {
			case '+':
				h.Lines = append(h.Lines, "+"+b[o.b])
				h.NewLines++
			case '-':
				h.Lines = append(h.Lines, "-"+a[o.a])
				h.OldLines++
			default:
				h.Lines = append(h.Lines, " "+a[o.a])
				h.OldLines++
				h.NewLines++
			}
		}
		h.Hash = sha([]byte(fmt.Sprint(h.OldStart, h.NewStart, h.Lines)))[:16]
		out = append(out, h)
		i = end
	}
	return out
}

func unified(path, oldS, newS string) string {
	hs := hunks(oldS, newS, 3)
	if len(hs) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", path, path)
	for _, h := range hs {
		os, ns := h.OldStart+1, h.NewStart+1
		if h.OldLines == 0 {
			os--
		}
		if h.NewLines == 0 {
			ns--
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", os, h.OldLines, ns, h.NewLines)
		for _, l := range h.Lines {
			sb.WriteString(l)
			if !strings.HasSuffix(l, "\n") {
				sb.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	return sb.String()
}

// splice replaces the lines of one side of a hunk with the other side.
func splice(content string, h Hunk, reverse bool) (string, error) {
	src := lines(content)
	start, n, keep, drop := h.OldStart, h.OldLines, byte('+'), byte('-')
	if reverse {
		start, n, keep, drop = h.NewStart, h.NewLines, '-', '+'
	}
	var want, put []string
	for _, l := range h.Lines {
		if l[0] == ' ' || l[0] == drop {
			want = append(want, l[1:])
		}
		if l[0] == ' ' || l[0] == keep {
			put = append(put, l[1:])
		}
	}
	if start+n > len(src) || strings.Join(src[start:start+n], "") != strings.Join(want, "") {
		return "", errors.New("hunk no longer matches the file; refresh the diff")
	}
	return strings.Join(src[:start], "") + strings.Join(put, "") + strings.Join(src[start+n:], ""), nil
}

var hunkHead = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+\d+(?:,\d+)? @@`)

// applyPatch applies a unified diff, locating each hunk by its content near the stated line.
func applyPatch(content, patch string) (string, error) {
	crlf := strings.Contains(content, "\r\n")
	src := lines(strings.ReplaceAll(content, "\r\n", "\n"))
	type ph struct {
		at       int
		old, new []string
	}
	var hs []ph
	var cur *ph
	last := byte(0)
	for _, l := range strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n") {
		if m := hunkHead.FindStringSubmatch(l); m != nil || strings.TrimSpace(l) == "@@" {
			at := 1
			if m != nil {
				at, _ = strconv.Atoi(m[1])
			}
			hs = append(hs, ph{at: max(0, at-1)})
			cur = &hs[len(hs)-1]
			continue
		}
		if cur == nil || l == "" {
			continue
		}
		switch l[0] {
		case ' ':
			cur.old = append(cur.old, l[1:]+"\n")
			cur.new = append(cur.new, l[1:]+"\n")
		case '-':
			cur.old = append(cur.old, l[1:]+"\n")
		case '+':
			cur.new = append(cur.new, l[1:]+"\n")
		case '\\':
			if last != '+' && len(cur.old) > 0 {
				cur.old[len(cur.old)-1] = strings.TrimSuffix(cur.old[len(cur.old)-1], "\n")
			}
			if last != '-' && len(cur.new) > 0 {
				cur.new[len(cur.new)-1] = strings.TrimSuffix(cur.new[len(cur.new)-1], "\n")
			}
		default:
			return "", fmt.Errorf("bad patch line: %q", l)
		}
		last = l[0]
	}
	if len(hs) == 0 {
		return "", errors.New("patch has no @@ hunks")
	}
	offset, floor := 0, 0
	for i, h := range hs {
		pos, want := -1, h.at+offset
		if len(h.old) == 0 {
			if pos = want + 1; h.at == 0 && len(src) == 0 {
				pos = 0
			}
			pos = min(max(pos, floor), len(src))
		}
		for d := 0; pos < 0 && d <= len(src); d++ {
			for _, p := range []int{want - d, want + d} {
				if p >= floor && p+len(h.old) <= len(src) && strings.TrimSuffix(strings.Join(src[p:p+len(h.old)], ""), "\n") == strings.TrimSuffix(strings.Join(h.old, ""), "\n") {
					pos = p
					break
				}
			}
		}
		if pos < 0 {
			return "", fmt.Errorf("hunk %d does not match the file", i+1)
		}
		src = append(src[:pos], append(append([]string{}, h.new...), src[pos+len(h.old):]...)...)
		offset += pos - want + len(h.new) - len(h.old)
		floor = pos + len(h.new)
	}
	out := strings.Join(src, "")
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	return out, nil
}

// ---- snapshots and rewind ----

type Snap struct {
	Msg     string `json:"msg"` // user message that started the turn
	Path    string `json:"path"`
	Root    string `json:"root,omitempty"` // empty in old transcripts: the root of the session
	SHA     string `json:"sha"`
	Existed bool   `json:"existed"`
}

func (st *Store) blob(sum string) string { return filepath.Join(st.dir, "blobs", sum) }

func (st *Store) putBlob(b []byte) (string, error) {
	sum := sha(b)
	if now := time.Now(); os.Chtimes(st.blob(sum), now, now) == nil { // it is there; prune drops the oldest first
		return sum, nil
	}
	return sum, writeAtomic(st.blob(sum), b, 0o600)
}

// Snapshot records the pre-edit state of a file. It must succeed before any write.
func (st *Store) Snapshot(sid, msg, root, rel string) error {
	s := Snap{Msg: msg, Path: rel, Root: root}
	b, err := readFile(root, rel)
	switch {
	case err == nil:
		s.Existed = true
		if s.SHA, err = st.putBlob(b); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return st.append(sid, rec{T: "snap", Snap: &s})
}

type FileDiff struct {
	Path  string `json:"path"`
	Diff  string `json:"diff,omitempty"`
	Hunks []Hunk `json:"hunks,omitempty"`
	Note  string `json:"note,omitempty"`
}

// Rewind restores every file touched at or after the given user message and moves head before it.
func (st *Store) Rewind(sid, msg string, dry bool) ([]FileDiff, error) {
	sess, err := st.Load(sid)
	if err != nil {
		return nil, err
	}
	target := sess.find(msg)
	if target == nil {
		return nil, errors.New("unknown checkpoint")
	}
	after := map[string]bool{}
	started := false
	for _, m := range sess.Msgs { // append order == time order
		if m.ID == msg {
			started = true
		}
		if started {
			after[m.ID] = true
		}
	}
	first := map[place]Snap{}
	var order []place
	for _, s := range sess.Snaps {
		at := place{root: cmp.Or(s.Root, sess.Root), rel: s.Path}
		if _, seen := first[at]; !seen && after[s.Msg] {
			first[at] = s
			order = append(order, at)
		}
	}
	// Read every restore blob before touching anything, so a missing blob aborts cleanly.
	var plan []*change
	out := []FileDiff{}
	for _, p := range order {
		s, name := first[p], p.show(sess)
		c := &change{place: p, gone: !s.Existed}
		if s.Existed {
			if c.next, err = os.ReadFile(st.blob(s.SHA)); err != nil {
				return nil, fmt.Errorf("snapshot of %s is missing: %w", name, err)
			}
			if sha(c.next) != s.SHA {
				return nil, fmt.Errorf("snapshot of %s is corrupt", name)
			}
		}
		if err := c.load(); err != nil {
			return nil, err
		}
		if c.exists != c.gone && string(c.before) == string(c.next) {
			continue
		}
		plan = append(plan, c)
		out = append(out, FileDiff{Path: name, Diff: previewOf(sess, []*change{c})})
	}
	if dry {
		return out, nil
	}
	for _, c := range plan { // keep the content of this moment, so nothing is lost; no turn begins with it
		if c.exists {
			sum, err := st.putBlob(c.before)
			if err == nil {
				err = st.append(sid, rec{T: "snap", Snap: &Snap{Path: c.rel, Root: c.root, SHA: sum, Existed: true}})
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if err := putAll(plan); err != nil {
		return nil, fmt.Errorf("rewind aborted: %w", err)
	}
	return out, st.append(sid, rec{T: "head", ID: target.Parent})
}

// ---- git and the hunk review panel ----

// safeGit keeps git from starting a program that a folder names, just because the app looks into it.
var safeGit = []string{"-c", "core.quotepath=off", "-c", "core.fsmonitor=false", "-c", "safe.bareRepository=explicit"}

func gitCmd(root string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", append(append([]string{"-C", root}, safeGit...), args...)...)
	hideWindow(cmd)
	return cmd
}

func git(root string, stdin string, args ...string) (string, error) {
	cmd := gitCmd(root, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(errb.String()+" "+err.Error()))
	}
	return out.String(), nil
}

func isRepo(root string) bool { _, err := git(root, "", "rev-parse", "--git-dir"); return err == nil }

// staged reads files as they are in the git index. One process answers for all of them: starting it takes longer
// than everything it does.
type staged struct {
	cmd *exec.Cmd
	ask io.WriteCloser
	out *bufio.Reader
	rev string // a commit to read from instead of the index
}

// openStaged returns nil when root is not in a repository. It finds that out while the process is starting.
func openStaged(root string) (*staged, error) {
	cmd := gitCmd(root, "cat-file", "--batch")
	ask, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if cmd.Start() != nil { // git is not installed
		return nil, nil
	}
	g := &staged{cmd: cmd, ask: ask, out: bufio.NewReader(out)}
	if !isRepo(root) {
		g.close()
		return nil, nil
	}
	return g, nil
}

func (g *staged) read(rel string) (text string, ok bool, err error) {
	if strings.Contains(rel, "\n") { // the question ends at a line break
		return "", false, nil
	}
	if _, err := io.WriteString(g.ask, g.rev+":./"+rel+"\n"); err != nil {
		return "", false, err
	}
	head, err := g.out.ReadString('\n') // hash, type and size, or "… missing"
	if err != nil {
		return "", false, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(head[strings.LastIndexByte(head, ' ')+1:]))
	if err != nil {
		return "", false, nil
	}
	b := make([]byte, n+1) // a line break follows
	if _, err := io.ReadFull(g.out, b); err != nil {
		return "", false, err
	}
	return string(b[:n]), true, nil
}

func (g *staged) close() {
	if g != nil {
		g.ask.Close()
		g.cmd.Wait()
	}
}

// baseline is what a file is compared against: the git index, or the first snapshot (plus accepts).
func (st *Store) baseline(sess *Session, rel string, index *staged) (string, bool, error) {
	if index != nil {
		return index.read(rel)
	}
	if sum, ok := sess.Accepted[rel]; ok {
		b, err := os.ReadFile(st.blob(sum))
		return string(b), true, err
	}
	for _, s := range sess.Snaps {
		if s.Path == rel && cmp.Or(s.Root, sess.Root) == sess.Root {
			if !s.Existed {
				return "", false, nil
			}
			b, err := os.ReadFile(st.blob(s.SHA))
			return string(b), true, err
		}
	}
	return "", false, nil
}

func changedPaths(sess *Session, repo bool) ([]string, error) {
	var out []string
	if repo {
		s, err := git(sess.Root, "", "ls-files", "-z", "--modified", "--deleted", "--others", "--exclude-standard")
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, p := range strings.Split(s, "\x00") {
			if p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		return out, nil
	}
	seen := map[string]bool{}
	for _, s := range sess.Snaps {
		if !seen[s.Path] && cmp.Or(s.Root, sess.Root) == sess.Root {
			seen[s.Path] = true
			out = append(out, s.Path)
		}
	}
	return out, nil
}

func lf(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// eol gives a text the line ends of another one.
func eol(s, like string) string {
	if strings.Contains(like, "\r\n") {
		return strings.ReplaceAll(s, "\n", "\r\n")
	}
	return s
}

func (st *Store) Diff(sess *Session) ([]FileDiff, error) {
	var paths []string
	var failed error
	var list sync.WaitGroup
	list.Go(func() { paths, failed = changedPaths(sess, true) }) // most projects are repositories, so ask right away
	index, err := openStaged(sess.Root)
	list.Wait()
	if err != nil {
		return nil, err
	}
	defer index.close()
	if index == nil {
		paths, failed = changedPaths(sess, false)
	}
	if failed != nil {
		return nil, failed
	}
	out := []FileDiff{}
	for _, p := range paths {
		if len(out) == 200 {
			out = append(out, FileDiff{Path: "…", Note: fmt.Sprintf("%d more files not shown", len(paths)-200)})
			break
		}
		base, inBase, err := st.baseline(sess, p, index)
		if err != nil {
			return nil, err
		}
		cur, err := readFile(sess.Root, p)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			out = append(out, FileDiff{Path: p, Note: err.Error()})
			continue
		}
		exists := err == nil
		if strings.ContainsRune(string(cur[:min(len(cur), 8000)]), 0) {
			out = append(out, FileDiff{Path: p, Note: "binary file"})
			continue
		}
		h := hunks(lf(base), lf(string(cur)), 3)
		f := FileDiff{Path: p, Hunks: h}
		switch {
		case len(h) == 0 && inBase == exists:
			continue
		case !inBase:
			f.Note = "new file"
		case !exists:
			f.Note = "deleted"
		}
		out = append(out, f)
	}
	return out, nil
}

// Resolve accepts (stage / move baseline) or rejects (revert in the file) one hunk.
// An empty hash applies to the whole file change.
func (st *Store) Resolve(sess *Session, rel, hash, action string) error {
	index, err := openStaged(sess.Root)
	if err != nil {
		return err
	}
	repo := index != nil
	base, inBase, err := st.baseline(sess, rel, index)
	index.close()
	if err != nil {
		return err
	}
	raw, err := readFile(sess.Root, rel)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	exists := err == nil
	cur := string(raw)
	var h *Hunk
	for _, x := range hunks(lf(base), lf(cur), 3) {
		if x.Hash == hash {
			h = &x
		}
	}
	if hash != "" && h == nil {
		return errors.New("hunk no longer matches the file; refresh the diff")
	}
	switch action {
	case "reject":
		last := ""
		if len(sess.Msgs) > 0 {
			last = sess.Msgs[len(sess.Msgs)-1].ID
		}
		if err := st.Snapshot(sess.ID, last, sess.Root, rel); err != nil {
			return err
		}
		next := base
		if h != nil {
			if next, err = splice(lf(cur), *h, true); err != nil {
				return err
			}
			next = eol(next, cur)
		}
		if !inBase && (h == nil || next == "") {
			return removeFile(sess.Root, rel)
		}
		if h == nil && repo {
			_, err = git(sess.Root, "", "checkout", "--", rel)
			return err
		}
		return writeFile(sess.Root, rel, []byte(next))
	case "accept":
		next := cur
		if h != nil {
			if next, err = splice(lf(base), *h, false); err != nil {
				return err
			}
			next = eol(next, base)
		}
		if repo {
			if h == nil || !inBase && next == lf(cur) {
				_, err = git(sess.Root, "", "add", "-A", "--", rel)
				return err
			}
			if !exists && next == "" {
				_, err = git(sess.Root, "", "rm", "--cached", "--", rel)
				return err
			}
			var sum, known, prefix string
			var all sync.WaitGroup
			all.Go(func() { sum, err = git(sess.Root, next, "hash-object", "-w", "--stdin") })
			all.Go(func() { known = mustGit(sess.Root, "ls-files", "-s", "--", rel) })
			all.Go(func() { prefix = strings.TrimSpace(mustGit(sess.Root, "rev-parse", "--show-prefix")) })
			all.Wait()
			if err != nil {
				return err
			}
			mode := "100644"
			if f := strings.Fields(known); len(f) > 0 {
				mode = f[0]
			}
			_, err = git(sess.Root, "", "update-index", "--add", "--cacheinfo", mode+","+strings.TrimSpace(sum)+","+prefix+rel)
			return err
		}
		sum, err := st.putBlob([]byte(next))
		if err != nil {
			return err
		}
		return st.append(sess.ID, rec{T: "accept", ID: rel, SHA: sum})
	}
	return errors.New("action must be accept or reject")
}

func mustGit(root string, args ...string) string { s, _ := git(root, "", args...); return s }

type Worktree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
}

func worktrees(root string) []Worktree {
	var out []Worktree
	for _, l := range strings.Split(mustGit(root, "worktree", "list", "--porcelain"), "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok {
			out = append(out, Worktree{Path: filepath.Clean(strings.TrimSpace(p))})
		} else if b, ok := strings.CutPrefix(l, "branch refs/heads/"); ok && len(out) > 0 {
			out[len(out)-1].Branch = strings.TrimSpace(b)
		}
	}
	return out
}

// allowedRoot limits session roots to the project and its git worktrees.
func (s *Server) allowedRoot(p string) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	if _, err := relPath(s.project(), real); err == nil {
		return real, nil
	}
	for _, w := range worktrees(s.project()) {
		if r, err := filepath.EvalSymlinks(w.Path); err == nil {
			if _, err := relPath(r, real); err == nil {
				return real, nil
			}
		}
	}
	return "", errors.New("root must be inside the project or one of its git worktrees")
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]*$`)

func (s *Server) worktreeOp(sid, op, path, branch string) error {
	root, err := s.sessionRoot(sid)
	if err != nil {
		return err
	}
	switch op {
	case "create":
		if !branchName.MatchString(branch) || strings.Contains(branch, "..") {
			return errors.New("invalid branch name")
		}
		dir := filepath.Join(s.store().dir, "worktrees", strings.ReplaceAll(branch, "/", "-"))
		args := []string{"worktree", "add", dir, branch}
		if _, err := git(root, "", "rev-parse", "--verify", "refs/heads/"+branch); err != nil {
			args = []string{"worktree", "add", "-b", branch, dir}
		}
		_, err := git(root, "", args...)
		return err
	case "switch":
		dir, err := s.allowedRoot(path)
		if err != nil {
			return err
		}
		if s.agents.Running(sid) {
			return errBusy
		}
		return s.store().Update(sid, func(m *Meta) { m.Root = dir })
	case "remove": // no --force: git refuses to drop uncommitted work
		for _, w := range worktrees(root) {
			if w.Path == filepath.Clean(path) {
				_, err := git(s.project(), "", "worktree", "remove", w.Path)
				return err
			}
		}
		return errors.New("unknown worktree")
	}
	return errors.New("op must be create, switch or remove")
}

type TreeEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

func (s *Server) fileRoutes(m *http.ServeMux) {
	open := func(r *http.Request) (string, string, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return "", "", err
		}
		p := r.URL.Query().Get("path")
		if p == "" {
			p = "."
		}
		rel, err := relPath(root, p)
		return root, rel, err
	}
	m.HandleFunc("GET /api/tree", api(func(r *http.Request) (any, error) {
		root, rel, err := open(r)
		if err != nil {
			return nil, err
		}
		rt, err := os.OpenRoot(root)
		if err != nil {
			return nil, err
		}
		defer rt.Close()
		ents, err := fs.ReadDir(rt.FS(), rel)
		if err != nil {
			return nil, err
		}
		out := []TreeEntry{}
		for _, e := range ents {
			if e.Name() == ".git" || len(out) >= 2000 {
				continue
			}
			te := TreeEntry{Name: e.Name(), Path: strings.TrimPrefix(rel+"/"+e.Name(), "./"), Dir: e.IsDir()}
			if i, err := e.Info(); err == nil {
				te.Size = i.Size()
			}
			out = append(out, te)
		}
		return out, nil
	}))
	m.HandleFunc("GET /api/files", api(func(r *http.Request) (any, error) { // paths that contain q, for mentions
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		q, out, n := strings.ToLower(r.URL.Query().Get("q")), []string{}, 0
		err = walk(r.Context(), root, func(_ fs.FS, p string) bool {
			if n++; strings.Contains(strings.ToLower(p), q) && !hidden(s.cfg, place{root: root}, p) {
				out = append(out, p)
			}
			return n < 50_000 && len(out) < 2000
		})
		far := func(p string) int { // the file's own name counts before its folders, then the shorter path
			if strings.Contains(strings.ToLower(path.Base(p)), q) {
				return len(p)
			}
			return 1000 + len(p)
		}
		slices.SortStableFunc(out, func(a, b string) int { return far(a) - far(b) })
		return out[:min(len(out), 20)], err
	}))
	m.HandleFunc("GET /api/file", api(func(r *http.Request) (any, error) {
		root, rel, err := open(r)
		if err != nil {
			return nil, err
		}
		if real, err := realRel(root, rel); err != nil {
			return nil, err
		} else if matchAny(s.cfg.DenyPaths, rel) || matchAny(s.cfg.DenyPaths, real) {
			return nil, errors.New("blocked by deny_paths")
		}
		b, err := readFile(root, rel)
		return map[string]string{"path": rel, "text": redact(string(b))}, err
	}))
	load := func(id string) (*Session, error) {
		if id == "" {
			return nil, errors.New("select a session first")
		}
		return s.store().Load(id)
	}
	m.HandleFunc("GET /api/diff", api(func(r *http.Request) (any, error) {
		sess, err := load(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		return s.store().Diff(sess)
	}))
	m.HandleFunc("POST /api/diff/hunk", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ S, Path, Hash, Action string }](r)
		if err != nil {
			return nil, err
		}
		sess, err := load(in.S)
		if err != nil {
			return nil, err
		}
		if s.agents.Running(in.S) {
			return nil, errBusy
		}
		rel, err := relPath(sess.Root, in.Path)
		if err != nil {
			return nil, err
		}
		if err := s.store().Resolve(sess, rel, in.Hash, in.Action); err != nil {
			return nil, err
		}
		s.bus.Emit(in.S, "diff", nil)
		return nil, nil
	}))
	m.HandleFunc("GET /api/git", api(func(r *http.Request) (any, error) {
		root, err := s.sessionRoot(r.URL.Query().Get("s"))
		if err != nil {
			return nil, err
		}
		if !isRepo(root) {
			return map[string]any{"repo": false, "root": root}, nil
		}
		var branch, status string
		var trees []Worktree
		var all sync.WaitGroup
		all.Go(func() { branch = strings.TrimSpace(mustGit(root, "branch", "--show-current")) })
		all.Go(func() { status = mustGit(root, "status", "--porcelain") })
		all.Go(func() { trees = worktrees(root) })
		all.Wait()
		return map[string]any{"repo": true, "root": root, "branch": branch, "status": status, "worktrees": trees}, nil
	}))
	m.HandleFunc("POST /api/git/worktree", api(func(r *http.Request) (any, error) {
		in, err := body[struct{ S, Op, Path, Branch string }](r)
		if err != nil {
			return nil, err
		}
		return nil, s.worktreeOp(in.S, in.Op, in.Path, in.Branch)
	}))
}
