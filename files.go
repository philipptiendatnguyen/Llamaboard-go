// The agent's file tools. Each of them first works out the finished files, so the user sees one difference, the
// gate judges every path, and either all files change or none.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// place is a file inside one of the folders the agent may use.
type place struct {
	root, rel string // rel has links resolved
	given     string // as the model wrote it, relative to root
}

func (p place) abs() string { return filepath.Join(p.root, filepath.FromSlash(p.rel)) }

// show is the name the model and the user read: short inside the project, complete elsewhere.
func (p place) show(s *Session) string {
	if p.root == s.Root {
		return p.rel
	}
	return filepath.ToSlash(p.abs())
}

// outside is a path in none of the folders the agent may use.
type outside struct{ path string }

func (o *outside) Error() string { return "path escapes project: " + o.path }

func (s *Session) roots() []string { return append([]string{s.Root}, s.Dirs...) }

// locate finds the folder a path belongs to. Relative paths belong to the project.
func locate(s *Session, p string) (place, error) {
	if p == "" {
		return place{}, errors.New("empty path")
	}
	if rest, ok := strings.CutPrefix(filepath.ToSlash(p), "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return place{}, err
		}
		p = filepath.Join(home, rest)
	}
	try := func(p string) (place, error) {
		for _, root := range s.roots() {
			rel, err := relPath(root, p)
			if err != nil {
				if filepath.IsAbs(p) {
					continue
				}
				return place{}, &outside{filepath.Join(root, p)}
			}
			real, err := realRel(root, rel)
			return place{root, real, rel}, err
		}
		return place{}, &outside{filepath.Clean(p)}
	}
	at, err := try(p)
	var o *outside
	if errors.As(err, &o) { // the same folder can be reached under another name, such as /tmp on a Mac
		if real, e := filepath.EvalSymlinks(filepath.Dir(o.path)); e == nil {
			if at, e := try(filepath.Join(real, filepath.Base(o.path))); e == nil {
				return at, nil
			}
		}
	}
	return at, err
}

// change is what a tool will do to one file.
type change struct {
	place
	before []byte
	exists bool
	next   []byte
	gone   bool // the file is deleted
	big    bool // the new content is too large to show
}

func (c *change) load() error {
	b, err := readFile(c.root, c.rel)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	c.before, c.exists = b, err == nil
	return nil
}

func isBinary(b []byte) bool { return slices.Contains(b[:min(len(b), 8000)], 0) }

const maxFiles = 500 // that one call may change

