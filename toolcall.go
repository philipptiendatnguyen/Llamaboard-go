// How models get to know tools and how their calls are understood. Models differ: some call tools natively, others
// only write the call as text, and small ones get names, types or the JSON slightly wrong.
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// ---- which tools a request describes ----

// coreTools are described in full in every request. The others are only named while the context is small, and
// tool_search loads them.
var coreTools = map[string]bool{"read": true, "write": true, "edit": true, "glob": true, "grep": true, "shell": true, "todo": true, "ask_user": true, "tool_search": true, "plan": true}

// offer lists every tool this session may use.
func (r *run) offer(s *Session) []ToolDef {
	if !r.agent {
		return nil
	}
	return slices.DeleteFunc(append(slices.Clone(builtinTools), r.rt.srv.mcp.Tools()...), func(t ToolDef) bool {
		n := t.Function.Name
		return len(r.allow) > 0 && !slices.Contains(r.allow, n) || !r.offered(s, n)
	})
}

// tools lists what the next request describes in full: everything while that is cheap, else the core and what
// was loaded or used before.
func (r *run) tools(s *Session) []ToolDef {
	all := r.offer(s)
	search := func(t ToolDef) bool { return t.Function.Name == "tool_search" }
	if len(all) == 0 || len(r.allow) > 0 || r.up.counter(r.model).of(schemas(all)) <= r.info.budget()/10 {
		return slices.DeleteFunc(all, search)
	}
	var loaded []string // in the order they came, so that the start of the prompt stays the same
	for _, m := range s.path(s.Head) {
		if line, ok := strings.CutPrefix(m.Content, loadedPrefix); ok && m.Role == "tool" && m.Name == "tool_search" {
			line, _, _ = strings.Cut(line, "\n")
			loaded = append(loaded, strings.Split(line, ", ")...)
		} else if m.Role == "tool" {
			loaded = append(loaded, m.Name)
		}
	}
	out := []ToolDef{}
	rest := map[string]ToolDef{}
	for _, t := range all {
		if n := t.Function.Name; coreTools[n] {
			out = append(out, t)
		} else {
			rest[n] = t
		}
	}
	for _, n := range loaded {
		if t, ok := rest[n]; ok {
			out = append(out, t)
			delete(rest, n)
		}
	}
	if len(rest) == 0 {
		out = slices.DeleteFunc(out, search)
	}
	return out
}

// later names the tools that tools leaves out.
func (r *run) later(s *Session, sent []ToolDef) (names []string) {
	for _, t := range r.offer(s) {
		if n := t.Function.Name; n != "tool_search" && !slices.ContainsFunc(sent, func(x ToolDef) bool { return x.Function.Name == n }) {
			names = append(names, n)
		}
	}
	return
}

const loadedPrefix = "loaded: "

// searchTools finds tools by name or by words from their description and describes them.
func searchTools(all []ToolDef, query string) (string, error) {
	query = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "select:"))
	parts := strings.FieldsFunc(query, func(c rune) bool { return c == ',' || unicode.IsSpace(c) })
	type hit struct {
		t     ToolDef
		score int
	}
	var hits []hit
	for _, t := range all {
		n := t.Function.Name
		if n == "tool_search" {
			continue
		}
		h := hit{t: t}
		for _, p := range parts {
			switch low := strings.ToLower(n); {
			case low == p:
				h.score += 100
			case strings.Contains(low, p):
				h.score += 5
			case len(p) > 2 && strings.Contains(strings.ToLower(t.Function.Description), p):
				h.score++
			}
		}
		if h.score > 0 {
			hits = append(hits, h)
		}
	}
	if len(hits) == 0 {
		names := []string{}
		for _, t := range all {
			names = append(names, t.Function.Name)
		}
		return "", errors.New("nothing matches; the tools are " + clip(strings.Join(names, ", "), 3000))
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return b.score - a.score })
	if hits[0].score >= 100 { // asked for by name
		hits = slices.DeleteFunc(hits, func(h hit) bool { return h.score < 100 })
	}
	names, text := []string{}, ""
	for _, h := range hits[:min(len(hits), 8)] {
		names = append(names, h.t.Function.Name)
		text += "\n- " + signature(h.t)
	}
	return loadedPrefix + strings.Join(names, ", ") + text, nil
}

