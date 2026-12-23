// Long tool output: made shorter for the model, and kept in full on disk so it can be paged through.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var ansi = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b[ -/]*[0-~]|[\x00-\x08\x0b\x0c\x0e-\x1a\x1c-\x1f\x7f]")

// plain turns terminal output into text: no colours, only the last state of a progress bar, repeated lines once.
func plain(s string) string {
	var b strings.Builder
	last, same := "\x00", 0
	repeated := func() {
		if same > 0 && last != "" {
			fmt.Fprintf(&b, "… the line above %d more times\n", same)
		}
		same = 0
	}
	for _, l := range lines(ansi.ReplaceAllString(lf(s), "")) {
		text := strings.TrimRight(l, " \t\r\n")
		text = text[strings.LastIndexByte(text, '\r')+1:]
		if text == last {
			same++
			continue
		}
		repeated()
		b.WriteString(text)
		if last = text; strings.HasSuffix(l, "\n") {
			b.WriteByte('\n')
		}
	}
	repeated()
	return b.String()
}

const (
	spillMax  = 64 << 20 // of one output
	spillPre  = "spill:"
	spillDays = 7
	blobsMax  = 512 << 20 // of all file snapshots of a project
)

// spill is the file behind an output that was too long to show. Secrets are removed before they reach the disk.
type spill struct {
	id   string
	f    *os.File
	buf  []byte
	size int
}

func (st *Store) spillPath(id string) string { return filepath.Join(st.dir, "spill", id+".txt") }

func (st *Store) newSpill() *spill {
	x := &spill{id: randID(6)}
	if err := os.MkdirAll(filepath.Join(st.dir, "spill"), 0o700); err != nil {
		return nil
	}
	var err error
	if x.f, err = os.OpenFile(st.spillPath(x.id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
		return nil
	}
	return x
}

func (x *spill) Write(p []byte) (int, error) {
	x.buf = append(x.buf, p...)
	i := bytes.LastIndexByte(x.buf, '\n') + 1
	if k := bytes.LastIndex(x.buf, []byte("-----BEGIN")); k >= 0 && !bytes.Contains(x.buf[k:], []byte("-----END")) {
		i = k // a key that has not ended yet can only be recognised as a whole
	}
	if len(x.buf) > 256<<10 {
		i = len(x.buf)
	}
	x.flush(i)
	return len(p), nil
}

func (x *spill) flush(n int) {
	if n > 0 && x.size < spillMax {
		k, _ := x.f.WriteString(redact(ansi.ReplaceAllString(string(x.buf[:n]), "")))
		if x.size += k; x.size >= spillMax {
			x.f.WriteString("\n… the rest was not kept\n")
		}
	}
	x.buf = append(x.buf[:0], x.buf[n:]...)
}

func (x *spill) close() {
	x.flush(len(x.buf))
	x.f.Close()
}

var spillID = regexp.MustCompile(`^[a-f0-9]{12}$`)

func (st *Store) openSpill(id string) (*os.File, error) {
	if !spillID.MatchString(id) {
		return nil, errors.New("unknown output")
	}
	return os.Open(st.spillPath(id))
}

// shorten fits an output into the model's context and says how to read the rest. id names a file that already
// holds all of it.
func (st *Store) shorten(text, id string, most int) (string, string) {
	if len(text) <= most && id == "" {
		return text, ""
	}
	if id == "" {
		x := st.newSpill()
		if x == nil {
			return clip(text, most), ""
		}
		x.Write([]byte(text))
		x.close()
		id = x.id
	}
	return clip(text, most) + "\n[shortened; all of it: read path=" + spillPre + id + ", with offset and limit]", id
}

const maxLine = 2000 // characters of one line that are shown

// page reads numbered lines from offset on, up to limit lines or most bytes. next is where to go on, 0 at the end.
func page(r io.Reader, offset, limit, most int) (text string, next int, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
		return "", 0, errors.New("this is a binary file")
	}
	offset = max(1, offset)
	if limit < 1 {
		limit = 2000
	}
	var b strings.Builder
	for n := 1; ; n++ {
		var line []byte
		long := false
		for {
			part, e := br.ReadSlice('\n')
			if n >= offset && len(line) < maxLine {
				line = append(line, part...)
			} else if len(part) > 0 {
				long = long || n >= offset
			}
			if err = e; e != bufio.ErrBufferFull {
				break
			}
		}
		if err != nil && err != io.EOF {
			return "", 0, err
		}
		if n >= offset && (len(line) > 0 || long) {
			if n >= offset+limit || b.Len() > most {
				return b.String(), n, nil
			}
			text := strings.TrimRight(string(line), "\r\n")
			if len(text) > maxLine || long {
				text = strings.ToValidUTF8(text[:min(len(text), maxLine)], "") + "…"
			}
			fmt.Fprintf(&b, "%d\t%s\n", n, text)
		}
		if err == io.EOF {
			break
		}
	}
	if b.Len() == 0 {
		return "(empty)", 0, nil
	}
	return b.String(), 0, nil
}

// prune keeps the folder of a project from growing without end: old outputs go after a week, file snapshots when
// there are too many, oldest first. A checkpoint whose snapshot is gone says so and changes nothing.
func (st *Store) prune() {
	st.mu.Lock()
	defer st.mu.Unlock()
	old := func(pattern string, age time.Duration) {
		files, _ := filepath.Glob(filepath.Join(st.dir, pattern))
		for _, f := range files {
			if fi, err := os.Stat(f); err == nil && time.Since(fi.ModTime()) > age {
				os.Remove(f)
			}
		}
	}
	old(filepath.Join("spill", "*.txt"), spillDays*24*time.Hour)
	old("shadow-*", 24*time.Hour) // a second window of the app may still use a newer one
	ents, _ := os.ReadDir(filepath.Join(st.dir, "blobs"))
	var blobs []os.FileInfo
	total := int64(0)
	for _, e := range ents {
		if fi, err := e.Info(); err == nil {
			blobs, total = append(blobs, fi), total+fi.Size()
		}
	}
	if total <= st.blobLimit {
		return
	}
	accepted, err := st.needed(`{"t":"accept"`) // without these a file could not be compared at all
	if err != nil {
		return
	}
	slices.SortFunc(blobs, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for _, fi := range blobs {
		if total <= st.blobLimit {
			break
		}
		if accepted[fi.Name()] {
			continue
		}
		if os.Remove(st.blob(fi.Name())) == nil {
			total -= fi.Size()
		}
	}
}

func (s *Server) outputRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /api/spill/{id}", api(func(r *http.Request) (any, error) {
		f, err := s.store().openSpill(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		at, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		text, next, err := page(f, at, 1000, 512<<10)
		return map[string]any{"text": text, "next": next}, err
	}))
}
