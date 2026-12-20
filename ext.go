package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---- hooks ----

type Hook struct {
	Matcher string `json:"matcher"` // tool name glob; empty matches all
	Command string `json:"command"`
}

// hook runs matching hooks with JSON on stdin. A non-empty return blocks the action:
// exit code 2, or {"decision":"block","reason":...} on stdout. PreToolUse also blocks if a hook fails.
func (rt *Runtime) hook(ctx context.Context, event, tool string, s *Session, extra map[string]any) string {
	for _, h := range rt.srv.cfg.Hooks[event] {
		if h.Matcher != "" && tool != "" && !glob(h.Matcher, tool, false) {
			continue
		}
		in := map[string]any{"hook_event_name": event, "session_id": s.ID, "cwd": s.Root, "tool_name": tool}
		for k, v := range extra {
			in[k] = v
		}
		j, err := json.Marshal(in)
		if err != nil {
			j, _ = json.Marshal(map[string]any{"hook_event_name": event, "session_id": s.ID, "tool_name": tool})
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		c := shellCmd("", h.Command)
		cmd := exec.CommandContext(cctx, c.Path, c.Args[1:]...)
		hideWindow(cmd)
		cmd.Dir, cmd.Stdin, cmd.WaitDelay = s.Root, bytes.NewReader(j), time.Second
		var out, errb ring
		cmd.Stdout, cmd.Stderr = &out, &errb
		err = cmd.Run()
		cancel()
		var v struct{ Decision, Reason string }
		json.Unmarshal([]byte(strings.TrimSpace(out.String())), &v)
		if v.Decision == "block" {
			return "hook: " + clip(v.Reason, 500)
		}
		if err != nil {
			var ee *exec.ExitError
			if event == "PreToolUse" || errors.As(err, &ee) && ee.ExitCode() == 2 {
				return "hook failed: " + clip(strings.TrimSpace(errb.String()+" "+err.Error()), 500)
			}
		}
	}
	return ""
}

// ---- skills ----

type Skill struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Path        string   `json:"path"`
	Tokens      int      `json:"tokens"` // ~4 chars per token
	Issues      []string `json:"issues,omitempty"`
}

func frontmatter(s string) (map[string]string, string) {
	out := map[string]string{}
	s = lf(s)
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return out, s
	}
	head, body, ok := strings.Cut(rest, "\n---")
	if !ok {
		return out, s
	}
	key := ""
	for _, l := range strings.Split(head, "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && !strings.HasPrefix(l, " ") {
			key = strings.TrimSpace(k)
			out[key] = strings.Trim(strings.TrimSpace(v), `"'>|`)
		} else if key != "" {
			out[key] = strings.TrimSpace(out[key] + " " + strings.TrimSpace(l))
		}
	}
	return out, strings.TrimPrefix(body, "\n")
}