// toolSchema is the part of a JSON schema that calls are checked against.
type toolSchema struct {
	Properties map[string]struct {
		Type        any    `json:"type"`
		Enum        []any  `json:"enum"`
		Description string `json:"description"`
	} `json:"properties"`
	Required []string `json:"required"`
}

func (t ToolDef) schema() (s toolSchema) {
	json.Unmarshal(t.Function.Parameters, &s)
	return
}

func (s toolSchema) kind(field string) string {
	k, _ := s.Properties[field].Type.(string)
	return k
}

// signature describes a tool in one line, which costs a fraction of its JSON schema.
func signature(t ToolDef) string {
	s := t.schema()
	fields := []string{}
	add := func(n, mark string) {
		f := n + mark
		if k := s.kind(n); k != "" && k != "string" {
			f += ": " + k
		}
		if e := s.Properties[n].Enum; len(e) > 0 && len(e) < 12 {
			b, _ := json.Marshal(e)
			f += " " + string(b)
		}
		fields = append(fields, f)
	}
	for _, n := range s.Required {
		add(n, "")
	}
	for _, n := range slices.Sorted(maps.Keys(s.Properties)) {
		if !slices.Contains(s.Required, n) {
			add(n, "?")
		}
	}
	return t.Function.Name + "(" + strings.Join(fields, ", ") + "): " + clip(strings.Join(strings.Fields(t.Function.Description), " "), 300)
}

const callForm = `<tool_call>{"name":"...","arguments":{...}}</tool_call>`

// describeTools tells a model about tools in its instructions, for models and servers without native calls.
func describeTools(tools []ToolDef) string {
	var b strings.Builder
	b.WriteString("Tools. To use one, reply with only " + callForm + " and wait for the result. Never make up a result. Fields with ? are optional.\n")
	for _, t := range tools {
		b.WriteString("- " + signature(t) + "\n")
	}
	return b.String()
}

// noTools recognises a server that turns a request down because of its tools.
var noTools = regexp.MustCompile(`(?i)(not support\w*|unsupported|requires? \S*--|no endpoints).*(tool|function.?call)|(tool|function.?call)\w*.*(not support|unsupported|requires? \S*--|not (enabled|available|implemented))`)

func refusesTools(err error) bool {
	switch statusOf(err) {
	case 400, 404, 422, 500, 501:
		return noTools.MatchString(err.Error())
	}
	return false
}

const toolsField = "tools"

// byText reports that this model gets its tools described in words.
func (r *run) byText() bool {
	return r.info.Tools != nil && !*r.info.Tools || r.up.refuses(r.model, toolsField)
}

// ---- calls written as text ----

var (
	tagged    = regexp.MustCompile(`(?s)<(?:tool_call|function_call|\|tool_call\|)>\s*(.*?)\s*(?:</(?:tool_call|function_call)>|<\|/tool_call\|>|$)`)
	function  = regexp.MustCompile(`(?s)<(?:function=([\w.:-]+)|(?:function|invoke) name="([\w.:-]+)")>\s*(.*?)\s*(?:</(?:function|invoke)>|$)`)
	parameter = regexp.MustCompile(`(?s)<parameter(?:=([\w.-]+)| name="([\w.-]+)")>\n?(.*?)\n?</parameter>`)
	argPair   = regexp.MustCompile(`(?s)<arg_key>\s*(.*?)\s*</arg_key>\s*<arg_value>\n?(.*?)\n?</arg_value>`)
	mistral   = regexp.MustCompile(`(?s)\[TOOL_CALLS\]\s*(?:([\w.:-]+)\s*(?:\[ARGS\])?\s*(\{.*)|(\[.*|\{.*))`)
	pythonTag = regexp.MustCompile(`(?s)<\|python_tag\|>\s*(\{.*\})`)
	fenceCall = regexp.MustCompile("(?s)^```(?:json|tool_call)?\\s*([\\[{].*[\\]}])\\s*(?:```)?$")
	lastFence = regexp.MustCompile("(?m)^```(?:json|tool_call)?\\s*[\\[{]")
	fenceLine = regexp.MustCompile("(?m)^```\\w*\\s*$")
	bareName  = regexp.MustCompile(`^[\w.:-]+`)
	bareKey   = regexp.MustCompile(`^[\w.-]+`)
)

