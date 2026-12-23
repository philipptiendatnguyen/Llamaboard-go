// The command line: one prompt in, one answer out, for scripts and pipes.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

type cliRun struct {
	prompt, dir, upstream, model, effort, mode, output string
	steps                                              int
	json                                               bool
}

// Exit codes. 2 is also what the flag package uses for a wrong command line.
const (
	exitError     = 1
	exitUsage     = 2
	exitSteps     = 3
	exitCancelled = 130
)

// fixPrompt lets -p stand without a value, for a prompt that comes from a pipe.
func fixPrompt(args []string) []string {
	out := slices.Clone(args)
	for i, a := range out {
		if (a == "-p" || a == "--p") && (i+1 == len(out) || strings.HasPrefix(out[i+1], "-")) {
			out[i] = "-p="
		}
	}
	return out
}

// CLIResult is what --json prints.
type CLIResult struct {
	Result  string   `json:"result"`
	Error   string   `json:"error,omitempty"`
	Code    int      `json:"code"`
	Session string   `json:"session,omitempty"`
	Model   string   `json:"model,omitempty"`
	Steps   int      `json:"steps"`
	Files   []string `json:"files"` // changed
	Prompt  int      `json:"prompt_tokens"`
	Output  int      `json:"output_tokens"`
	Cost    float64  `json:"cost"`
	Seconds float64  `json:"seconds"`
}

func (c cliRun) main(in *os.File, out, progress io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := c.run(ctx, in, progress)
	if err != nil {
		res.Error, res.Code = redact(err.Error()), max(res.Code, exitError)
	}
	text := res.Result + "\n"
	if c.json {
		b, _ := json.MarshalIndent(res, "", "  ")
		text = string(b) + "\n"
	}
	if res.Error != "" {
		fmt.Fprintln(progress, "error:", res.Error)
	}
	if c.output != "" && (res.Error == "" || c.json) {
		if err := writeAtomic(c.output, []byte(text), 0o600); err != nil {
			fmt.Fprintln(progress, "error:", err)
			return exitError
		}
	} else if res.Result != "" || c.json {
		io.WriteString(out, text)
	}
	return res.Code
}

func (c cliRun) run(ctx context.Context, in *os.File, progress io.Writer) (res CLIResult, err error) {
	res.Files = []string{}
	if c.mode != "" && !validMode(c.mode) {
		res.Code = exitUsage
		return res, errMode
	}
	if err := (Choice{Effort: c.effort}).check(); err != nil {
		res.Code = exitUsage
		return res, err
	}
	piped, err := readPipe(in, c.prompt != "")
	if err != nil {
		return res, err
	}
	prompt := strings.TrimSpace(c.prompt)
	if piped = strings.TrimSpace(piped); piped != "" && prompt != "" {
		prompt += "\n\n<stdin>\n" + piped + "\n</stdin>"
	} else if prompt == "" {
		prompt = piped
	}
	if prompt == "" {
		res.Code = exitUsage
		return res, errors.New(`nothing to do: give a prompt with -p "…" or through a pipe`)
	}

	s, err := newServer("127.0.0.1:0", randID(16), c.upstream, c.dir)
	if err != nil {
		return res, err
	}
	defer s.close()
	choice := Choice{Effort: c.effort}
	if choice.Endpoint, choice.Model, err = s.eps.pick(c.model); err != nil {
		return res, err
	}
	up, err := s.eps.get(choice.Endpoint)
	if err != nil {
		return res, err
	}
	if up == s.eps.local() {
		if c.upstream != "" && probe(ctx, []string{c.upstream}, s.cfg.APIKey) == "" { // a script that names a server means this one
			return res, errors.New("no llama-server answers at " + c.upstream)
		}
		ready := make(chan struct{})
		go func() { s.launch.Connect(s); close(ready) }()
		select {
		case <-ready:
		case <-ctx.Done():
			res.Code = exitCancelled
			return res, errors.New("cancelled")
		}
		if !s.launch.connected() {
			return res, errors.New("no model server: " + s.launch.Status().Message)
		}
	}
	s.mcp.Start()
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	s.mcp.settled(wait)
	cancel()

	sess, err := s.agents.NewSession(Meta{Mode: cmp.Or(c.mode, s.cfg.Mode), Choice: choice, Tags: []string{"cli"}})
	if err != nil {
		return res, err
	}
	res.Session = sess.ID
	events, unsubscribe := s.bus.Subscribe()
	told := make(chan struct{})
	go func() { narrate(events, progress); close(told) }()
	defer func() { unsubscribe(); <-told }() // the last lines come before the answer

	began := time.Now()
	ended := make(chan error, 1)
	err = s.agents.Send(sess.ID, SendReq{Content: prompt, Agent: true, MaxSteps: c.steps, unattended: true, done: func(err error) { ended <- err }})
	if err != nil {
		return res, err
	}
	select {
	case err = <-ended:
	case <-ctx.Done():
		s.agents.Cancel(sess.ID)
		<-ended
		res.Code, err = exitCancelled, errors.New("cancelled")
	}
	if _, ok := errors.AsType[stepLimit](err); ok {
		res.Code = exitSteps
	}
	res.Seconds = time.Since(began).Seconds()
	if sess, e := s.store().Load(sess.ID); e == nil {
		res.sum(sess)
	}
	if err == nil && res.Result == "" {
		err = errors.New("the model gave no answer")
	}
	return res, err
}