// loadSkills reads user skills and project skills; project files stay inside the sandbox.
func loadSkills(home, root string) []Skill {
	var out []Skill
	seen := map[string]int{}
	add := func(dir, path, text string) {
		fm, _ := frontmatter(text)
		k := Skill{Name: fm["name"], Description: fm["description"], Path: path, Tokens: len(text) / 4}
		if k.Name == "" {
			k.Name = dir
			k.Issues = append(k.Issues, "no name in frontmatter")
		}
		if k.Description == "" {
			k.Issues = append(k.Issues, "no description: the model cannot know when to use it")
		}
		if len(k.Description) > 300 {
			k.Issues = append(k.Issues, "description over 300 chars costs context on every turn")
		}
		if k.Tokens > 2000 {
			k.Issues = append(k.Issues, "body over 2000 tokens")
		}
		if i, ok := seen[k.Name]; ok {
			out[i].Issues = append(out[i].Issues, "shadowed duplicate: "+path)
			return
		}
		seen[k.Name] = len(out)
		out = append(out, k)
	}
	for _, sub := range []string{".etude/skills"} {
		matches, _ := filepath.Glob(filepath.Join(root, filepath.FromSlash(sub), "*", "SKILL.md"))
		for _, m := range matches {
			rel, err := relPath(root, m)
			if err != nil {
				continue
			}
			if b, err := readFile(root, rel); err == nil {
				add(filepath.Base(filepath.Dir(m)), rel, string(b))
			}
		}
	}
	matches, _ := filepath.Glob(filepath.Join(home, "skills", "*", "SKILL.md"))
	for _, m := range matches {
		if b, err := os.ReadFile(m); err == nil {
			add(filepath.Base(filepath.Dir(m)), m, string(b))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func skillBody(home, root, name string) (string, error) {
	for _, k := range loadSkills(home, root) {
		if k.Name != name {
			continue
		}
		var b []byte
		var err error
		if filepath.IsAbs(k.Path) {
			b, err = os.ReadFile(k.Path)
		} else {
			b, err = readFile(root, k.Path)
		}
		_, body := frontmatter(string(b))
		return body, err
	}
	return "", fmt.Errorf("no skill %q", name)
}

// ---- MCP client ----

type MCPConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type mcpClient struct {
	cfg     MCPConfig
	seq     atomic.Int64
	mu      sync.Mutex // guards wait, session, stdin writes
	stdin   io.WriteCloser
	wait    map[int64]chan rpcMsg
	dead    bool
	session string

	Tools     []ToolDef
	Resources []string
	Prompts   []string
	Err       string
}

type MCP struct {
	mu      sync.RWMutex
	clients map[string]*mcpClient
}

func NewMCP() *MCP { return &MCP{clients: map[string]*mcpClient{}} }

// Start connects every configured server in the background; failures show up in /mcp.
func (m *MCP) Start(cfg map[string]MCPConfig) {
	for name, c := range cfg {
		go func() {
			cl := &mcpClient{cfg: c, wait: map[int64]chan rpcMsg{}}
			if err := cl.connect(name); err != nil {
				cl.Err = redact(err.Error())
				cl.Tools = nil
			}
			m.mu.Lock()
			m.clients[name] = cl
			m.mu.Unlock()
		}()
	}
}

var toolName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func (c *mcpClient) connect(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if c.cfg.URL == "" {
		cmd := exec.Command(c.cfg.Command, c.cfg.Args...)
		hideWindow(cmd)
		cmd.Env = os.Environ()
		for k, v := range c.cfg.Env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		in, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		c.stdin = in
		go c.readLoop(out, cmd)
	}
	var init struct {
		Capabilities map[string]any `json:"capabilities"`
	}
	if err := c.request(ctx, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "etude-cc", "version": "1"}}, &init); err != nil {
		return err
	}
	if err := c.send(ctx, rpcMsg{JSONRPC: "2.0", Method: "notifications/initialized"}, nil); err != nil {
		return err
	}
	var tools struct {
		Tools []struct {
			Name, Description string
			InputSchema       json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if _, ok := init.Capabilities["tools"]; ok {
		if err := c.request(ctx, "tools/list", map[string]any{}, &tools); err != nil {
			return err
		}
	}
	for _, t := range tools.Tools {
		d := ToolDef{Type: "function"}
		d.Function.Name = "mcp__" + toolName.ReplaceAllString(name, "_") + "__" + t.Name
		d.Function.Description, d.Function.Parameters = clip(t.Description, 300), t.InputSchema
		c.Tools = append(c.Tools, d)
	}
	var res struct {
		Resources []struct{ URI string }
	}
	if _, ok := init.Capabilities["resources"]; ok && c.request(ctx, "resources/list", map[string]any{}, &res) == nil {
		for _, r := range res.Resources {
			c.Resources = append(c.Resources, r.URI)
		}
	}
	var prm struct {
		Prompts []struct{ Name string }
	}
	if _, ok := init.Capabilities["prompts"]; ok && c.request(ctx, "prompts/list", map[string]any{}, &prm) == nil {
		for _, p := range prm.Prompts {
			c.Prompts = append(c.Prompts, p.Name)
		}
	}
	if len(c.Resources) > 0 {
		d := def("mcp__"+toolName.ReplaceAllString(name, "_")+"__read_resource", "Read an MCP resource: "+clip(strings.Join(c.Resources, " "), 200), "uri:string")
		c.Tools = append(c.Tools, d)
	}
	return nil
}

func (c *mcpClient) readLoop(out io.Reader, cmd *exec.Cmd) {
	br := bufio.NewReader(out)
	for {
		line, err := br.ReadBytes('\n')
		var m rpcMsg
		if json.Unmarshal(line, &m) == nil && m.ID != nil {
			if m.Method != "" { // server-to-client request: we offer no capabilities
				c.reject(*m.ID)
			} else {
				c.mu.Lock()
				ch := c.wait[*m.ID]
				delete(c.wait, *m.ID)
				c.mu.Unlock()
				if ch != nil {
					ch <- m
				}
			}
		}
		if err != nil {
			break
		}
	}
	cmd.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dead = true
	for id, ch := range c.wait {
		close(ch)
		delete(c.wait, id)
	}
}

func (c *mcpClient) reject(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(c.stdin, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32601,"message":"not supported"}}`+"\n", id)
}

// send writes a message; for HTTP it also decodes the reply (JSON or SSE) into reply.
func (c *mcpClient) send(ctx context.Context, m rpcMsg, reply *rpcMsg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if c.cfg.URL == "" {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.dead {
			return errors.New("mcp server exited")
		}
		_, err := c.stdin.Write(append(b, '\n'))
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.cfg.URL, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	c.mu.Unlock()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("mcp http %s", res.Status)
	}
	if id := res.Header.Get("Mcp-Session-Id"); id != "" {
		c.mu.Lock()
		c.session = id
		c.mu.Unlock()
	}
	if reply == nil {
		return nil
	}
	found := false
	take := func(d []byte) error {
		var r rpcMsg
		if json.Unmarshal(d, &r) == nil && r.ID != nil && *r.ID == *m.ID && r.Method == "" {
			*reply, found = r, true
			return io.EOF
		}
		return nil
	}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		if err := readSSE(res.Body, take); err != nil && err != io.EOF {
			return err
		}
	} else {
		d, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
		if err != nil {
			return err
		}
		take(d)
	}
	if !found {
		return errors.New("mcp: no response for request")
	}
	return nil
}

func (c *mcpClient) request(ctx context.Context, method string, params, out any) error {
	id := c.seq.Add(1)
	m := rpcMsg{JSONRPC: "2.0", ID: &id, Method: method, Params: params}
	var reply rpcMsg
	var ch chan rpcMsg
	if c.cfg.URL == "" {
		ch = make(chan rpcMsg, 1)
		c.mu.Lock()
		c.wait[id] = ch
		c.mu.Unlock()
	}
	cancelled := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		c.send(cctx, rpcMsg{JSONRPC: "2.0", Method: "notifications/cancelled", Params: map[string]any{"requestId": id}}, nil)
		c.mu.Lock()
		delete(c.wait, id)
		c.mu.Unlock()
	}
	var err error
	if ch == nil {
		err = c.send(ctx, m, &reply)
	} else if err = c.send(ctx, m, nil); err == nil {
		select {
		case r, ok := <-ch:
			if !ok {
				return errors.New("mcp server exited")
			}
			reply = r
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if ctx.Err() != nil {
		cancelled()
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if reply.Error != nil {
		return fmt.Errorf("mcp %s: %s", method, reply.Error.Message)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(reply.Result, out)
}

func (m *MCP) Tools() (out []ToolDef) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.clients {
		out = append(out, c.Tools...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Function.Name < out[j].Function.Name }) // stable prompt cache
	return
}

func (m *MCP) Status() map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]any{}
	for n, c := range m.clients {
		tools := []string{}
		for _, t := range c.Tools {
			tools = append(tools, t.Function.Name)
		}
		out[n] = map[string]any{"error": c.Err, "tools": tools, "resources": c.Resources, "prompts": c.Prompts}
	}
	return out
}

func (m *MCP) Call(ctx context.Context, full string, args json.RawMessage) (string, []Attachment, error) {
	m.mu.RLock()
	var c *mcpClient
	for _, cl := range m.clients {
		for _, t := range cl.Tools {
			if t.Function.Name == full {
				c = cl
			}
		}
	}
	m.mu.RUnlock()
	if c == nil {
		return "", nil, fmt.Errorf("unknown MCP tool %s", full)
	}
	_, rest, _ := strings.Cut(strings.TrimPrefix(full, "mcp__"), "__")
	type item struct {
		Type, Text, Data, URI string
		MimeType              string `json:"mimeType"`
	}
	var res struct {
		Content  []item
		Contents []item
		IsError  bool `json:"isError"`
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var err error
	if rest == "read_resource" && len(c.Resources) > 0 {
		err = c.request(ctx, "resources/read", args, &res)
	} else {
		err = c.request(ctx, "tools/call", map[string]any{"name": rest, "arguments": args}, &res)
	}
	if err != nil {
		return "", nil, err
	}
	var text []string
	var images []Attachment
	for _, it := range append(res.Content, res.Contents...) {
		if a, ok := decodeImage(it.MimeType, it.Data); ok {
			images = append(images, a)
			text = append(text, "[image shown to user]")
		} else if it.Text != "" {
			text = append(text, it.Text)
		}
	}
	if res.IsError {
		err = errors.New("tool reported an error")
	}
	return strings.Join(text, "\n"), images, err
}

// ---- QR (byte mode, level L, versions 1-5: one Reed-Solomon block, up to 106 bytes) ----

var qrData = []int{19, 34, 55, 80, 108}
var qrEC = []int{7, 10, 15, 20, 26}

func gfMul(a, b byte) byte {
	var r byte
	for ; b > 0; b >>= 1 {
		if b&1 != 0 {
			r ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1d
		}
	}
	return r
}

func rsRemainder(data []byte, n int) []byte {
	gen := []byte{1}
	root := byte(1)
	for i := 0; i < n; i++ {
		next := make([]byte, len(gen)+1)
		for j, c := range gen {
			next[j] ^= c
			next[j+1] ^= gfMul(c, root)
		}
		gen, root = next, gfMul(root, 2)
	}
	rem := make([]byte, n)
	for _, d := range data {
		f := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for j := range rem {
			rem[j] ^= gfMul(gen[j+1], f)
		}
	}
	return rem
}

func qrMatrix(text string) ([][]bool, error) {
	v := 0
	for v < len(qrData) && len(text) > qrData[v]-2 {
		v++
	}
	if v == len(qrData) {
		return nil, errors.New("too long for QR")
	}
	var bits []bool
	put := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, val>>i&1 == 1)
		}
	}
	put(4, 4)
	put(len(text), 8)
	for _, c := range []byte(text) {
		put(int(c), 8)
	}
	put(0, min(4, qrData[v]*8-len(bits)))
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	for pad := 0xec; len(bits) < qrData[v]*8; pad ^= 0xec ^ 0x11 {
		put(pad, 8)
	}
	data := make([]byte, qrData[v])
	for i, b := range bits {
		if b {
			data[i/8] |= 0x80 >> (i % 8)
		}
	}
	all := append(data, rsRemainder(data, qrEC[v])...)
	n := 21 + 4*v
	m, fixed := make([][]bool, n), make([][]bool, n)
	for i := range m {
		m[i], fixed[i] = make([]bool, n), make([]bool, n)
	}
	set := func(x, y int, on bool) {
		if x >= 0 && y >= 0 && x < n && y < n {
			m[y][x], fixed[y][x] = on, true
		}
	}
	for i := 0; i < n; i++ {
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	finder := func(cx, cy int) {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				d := max(dx, -dx, dy, -dy)
				set(cx+dx, cy+dy, d != 2 && d != 4)
			}
		}
	}
	finder(3, 3)
	finder(n-4, 3)
	finder(3, n-4)
	if v > 0 {
		c := n - 7
		for dy := -2; dy <= 2; dy++ {
			for dx := -2; dx <= 2; dx++ {
				set(c+dx, c+dy, max(dx, -dx, dy, -dy) != 1)
			}
		}
	}
	// format info for level L, mask 0
	const format = 0x77C4
	bit := func(i int) bool { return format>>i&1 == 1 }
	for i := 0; i < 6; i++ {
		set(8, i, bit(i))
	}
	set(8, 7, bit(6))
	set(8, 8, bit(7))
	set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		set(n-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		set(8, n-15+i, bit(i))
	}
	set(8, n-8, true)
	i := 0
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < n; vert++ {
			for j := 0; j < 2; j++ {
				x, y := right-j, vert
				if (right+1)&2 == 0 {
					y = n - 1 - vert
				}
				if fixed[y][x] {
					continue
				}
				on := i < len(all)*8 && all[i/8]>>(7-i%8)&1 == 1
				i++
				m[y][x] = on != ((x+y)%2 == 0)
			}
		}
	}
	return m, nil
}

func qrSVG(text string) (string, error) {
	m, err := qrMatrix(text)
	if err != nil {
		return "", err
	}
	var p strings.Builder
	for y, row := range m {
		for x, on := range row {
			if on {
				fmt.Fprintf(&p, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	n := len(m) + 8
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges"><rect width="%d" height="%d" fill="#fff"/><path d="%s" fill="#000"/></svg>`, n, n, n, n, p.String()), nil
}