// textCalls recovers tool calls a model wrote as text. Only explicit marks or a message that is nothing but the
// call count, so quoted examples in prose never run.
func textCalls(content string, known []ToolDef) (out []ToolCall) {
	c := strings.TrimSpace(content)
	add := func(name string, args any) {
		tc := ToolCall{ID: "call_" + randID(4), Type: "function"}
		tc.Function.Name = name
		if s, ok := args.(string); ok {
			tc.Function.Arguments = s
		} else {
			tc.Function.Arguments = string(jsonOf(args))
		}
		out = append(out, tc)
	}
	// object takes {"name":…,"arguments":…} in its several spellings, or a list of them.
	var object func(v any, sure bool)
	object = func(v any, sure bool) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				object(x, sure)
			}
		case map[string]any:
			if f, ok := v["function"].(map[string]any); ok {
				v = f
			}
			name, _ := v["name"].(string)
			var args any
			for _, k := range []string{"arguments", "parameters", "args", "input"} {
				if args == nil {
					args = v[k]
				}
			}
			given, _ := args.(map[string]any) // a wrong name is told to the model, so it can choose another
			if name == "" || !sure && (args == nil || toolNamed(known, name) == nil && len(given) == 0) {
				return
			}
			if args == nil {
				args = map[string]any{}
			}
			add(name, args)
		}
	}
	text := func(s string, sure bool) bool {
		if v, err := looseJSON(s); err == nil {
			object(v, sure)
			return true
		}
		list, p := []any{}, &loose{s: fenceLine.ReplaceAllString(s, "")} // several calls, one after another
		for p.skip(); p.i < len(p.s); p.skip() {
			v, err := p.value(0, itemEnd)
			if err != nil {
				return false
			}
			list = append(list, v)
		}
		object(list, sure)
		return true
	}
	fields := func(re *regexp.Regexp, s string) map[string]any {
		args := map[string]any{}
		for _, p := range re.FindAllStringSubmatch(s, -1) {
			args[cmp.Or(p[1], p[len(p)-2])] = p[len(p)-1]
		}
		return args
	}
	functions := func(s string) bool {
		found := false
		for _, m := range function.FindAllStringSubmatch(s, -1) {
			found = true
			if args := fields(parameter, m[3]); len(args) > 0 || m[3] == "" {
				add(m[1]+m[2], args)
			} else {
				add(m[1]+m[2], m[3])
			}
		}
		return found
	}

	if marks := tagged.FindAllStringSubmatch(c, -1); marks != nil {
		for _, m := range marks {
			if functions(m[1]) || text(m[1], true) {
				continue
			}
			if name := bareName.FindString(m[1]); name != "" { // name, then the arguments
				rest := strings.TrimSpace(m[1][len(name):])
				if args := fields(argPair, rest); len(args) > 0 || rest == "" {
					add(name, args)
				} else {
					add(name, rest)
				}
			}
		}
		return
	}
	if functions(c) {
		return
	}
	if m := mistral.FindStringSubmatch(c); m != nil {
		if m[1] != "" {
			add(m[1], m[2])
		} else {
			text(m[3], true)
		}
		return
	}
	if m := pythonTag.FindStringSubmatch(c); m != nil {
		text(m[1], true)
		return
	}
	if m := fenceCall.FindStringSubmatch(c); m != nil {
		text(m[1], false)
	} else if c != "" && strings.ContainsAny(c[:1], "{[") && strings.ContainsAny(c[len(c)-1:], "}]") {
		text(c, false)
	}
	return
}