// sum fills in what a finished session shows.
func (res *CLIResult) sum(s *Session) {
	for _, m := range s.path(s.Head) {
		if m.Role != "assistant" {
			continue
		}
		res.Steps += len(m.Calls)
		res.Model = m.Model
		if _, text := cutThink(m.Content); len(m.Calls) == 0 {
			res.Result = strings.TrimSpace(text)
		}
		if m.Stats != nil {
			res.Prompt += m.Stats.PromptN + m.Stats.CacheN
			res.Output += m.Stats.GenN
			res.Cost += m.Stats.Cost
		}
	}
	for _, sn := range s.Snaps {
		if name := (place{root: cmp.Or(sn.Root, s.Root), rel: sn.Path}).show(s); !slices.Contains(res.Files, name) {
			res.Files = append(res.Files, name)
		}
	}
}

// narrate tells on stderr what the agent does.
func narrate(events <-chan []byte, to io.Writer) {
	for e := range events {
		var ev struct {
			Type string
			Data struct{ Name, Args, Text string }
		}
		if json.Unmarshal(e, &ev) != nil { // the data of other events has another form
			continue
		}
		switch ev.Type {
		case "tool":
			fmt.Fprintln(to, "·", ev.Data.Name, clip(strings.Join(strings.Fields(ev.Data.Args), " "), 160))
		case "notice":
			fmt.Fprintln(to, "·", ev.Data.Text)
		}
	}
}

// readPipe reads what is piped in. Some callers leave a pipe open that never says anything, so when there is a
// prompt already, silence means that nothing comes.
func readPipe(in *os.File, optional bool) (string, error) {
	if in == nil {
		return "", nil
	}
	st, err := in.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice != 0 || st.Mode().IsDir() {
		return "", nil
	}
	type part struct {
		b   []byte
		err error
	}
	first, all := make(chan struct{}, 1), make(chan part, 1)
	go func() {
		b := make([]byte, 1)
		n, err := io.ReadFull(in, b)
		first <- struct{}{}
		if err == nil {
			var rest []byte
			rest, err = io.ReadAll(io.LimitReader(in, maxFile))
			b = append(b[:n], rest...)
		} else if err == io.EOF {
			b, err = nil, nil
		}
		all <- part{b, err}
	}()
	if optional {
		select {
		case <-first:
		case <-time.After(3 * time.Second):
			return "", nil
		}
	}
	p := <-all
	if len(p.b) >= maxFile {
		return "", errors.New("more than 8 MB were piped in")
	}
	return string(p.b), p.err
}