// planFiles works out what write, edit, multi_edit, patch, replace_all, move and delete would do.
func planFiles(ctx context.Context, cfg *Config, s *Session, tool string, a Args) ([]*change, error) {
	one := func(p string) (*change, error) {
		at, err := locate(s, p)
		if err != nil {
			return nil, err
		}
		c := &change{place: at}
		return c, c.load()
	}
	var out []*change
	switch tool {
	case "write", "edit", "multi_edit":
		c, err := one(a.Path)
		if err != nil {
			return nil, err
		}
		if tool != "write" && isBinary(c.before) {
			return nil, errors.New("this is a binary file")
		}
		next, err := planEdit(tool, a, string(c.before))
		if err != nil {
			return nil, err
		}
		if c.next = []byte(next); c.exists && next == string(c.before) { // "ok" would let a small model do it again
			return nil, fmt.Errorf("nothing changed: %s has exactly this text already. If something still fails, the cause is in another file", a.Path)
		}
		return []*change{c}, nil
	case "patch":
		files, err := splitPatch(a.Patch)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			c, err := one(f.path)
			if err != nil {
				return nil, err
			}
			switch {
			case slices.ContainsFunc(out, func(o *change) bool { return o.place.abs() == c.abs() }):
				return nil, fmt.Errorf("%s occurs twice in the patch", f.path)
			case f.gone && !c.exists:
				return nil, fmt.Errorf("%s does not exist", f.path)
			case f.gone:
				c.gone = true
			default:
				next, err := applyPatch(string(c.before), f.text)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", f.path, err)
				}
				if strings.Count(next, "[REDACTED]") > strings.Count(string(c.before), "[REDACTED]") {
					return nil, errPlaceholder
				}
				c.next = []byte(next)
			}
			out = append(out, c)
		}
	case "replace_all":
		if a.Old == "" {
			return nil, errors.New("old is empty")
		}
		pat := regexp.QuoteMeta(a.Old)
		if a.Regex {
			pat = a.Old
		} else {
			a.New = strings.ReplaceAll(a.New, "$", "$$")
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return nil, err
		}
		at, err := locate(s, orDot(a.Path))
		if err != nil {
			return nil, err
		}
		only := "."
		if fi, err := os.Stat(at.abs()); err == nil && !fi.IsDir() {
			at.rel, only = path.Dir(at.rel), path.Base(at.rel)
		}
		var bad error
		err = walk(ctx, at.abs(), func(fsys fs.FS, p string) bool {
			rel := path.Join(at.rel, p)
			if only != "." && p != only || matchAny(cfg.DenyPaths, rel) || a.Include != "" && !glob("**/"+a.Include, p, true) {
				return true
			}
			b, err := fs.ReadFile(fsys, p)
			if err != nil || len(b) > maxFile || isBinary(b) || !re.Match(b) {
				return true
			}
			next := re.ReplaceAll(b, []byte(a.New))
			if string(next) == string(b) {
				return true
			}
			if len(out) == maxFiles {
				bad = fmt.Errorf("more than %d files would change; narrow it down with path or include", maxFiles)
				return false
			}
			out = append(out, &change{place: place{at.root, rel, rel}, before: b, exists: true, next: next})
			return true
		})
		if err = errors.Join(err, bad); err != nil {
			return nil, err
		}
		if len(out) == 0 {
			return nil, errors.New("no file contains it")
		}
	case "move", "delete":
		from, err := locate(s, a.Path)
		if err != nil {
			return nil, err
		}
		if from.rel == "." {
			return nil, errors.New("this is the workspace itself")
		}
		var to place
		if tool == "move" {
			if to, err = locate(s, a.To); err != nil {
				return nil, err
			}
			if st, err := os.Stat(to.abs()); err == nil && st.IsDir() { // like mv: into the folder
				to.rel, to.given = path.Join(to.rel, path.Base(from.rel)), path.Join(to.given, path.Base(from.rel))
			}
			if _, err := os.Lstat(to.abs()); err == nil {
				return nil, fmt.Errorf("%s exists already", to.show(s))
			}
		}
		files, err := filesUnder(from)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			old := &change{place: f, gone: true}
			if err := old.load(); err != nil {
				return nil, err
			}
			out = append(out, old)
			if tool == "move" {
				sub := strings.TrimPrefix(f.rel, from.rel)
				out = append(out, &change{place: place{to.root, to.rel + sub, to.given + sub}, next: old.before})
			}
		}
	}
	return out, nil
}

func orDot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

// filesUnder lists a file, or everything in a folder.
func filesUnder(p place) (out []place, err error) {
	r, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	size := int64(0)
	err = fs.WalkDir(r.FS(), p.rel, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is a link; handle it on its own", name)
		}
		if size += fi.Size(); len(out) == maxFiles || size > 64<<20 {
			return fmt.Errorf("more than %d files or 64 MB; do it in parts", maxFiles)
		}
		out = append(out, place{p.root, name, name})
		return nil
	})
	if err == nil && len(out) == 0 {
		err = errors.New("the folder is empty")
	}
	return out, err
}

// previewOf shows all changes as one unified diff.
func previewOf(s *Session, list []*change) string {
	var b strings.Builder
	for _, c := range list {
		switch name := c.show(s); {
		case c.big:
			fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\nToo large to show\n", name, name)
		case isBinary(c.before) || isBinary(c.next):
			fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\nBinary file, %d → %d bytes\n", name, name, len(c.before), len(c.next))
		case b.Len() > 256<<10:
			fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", name, name)
		default:
			b.WriteString(unified(name, string(c.before), string(c.next)))
		}
	}
	return redact(b.String())
}