// closingCall finds a call in a code block that ends the message, after some words. It is only for a local model that
// never calls tools natively: with others such a block may be an example.
func closingCall(content string, path []*Msg, known []ToolDef) []ToolCall {
	at := lastFence.FindStringIndex(content)
	if at == nil || slices.ContainsFunc(path, func(m *Msg) bool { return len(m.Calls) > 0 && !m.TextCalls }) {
		return nil
	}
	return textCalls(content[at[0]:], known)
}

func jsonOf(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// ---- JSON with small mistakes ----

var errJSON = errors.New("this is not JSON")

// looseJSON reads JSON the way it was meant: single quotes, bare keys, line breaks inside a text, Python's words,
// spare commas, and brackets that are missing at the end. A text that never ends is an error, because then the
// call was cut off and half a file must not be written.
func looseJSON(s string) (any, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if d.Decode(&v) == nil && strings.TrimSpace(s[d.InputOffset():]) == "" {
		return v, nil
	}
	p := &loose{s: s}
	v, err := p.value(0, itemEnd)
	if err != nil {
		return nil, err
	}
	if p.skip(); p.i < len(p.s) && (!strings.ContainsRune("}])`", rune(p.s[p.i])) || strings.ContainsAny(p.s[p.i:], `{"`)) { // a quote: the text went on, so half of it was read
		return nil, errJSON
	}
	return v, nil
}

type loose struct {
	s string
	i int
}

func (p *loose) skip() {
	for p.i < len(p.s) && strings.IndexByte(" \t\r\n,", p.s[p.i]) >= 0 {
		p.i++
	}
}

func (p *loose) value(depth int, end *regexp.Regexp) (any, error) {
	if p.skip(); p.i >= len(p.s) || depth > 50 {
		return nil, errJSON
	}
	switch c := p.s[p.i]; c {
	case '{':
		p.i++
		out := map[string]any{}
		for {
			if p.skip(); p.i >= len(p.s) {
				return out, nil
			}
			if p.s[p.i] == '}' {
				p.i++
				return out, nil
			}
			var key string
			var err error
			if c := p.s[p.i]; c == '"' || c == '\'' {
				key, err = p.text(keyEnd)
			} else {
				key = bareKey.FindString(p.s[p.i:])
				p.i += len(key)
			}
			if p.skip(); err != nil || key == "" || p.i >= len(p.s) || p.s[p.i] != ':' {
				return nil, errJSON
			}
			p.i++
			if out[key], err = p.value(depth+1, valueEnd); err != nil {
				return nil, err
			}
		}
	case '[':
		p.i++
		out := []any{}
		for {
			if p.skip(); p.i >= len(p.s) {
				return out, nil
			}
			if p.s[p.i] == ']' {
				p.i++
				return out, nil
			}
			v, err := p.value(depth+1, itemEnd)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
	case '"', '\'':
		return p.text(end)
	}
	n := strings.IndexAny(p.s[p.i:], ",}] \t\r\n")
	if n < 0 {
		n = len(p.s) - p.i
	}
	word := p.s[p.i : p.i+n]
	p.i += n
	switch word {
	case "true", "True":
		return true, nil
	case "false", "False":
		return false, nil
	case "null", "None", "undefined":
		return nil, nil
	}
	if _, err := strconv.ParseFloat(word, 64); err != nil || !json.Valid([]byte(word)) {
		return nil, errJSON
	}
	return json.Number(word), nil
}

// What may follow a quoted key, a value in an object and an item of a list. In an object a comma has to lead to
// another key, so the quotes in Errorf("%v", got) end nothing.
var (
	keyEnd   = regexp.MustCompile(`^\s*(?::|$)`)
	valueEnd = regexp.MustCompile(`^\s*(?:[}\]]|$|,\s*(?:[}\]]|$|"[^"\n]*"\s*:|'[^'\n]*'\s*:|[\w.-]+\s*:))`)
	itemEnd  = regexp.MustCompile(`^\s*(?:[}\],]|$)`)
)

// text reads a quoted text. A quote inside it that was not escaped is taken for its end only when what follows fits.
func (p *loose) text(after *regexp.Regexp) (string, error) {
	quote := p.s[p.i]
	var b strings.Builder
	for p.i++; p.i < len(p.s); p.i++ {
		switch c := p.s[p.i]; {
		case c == '\\' && p.i+1 < len(p.s):
			p.i++
			switch e := p.s[p.i]; e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b', 'f':
			case 'u':
				n, size := rune(0), 0
				var s string
				for size = 4; size <= 10 && p.i+1+size <= len(p.s); size += 6 { // a pair stands for one character
					if json.Unmarshal([]byte(`"\u`+p.s[p.i+1:p.i+1+size]+`"`), &s) == nil && s != "" && !strings.ContainsRune(s, unicode.ReplacementChar) {
						n = 1
						break
					}
				}
				if n == 0 {
					return "", errJSON
				}
				b.WriteString(s)
				p.i += size
			case '"', '\'', '\\', '/':
				b.WriteByte(e)
			default: // a path or a pattern written with single backslashes
				b.WriteByte('\\')
				b.WriteByte(e)
			}
		case c == quote:
			if rest := p.s[p.i+1:]; after.MatchString(rest) {
				p.i++
				return b.String(), nil
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return "", errJSON
}

// ---- checking a call ----

// Names other assistants use for the same things. Models that were trained on those tend to fall back to them.
var (
	toolAliases = map[string]string{"read_file": "read", "cat": "read", "view": "read", "open_file": "read", "write_file": "write", "create_file": "write", "str_replace": "edit", "edit_file": "edit",
		"apply_patch": "patch", "multiedit": "multi_edit", "bash": "shell", "run_command": "shell", "execute_command": "shell", "run_shell_command": "shell", "terminal": "shell", "powershell": "shell",
		"list_dir": "ls", "list_directory": "ls", "list_files": "ls", "search_files": "grep", "search": "grep", "ripgrep": "grep", "find_files": "glob", "find": "glob", "todowrite": "todo", "todo_write": "todo",
		"webfetch": "web_fetch", "fetch": "web_fetch", "websearch": "web_search", "toolsearch": "tool_search", "delete_file": "delete", "move_file": "move", "rename": "move"}
	fieldAliases = map[string]string{"file_path": "path", "filepath": "path", "file": "path", "filename": "path", "directory": "path", "dir": "path", "cmd": "command", "script": "command",
		"old_string": "old", "old_str": "old", "old_text": "old", "new_string": "new", "new_str": "new", "new_text": "new", "replacement": "new", "text": "content", "contents": "content", "file_text": "content",
		"regex": "pattern", "query": "pattern", "q": "query", "dest": "to", "destination": "to", "new_path": "to", "diff": "patch", "items": "todos"}
)

func toolNamed(known []ToolDef, name string) *ToolDef {
	find := func(n string) *ToolDef {
		for i := range known {
			if known[i].Function.Name == n {
				return &known[i]
			}
		}
		return nil
	}
	name = strings.TrimPrefix(strings.TrimSpace(name), "functions.")
	low := strings.ToLower(name)
	return cmp.Or(find(name), find(low), find(toolAliases[low]))
}

// wrapped is a text a small model copied from a tool's reply together with what wire puts around it.
var wrapped = regexp.MustCompile(`^\s*<tool_response name="\w+">\n?|\n?</tool_response>\s*$`)

// fixCall brings a call into the form its tool expects. The error tells the model what is wrong and how to do it.
func fixCall(known []ToolDef, c ToolCall) (ToolCall, error) {
	t := toolNamed(known, c.Function.Name)
	if t == nil && strings.Contains(c.Function.Arguments, `"command"`) { // small models name the program
		t = toolNamed(known, "shell")
	}
	if t == nil {
		names := []string{}
		for _, k := range known {
			names = append(names, k.Function.Name)
		}
		return c, fmt.Errorf("there is no tool %q here; the tools are %s", clip(c.Function.Name, 60), clip(strings.Join(names, ", "), 2000))
	}
	c.Function.Name = t.Function.Name
	wrong := func(what string) error { return fmt.Errorf("%s. Form: %s", what, signature(*t)) }
	if strings.TrimSpace(c.Function.Arguments) == "" {
		c.Function.Arguments = "{}"
	}
	v, err := looseJSON(c.Function.Arguments)
	if s, ok := v.(string); ok { // encoded twice
		v, err = looseJSON(s)
	}
	args, ok := v.(map[string]any)
	if err != nil || !ok {
		return c, wrong("the arguments are not a complete JSON object")
	}
	s := t.schema()
	for _, k := range slices.Sorted(maps.Keys(args)) {
		if _, fine := s.Properties[k]; fine {
			continue
		}
		a := fieldAliases[strings.ToLower(k)]
		if low := strings.ToLower(k); a == "" && low != k {
			a = low
		}
		if _, there := args[a]; !there && a != "" {
			if _, fits := s.Properties[a]; fits {
				args[a] = args[k]
				delete(args, k)
			}
		}
	}
	for k, v := range args {
		if v == nil && !slices.Contains(s.Required, k) { // null for "not given"
			delete(args, k)
			continue
		}
		if args[k], ok = fitType(v, s.kind(k)); !ok {
			return c, wrong(k + " must be of type " + s.kind(k))
		}
		if text, _ := args[k].(string); wrapped.MatchString(text) {
			text = numbered.ReplaceAllString(wrapped.ReplaceAllString(text, ""), "")
			if strings.TrimSpace(text) == "" {
				return c, wrong(k + " must be the text itself, not a tool's reply")
			}
			args[k] = text
		}
	}
	for _, k := range s.Required {
		if _, given := args[k]; !given {
			return c, wrong(k + " is missing")
		}
	}
	c.Function.Arguments = string(jsonOf(args))
	return c, nil
}

// fitType turns a value into the type a field wants where the meaning is clear.
func fitType(v any, kind string) (any, bool) {
	text, isText := v.(string)
	switch kind {
	case "string":
		switch v := v.(type) {
		case string:
		case json.Number:
			return v.String(), true
		case bool:
			return strconv.FormatBool(v), true
		default:
			return string(jsonOf(v)), v != nil
		}
	case "integer", "number":
		if isText {
			v = json.Number(strings.TrimSpace(text))
		}
		n, ok := v.(json.Number)
		if !ok {
			return v, false
		}
		f, err := n.Float64()
		if err == nil && kind == "integer" {
			return json.Number(strconv.FormatInt(int64(f), 10)), true
		}
		return v, err == nil
	case "boolean":
		if isText {
			b, err := strconv.ParseBool(strings.ToLower(strings.TrimSpace(text)))
			return b, err == nil
		}
		_, ok := v.(bool)
		return v, ok
	case "array", "object":
		if isText {
			x, err := looseJSON(text)
			if err != nil {
				if kind == "array" && text != "" {
					return []any{text}, true
				}
				return v, false
			}
			v = x
		}
		_, list := v.([]any)
		_, object := v.(map[string]any)
		if kind == "array" && !list && v != nil {
			return []any{v}, true
		}
		return v, kind == "array" && list || kind == "object" && object
	}
	return v, true
}
