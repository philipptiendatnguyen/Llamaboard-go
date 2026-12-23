// Scheduled tasks: prompts that run by themselves while the app is open. Each run is a process of its own, the same as
// llamaboard -p on the command line, so it can work in any project and nobody has to be there.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Schedule struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	When     string    `json:"when"` // cron fields, @daily and the like, or @every 30m
	Prompt   string    `json:"prompt"`
	Dir      string    `json:"dir"`
	Model    string    `json:"model"`
	Effort   string    `json:"effort"`
	Mode     string    `json:"mode"`
	MaxSteps int       `json:"max_steps"`
	Paused   bool      `json:"paused"`
	Runs     []TaskRun `json:"runs"` // the newest first

	State string `json:"state,omitempty"` // waiting or running
	Next  int64  `json:"next,omitempty"`
}

type TaskRun struct {
	At      int64   `json:"at"`
	Seconds float64 `json:"seconds"`
	Code    int     `json:"code"` // as on the command line
	Session string  `json:"session,omitempty"`
	Text    string  `json:"text"`
	Error   string  `json:"error,omitempty"`
	Steps   int     `json:"steps"`
	Tokens  int     `json:"tokens"`
	Cost    float64 `json:"cost"`
	Files   int     `json:"files"`
}

const maxRuns = 20

type Scheduler struct {
	srv  *Server
	mu   sync.Mutex
	path string
	doc  struct {
		Schema int         `json:"schema"`
		Tasks  []*Schedule `json:"tasks"`
	}
	live map[string]context.CancelFunc
	due  map[string]time.Time
	poke chan struct{}
	slot chan struct{} // one at a time: they share a model
	quit chan struct{}
	runs sync.WaitGroup
}

func (c *Scheduler) load(s *Server) error {
	c.srv, c.path = s, filepath.Join(s.home, "schedules.json")
	c.live, c.due = map[string]context.CancelFunc{}, map[string]time.Time{}
	c.poke, c.slot, c.quit = make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	return readDoc(c.path, &c.doc)
}

// ---- when ----

type timetable struct {
	every                         time.Duration
	minute, hour, day, month, dow uint64 // one bit per value
	anyDay, anyDow                bool
}

var shorthands = map[string]string{"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *"}

func parseWhen(text string) (t timetable, err error) {
	text = strings.ToLower(strings.TrimSpace(text))
	if d, ok := strings.CutPrefix(text, "@every "); ok {
		if t.every, err = time.ParseDuration(strings.TrimSpace(d)); err != nil || t.every < time.Minute {
			return t, errors.New("write @every with a time such as 30m or 2h, at least 1m")
		}
		return t, nil
	}
	f := strings.Fields(cmp.Or(shorthands[text], text))
	if len(f) != 5 {
		return t, errors.New("write five fields (minute hour day month weekday), @daily, or @every 30m")
	}
	names := func(list string) []string { return strings.Fields(list) }
	for i, x := range []struct {
		to        *uint64
		low, high int
		names     []string
	}{{&t.minute, 0, 59, nil}, {&t.hour, 0, 23, nil}, {&t.day, 1, 31, nil},
		{&t.month, 1, 12, names("jan feb mar apr may jun jul aug sep oct nov dec")}, {&t.dow, 0, 7, names("sun mon tue wed thu fri sat")}} {
		if *x.to, err = bits(f[i], x.low, x.high, x.names); err != nil {
			return t, err
		}
	}
	if t.dow&(1<<7) != 0 { // Sunday has two numbers
		t.dow |= 1
	}
	t.anyDay, t.anyDow = strings.HasPrefix(f[2], "*"), strings.HasPrefix(f[4], "*")
	if t.next(time.Now()).IsZero() {
		return t, errors.New("this date never comes")
	}
	return t, nil
}