// apply snapshots every file and then changes them. If one fails, the others are put back.
func (st *Store) apply(sid, turn string, list []*change) error {
	for _, c := range list { // a file may have changed while the approval was open
		now := change{place: c.place}
		if err := now.load(); err != nil {
			return err
		}
		if now.exists != c.exists || string(now.before) != string(c.before) {
			return errors.New("file changed while waiting for approval; read it again")
		}
	}
	for _, c := range list {
		if err := st.Snapshot(sid, turn, c.root, c.rel); err != nil {
			return err
		}
	}
	return putAll(list)
}

// putAll carries out all changes or none.
func putAll(list []*change) error {
	for i, c := range list {
		if err := putFile(c.place, c.next, !c.gone); err != nil {
			for _, d := range list[:i] {
				err = errors.Join(err, putFile(d.place, d.before, d.exists))
			}
			return err
		}
	}
	return nil
}

// putFile writes a file or removes it, along with folders that are empty then.
func putFile(p place, data []byte, exists bool) error {
	if exists {
		return writeFile(p.root, p.rel, data)
	}
	if err := removeFile(p.root, p.rel); err != nil {
		return err
	}
	r, err := os.OpenRoot(p.root)
	if err != nil {
		return err
	}
	defer r.Close()
	for dir := path.Dir(p.rel); dir != "."; dir = path.Dir(dir) {
		if r.Remove(filepath.FromSlash(dir)) != nil { // not empty
			break
		}
	}
	return nil
}

type filePatch struct {
	path, text string
	gone       bool
}

// splitPatch takes a diff over several files apart.
func splitPatch(patch string) (out []filePatch, err error) {
	name := func(l string) string {
		l, _, _ = strings.Cut(l[4:], "\t")
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "a/") || strings.HasPrefix(l, "b/") {
			l = l[2:]
		}
		return l
	}
	ls := strings.Split(lf(patch), "\n")
	inside := false
	for i := 0; i < len(ls); i++ {
		switch l := ls[i]; {
		case strings.HasPrefix(l, "--- ") && i+1 < len(ls) && strings.HasPrefix(ls[i+1], "+++ "):
			f := filePatch{path: name(ls[i+1])}
			if f.path == "/dev/null" {
				f.path, f.gone = name(l), true
			}
			out, inside = append(out, f), true
			i++
		case strings.HasPrefix(l, "diff --git "):
			inside = false
		case inside:
			out[len(out)-1].text += l + "\n"
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the patch names no file; start each one with --- a/path and +++ b/path")
	}
	return out, nil
}

// tree lists a folder with its subfolders.
func tree(p place, depth int) (string, error) {
	r, err := os.OpenRoot(p.root)
	if err != nil {
		return "", err
	}
	defer r.Close()
	if depth < 1 {
		depth = 2
	}
	var b strings.Builder
	n := 0
	var list func(dir, indent string, left int) error
	list = func(dir, indent string, left int) error {
		ents, err := fs.ReadDir(r.FS(), dir)
		if err != nil {
			return err
		}
		for i, e := range ents {
			if n++; n > 400 {
				fmt.Fprintf(&b, "%s… %d more\n", indent, len(ents)-i)
				return nil
			}
			if !e.IsDir() {
				size := int64(0)
				if fi, err := e.Info(); err == nil {
					size = fi.Size()
				}
				fmt.Fprintf(&b, "%s%s  %d\n", indent, e.Name(), size)
				continue
			}
			fmt.Fprintf(&b, "%s%s/\n", indent, e.Name())
			if left > 1 && !skipDirs[e.Name()] {
				list(path.Join(dir, e.Name()), indent+"  ", left-1) // a folder that cannot be read is only named
			}
		}
		return nil
	}
	if err := list(p.rel, "", min(depth, 8)); err != nil {
		return "", err
	}
	if n == 0 {
		return "(empty)", nil
	}
	return b.String(), nil
}