// bits reads one field: numbers, names, ranges and steps, separated by commas.
func bits(field string, low, high int, names []string) (out uint64, err error) {
	bad := fmt.Errorf("cannot read %q in the schedule", field)
	num := func(s string) (int, error) {
		if i := slices.Index(names, s); i >= 0 {
			return i + low, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < low || n > high {
			return 0, bad
		}
		return n, nil
	}
	for part := range strings.SplitSeq(field, ",") {
		span, step, stepped := strings.Cut(part, "/")
		by := 1
		if stepped {
			if by, err = strconv.Atoi(step); err != nil || by < 1 {
				return 0, bad
			}
		}
		from, to := low, high
		if span != "*" {
			a, b, ranged := strings.Cut(span, "-")
			if from, err = num(a); err != nil {
				return 0, err
			}
			if ranged {
				if to, err = num(b); err != nil {
					return 0, err
				}
			} else if !stepped {
				to = from
			}
		}
		if from > to {
			return 0, bad
		}
		for i := from; i <= to; i += by {
			out |= 1 << i
		}
	}
	return out, nil
}

// next is the first time after this one, in local time, or zero when there is none within five years.
func (t timetable) next(after time.Time) time.Time {
	if t.every > 0 {
		return after.Add(t.every)
	}
	at := after.Truncate(time.Minute).Add(time.Minute)
	has := func(set uint64, n int) bool { return set&(1<<n) != 0 }
	for at.Before(after.AddDate(5, 0, 0)) {
		y, m, d := at.Date()
		day, dow := has(t.day, d), has(t.dow, int(at.Weekday()))
		if !t.anyDay && !t.anyDow { // as cron does: either of the two is enough
			day = day || dow
		} else {
			day = day && dow
		}
		var then time.Time
		switch {
		case !has(t.month, int(m)):
			then = time.Date(y, m+1, 1, 0, 0, 0, 0, at.Location())
		case !day:
			then = time.Date(y, m, d+1, 0, 0, 0, 0, at.Location())
		case !has(t.hour, at.Hour()):
			then = at.Add(time.Duration(60-at.Minute()) * time.Minute)
		case !has(t.minute, at.Minute()):
			then = at.Add(time.Minute)
		default:
			return at
		}
		if !then.After(at) { // midnight does not exist on some days when the clocks change
			then = at.Add(time.Hour)
		}
		at = then
	}
	return time.Time{}
}

// ---- running ----

// loop starts what is due. A task that came due while the computer slept runs once when it wakes up; what came due
// while the app was closed is left out.
func (c *Scheduler) loop() {
	for {
		now, wait := time.Now().Round(0), time.Duration(0) // Round(0): the wall clock, which goes on during sleep
		c.mu.Lock()
		for _, t := range c.doc.Tasks {
			if t.Paused || c.live[t.ID] != nil {
				continue
			}
			when, err := parseWhen(t.When)
			if err != nil {
				continue
			}
			at, ok := c.due[t.ID]
			if !ok {
				at = when.next(now)
				c.due[t.ID] = at
			}
			if !at.After(now) {
				c.begin(t)
				continue
			}
			if left := min(at.Sub(now), 30*time.Second); wait == 0 || left < wait {
				wait = left
			}
		}
		c.mu.Unlock()
		var alarm <-chan time.Time // nil waits for a change
		if wait > 0 {
			alarm = time.After(wait)
		}
		select {
		case <-c.quit:
			return
		case <-c.poke:
		case <-alarm:
		}
	}
}

func (c *Scheduler) wake() {
	select {
	case c.poke <- struct{}{}:
	default:
	}
}

// begin runs a task in the background. It needs the lock.
func (c *Scheduler) begin(t *Schedule) {
	ctx, stop := context.WithCancel(context.Background())
	c.live[t.ID], t.State = stop, "waiting"
	job := *t
	c.runs.Go(func() {
		defer stop()
		res := TaskRun{Code: exitCancelled, Error: "cancelled"}
		select {
		case c.slot <- struct{}{}:
			c.mu.Lock()
			t.State = "running"
			c.mu.Unlock()
			c.tell(job, nil)
			res = c.run(ctx, job)
			<-c.slot
		case <-ctx.Done():
			res.At = time.Now().Unix()
		}
		c.mu.Lock()
		delete(c.live, t.ID)
		delete(c.due, t.ID)
		t.State, t.Runs = "", append([]TaskRun{res}, t.Runs[:min(len(t.Runs), maxRuns-1)]...)
		err := c.save()
		c.mu.Unlock()
		if err != nil {
			logger.Error("the log of a scheduled task was not saved", "error", err)
		}
		c.srv.tally.sync()
		c.tell(job, &res)
		c.wake()
	})
}

// tell announces the start or, with a result, the end of a run.
func (c *Scheduler) tell(t Schedule, res *TaskRun) {
	if res == nil {
		c.srv.bus.Emit("", "schedules", nil)
		return
	}
	c.srv.bus.Emit("", "schedules", nil)
	if res.Code != exitCancelled {
		c.srv.bus.Emit("", "schedule", map[string]any{"id": t.ID, "name": t.Name, "ok": res.Code == 0, "text": cmp.Or(res.Error, res.Text)})
	}
}

func (c *Scheduler) run(ctx context.Context, t Schedule) (out TaskRun) {
	began := time.Now()
	out.At, out.Code = began.Unix(), exitError
	defer func() { out.Seconds = time.Since(began).Seconds() }()
	exe, err := os.Executable()
	if err != nil {
		out.Error = err.Error()
		return
	}
	args := []string{"-p", "--json", "--dir", t.Dir, "--permission-mode", cmp.Or(t.Mode, modeRestricted), "--max-steps", strconv.Itoa(t.MaxSteps)}
	if t.Model != "" {
		args = append(args, "--model", t.Model)
	}
	if t.Effort != "" {
		args = append(args, "--effort", t.Effort)
	}
	if c.srv.launch.connected() { // the server this app uses, wherever it listens
		args = append(args, "--upstream", c.srv.eps.local().URL())
	}
	var answer bytes.Buffer
	var log ring
	cmd := exec.CommandContext(ctx, exe, args...)
	setProcGroup(cmd)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = t.Dir, strings.NewReader(t.Prompt), &answer, &log, 5*time.Second
	cmd.Cancel = func() error { return killTree(cmd.Process) }
	cmd.Env = append(os.Environ(), "ETUDE_HOME="+c.srv.home)
	if pass := c.srv.vault.typed(); pass != "" {
		cmd.Env = append(cmd.Env, passEnv+"="+pass)
	}
	err = cmd.Run()
	var res CLIResult
	switch {
	case ctx.Err() != nil:
		out.Code, out.Error = exitCancelled, "cancelled"
	case json.Unmarshal(answer.Bytes(), &res) == nil:
		out.Code, out.Session, out.Steps, out.Tokens, out.Cost, out.Files = res.Code, res.Session, res.Steps, res.Prompt+res.Output, res.Cost, len(res.Files)
		out.Text, out.Error = redact(clip(res.Result, 4000)), redact(clip(res.Error, 1000))
	default:
		out.Error = redact(clip(strings.TrimSpace(fmt.Sprint(err)+"\n"+plain(log.String())), 1000))
	}
	return
}

// Close stops what is running, on app exit.
func (c *Scheduler) Close() {
	c.mu.Lock()
	select {
	case <-c.quit:
	default:
		close(c.quit)
	}
	for _, stop := range c.live {
		stop()
	}
	c.mu.Unlock()
	c.runs.Wait()
}

// clear forgets all tasks after the file was moved aside.
func (c *Scheduler) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, stop := range c.live {
		stop()
	}
	c.doc.Tasks = nil
	c.wake()
}

// ---- settings ----

func (c *Scheduler) save() error { // needs the lock
	c.doc.Schema = schema
	b, err := json.MarshalIndent(c.doc, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(c.path, b, 0o600)
}

func (c *Scheduler) find(id string) (*Schedule, error) { // needs the lock
	if i := slices.IndexFunc(c.doc.Tasks, func(t *Schedule) bool { return t.ID == id }); i >= 0 {
		return c.doc.Tasks[i], nil
	}
	return nil, errors.New("this scheduled task no longer exists")
}

func (c *Scheduler) list() []Schedule {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Schedule{}
	for _, t := range c.doc.Tasks {
		x := *t
		if x.Runs == nil {
			x.Runs = []TaskRun{}
		}
		if when, err := parseWhen(t.When); err == nil && !t.Paused && t.State == "" {
			x.Next = when.next(time.Now()).Unix()
			if at, ok := c.due[t.ID]; ok {
				x.Next = at.Unix()
			}
		}
		out = append(out, x)
	}
	return out
}

func (c *Scheduler) check(t *Schedule) error {
	t.Name, t.Prompt, t.When = strings.TrimSpace(t.Name), strings.TrimSpace(t.Prompt), strings.TrimSpace(t.When)
	if t.Name == "" || len(t.Name) > 80 || t.Prompt == "" || len(t.Prompt) > 32<<10 {
		return errors.New("a scheduled task needs a name of up to 80 characters and a prompt")
	}
	if _, err := parseWhen(t.When); err != nil {
		return err
	}
	if t.Mode = cmp.Or(t.Mode, modeRestricted); !validMode(t.Mode) {
		return errMode
	}
	if err := (Choice{Effort: t.Effort}).check(); err != nil {
		return err
	}
	if t.MaxSteps < 0 {
		return errors.New("the number of steps cannot be negative")
	}
	if _, _, err := c.srv.eps.pick(t.Model); err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(cmp.Or(t.Dir, c.srv.project()))
	if err != nil || !filepath.IsAbs(dir) {
		return errors.New("the folder does not exist")
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return errors.New("this is not a folder")
	}
	t.Dir = dir
	return nil
}

func (s *Server) scheduleRoutes(m *http.ServeMux) {
	c := &s.tasks
	m.HandleFunc("GET /api/schedules", api(func(r *http.Request) (any, error) { return c.list(), nil }))
	m.HandleFunc("PUT /api/schedules/{id}", api(func(r *http.Request) (any, error) {
		in, err := body[Schedule](r)
		if err != nil {
			return nil, err
		}
		if err := c.check(&in); err != nil {
			return nil, err
		}
		in.State, in.Next, in.Runs = "", 0, nil
		c.mu.Lock()
		if id := r.PathValue("id"); id == "new" {
			in.ID = randID(4)
			c.doc.Tasks = append(c.doc.Tasks, &in)
		} else if t, e := c.find(id); e == nil {
			in.ID, in.Runs, in.State = id, t.Runs, t.State
			*t = in
			delete(c.due, id)
		} else {
			err = e
		}
		if err == nil {
			err = c.save()
		}
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		c.wake()
		return c.list(), nil
	}))
	m.HandleFunc("DELETE /api/schedules/{id}", api(func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		c.mu.Lock()
		if stop := c.live[id]; stop != nil {
			stop()
		}
		c.doc.Tasks = slices.DeleteFunc(c.doc.Tasks, func(t *Schedule) bool { return t.ID == id })
		delete(c.due, id)
		err := c.save()
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		c.wake()
		return c.list(), nil
	}))
	m.HandleFunc("POST /api/schedules/{id}/{op}", api(func(r *http.Request) (any, error) {
		id, op := r.PathValue("id"), r.PathValue("op")
		c.mu.Lock()
		t, err := c.find(id)
		if err == nil {
			switch op {
			case "run":
				if c.live[id] != nil {
					err = errors.New("it is running already")
				} else {
					c.begin(t)
				}
			case "stop":
				if stop := c.live[id]; stop != nil {
					stop()
				}
			case "pause", "resume":
				t.Paused = op == "pause"
				delete(c.due, id)
				err = c.save()
			default:
				err = errors.New("no such action")
			}
		}
		c.mu.Unlock()
		if err != nil {
			return nil, err
		}
		c.wake()
		return c.list(), nil
	}))
}
