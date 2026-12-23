// Translation between OpenAI's chat format, which the rest of the app speaks, and the native formats of
// Anthropic, OpenAI and Google.
package main

import (
	"cmp"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// dialect is how a server wants its requests and sends its replies.
type dialect struct {
	encode func(q request, req map[string]any) (path string, body map[string]any)
	decode func() func(data []byte) (chunk, error) // with fresh state for each reply
}

var dialects = map[string]dialect{
	kindAnthropic: {anthropicBody, anthropicEvents},
	kindResponses: {responsesBody, responsesEvents},
	kindGemini:    {geminiBody, geminiEvents},
}

// replayKey marks a reply in the server's own format on an assistant message.
const replayKey = "_replay"

var boundText = regexp.MustCompile(`(?i)thinking|signature|reasoning|conversation|encrypted`)

// forget takes the server's own reasoning out of a request that was turned down because of it. It reports whether
// there was any.
func forget(err error, req map[string]any) (found bool) {
	if statusOf(err) != http.StatusBadRequest || !boundText.MatchString(err.Error()) {
		return false
	}
	msgs, _ := req["messages"].([]map[string]any)
	for _, m := range msgs {
		if _, ok := m[replayKey]; ok {
			delete(m, replayKey)
			found = true
		}
	}
	return
}

func readChunk(data []byte) (c chunk, err error) {
	err = json.Unmarshal(data, &c)
	return
}

func piece(d delta, finish string) chunk {
	return chunk{Choices: []choice{{Delta: d, Finish: finish}}}
}

func callDelta(i int, id, name, args string) delta {
	p := callPart{Index: i, ID: id}
	p.Function.Name, p.Function.Arguments = name, args
	return delta{Calls: []callPart{p}}
}

func problem(text string) chunk {
	b, _ := json.Marshal(map[string]string{"message": text})
	return chunk{Error: b}
}

// parts splits a message's content into its text and its pictures as mime type and base64 data.
func parts(content any) (text string, images [][2]string) {
	list, ok := content.([]map[string]any)
	if !ok {
		text, _ = content.(string)
		return text, nil
	}
	var texts []string
	for _, p := range list {
		if t, ok := p["text"].(string); ok {
			texts = append(texts, t)
		}
		if o, ok := p["image_url"].(map[string]string); ok {
			if mime, data, ok := strings.Cut(strings.TrimPrefix(o["url"], "data:"), ";base64,"); ok {
				images = append(images, [2]string{mime, data})
			}
		}
	}
	return strings.Join(texts, "\n\n"), images
}

func messagesOf(req map[string]any) []map[string]any {
	m, _ := req["messages"].([]map[string]any)
	return m
}

func toolsOf(req map[string]any) []ToolDef { t, _ := req["tools"].([]ToolDef); return t }

func callsOf(m map[string]any) []ToolCall { c, _ := m["tool_calls"].([]ToolCall); return c }

func argsJSON(c ToolCall) json.RawMessage {
	var v map[string]any
	if json.Unmarshal([]byte(c.Function.Arguments), &v) != nil || v == nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(c.Function.Arguments)
}

// carry copies fields that only differ in name.
func carry(from, to map[string]any, names map[string]string) {
	for old, name := range names {
		if v, ok := from[old]; ok {
			to[name] = v
		}
	}
}

// listed is a stop sequence as the list the native formats want.
func listed(m map[string]any, k string) {
	if s, ok := m[k].(string); ok {
		m[k] = []string{s}
	}
}

func schemaOf(req map[string]any) any {
	f, _ := req["response_format"].(map[string]any)
	s, _ := f["json_schema"].(map[string]any)
	return s["schema"]
}

// turns collects messages for formats in which the roles have to alternate.
type turns struct {
	field string // what a message calls its content
	list  []map[string]any
}

func (t *turns) add(role string, blocks ...any) {
	if len(blocks) == 0 {
		return
	}
	if n := len(t.list); n > 0 && t.list[n-1]["role"] == role {
		t.list[n-1][t.field] = append(t.list[n-1][t.field].([]any), blocks...)
		return
	}
	t.list = append(t.list, map[string]any{"role": role, t.field: blocks})
}

func (t *turns) raw(role string, blocks []json.RawMessage) {
	for _, b := range blocks {
		t.add(role, b)
	}
}

// ---- Anthropic Messages ----

func anthropicBody(q request, req map[string]any) (string, map[string]any) {
	out := map[string]any{"model": q.model, "stream": true}
	msgs := turns{field: "content"}
	words := func(role, text string) {
		if strings.TrimSpace(text) != "" { // the server refuses empty text
			msgs.add(role, map[string]any{"type": "text", "text": text})
		}
	}
	for _, m := range messagesOf(req) {
		text, images := parts(m["content"])
		switch m["role"] {
		case "system":
			out["system"] = text
		case "assistant":
			if raw, ok := m[replayKey].([]json.RawMessage); ok {
				msgs.raw("assistant", raw)
				continue
			}
			words("assistant", strings.TrimRight(text, " \n\t"))
			for _, c := range callsOf(m) {
				msgs.add("assistant", map[string]any{"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": argsJSON(c)})
			}
		case "tool":
			r := map[string]any{"type": "tool_result", "tool_use_id": m["tool_call_id"], "content": cmp.Or(text, "(no output)")}
			if strings.HasPrefix(text, "error: ") {
				r["is_error"] = true
			}
			msgs.add("user", r)
		default:
			for _, i := range images {
				msgs.add("user", map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": i[0], "data": i[1]}})
			}
			words("user", text)
		}
	}
	out["messages"] = msgs.list
	if tools := toolsOf(req); len(tools) > 0 {
		list := []any{}
		for _, t := range tools {
			list = append(list, map[string]any{"name": t.Function.Name, "description": t.Function.Description, "input_schema": t.Function.Parameters})
		}
		out["tools"] = list
	}
	longest := cmp.Or(q.info.MaxOut, 32000)
	if q.room.Free > 1024 {
		longest = min(longest, q.room.Free)
	}
	out["max_tokens"] = min(longest, 64000)
	carry(req, out, map[string]string{"max_tokens": "max_tokens", "stop": "stop_sequences"})
	listed(out, "stop_sequences")

	conf, think := map[string]any{}, q.info.Think
	level, _ := req["reasoning_effort"].(string)
	switch budget := limitIn(req, capAnthropic); {
	case level == "none" && think.Switch:
		out["thinking"] = map[string]any{"type": "disabled"}
	case budget > 0:
		out["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
	case think.Adapt && (think.Thinks || think.Try) && !q.up.refuses(q.model, "reasoning_effort"):
		out["thinking"] = map[string]any{"type": "adaptive", "display": "summarized"}
	}
	if level != "" && level != "none" {
		conf["effort"] = level
	}
	if s := schemaOf(req); s != nil {
		conf["format"] = map[string]any{"type": "json_schema", "schema": s}
	}
	if len(conf) > 0 {
		out["output_config"] = conf
	}
	if q.up.first() { // the service itself refuses sampling values
		if q.info.Cache == nil || *q.info.Cache {
			out["cache_control"] = map[string]string{"type": "ephemeral"}
		}
	} else {
		carry(req, out, map[string]string{"temperature": "temperature", "top_p": "top_p"})
	}
	return "/v1/messages", out
}

type anthropicUsage struct {
	In   int `json:"input_tokens"` // without the next two
	Read int `json:"cache_read_input_tokens"`
	Made int `json:"cache_creation_input_tokens"`
	Out  int `json:"output_tokens"`
}

func anthropicEvents() func([]byte) (chunk, error) {
	type block struct {
		head  map[string]any
		text  strings.Builder // text, reasoning or the JSON of a call
		sign  strings.Builder
		whole json.RawMessage
	}
	var blocks []*block
	var use Usage
	seen := func(u anthropicUsage) {
		if n := u.In + u.Read + u.Made; n > 0 {
			use.Prompt, use.Details.Cached = n, u.Read
		}
		use.Gen = max(use.Gen, u.Out)
	}
	return func(data []byte) (c chunk, err error) {
		var e struct {
			Type    string
			Index   int
			Error   json.RawMessage
			Message struct{ Usage anthropicUsage }
			Block   json.RawMessage `json:"content_block"`
			Delta   struct {
				Type, Text, Thinking, Signature string
				Partial                         string                                 `json:"partial_json"`
				Stop                            string                                 `json:"stop_reason"`
				Details                         struct{ Category, Explanation string } `json:"stop_details"`
			}
			Usage *anthropicUsage
		}
		if err = json.Unmarshal(data, &e); err != nil {
			return
		}
		var b *block
		if e.Index >= 0 && e.Index < len(blocks) {
			b = blocks[e.Index]
		}
		switch {
		case e.Type == "message_start":
			seen(e.Message.Usage)
		case e.Type == "error":
			return chunk{Error: e.Error}, nil
		case e.Type == "content_block_start":
			b = &block{whole: slices.Clone(e.Block)}
			json.Unmarshal(e.Block, &b.head)
			blocks = append(blocks, b)
			if b.head["type"] == "tool_use" {
				id, _ := b.head["id"].(string)
				name, _ := b.head["name"].(string)
				return piece(callDelta(len(blocks)-1, id, name, ""), ""), nil
			}
		case e.Type == "content_block_delta" && b != nil:
			b.text.WriteString(e.Delta.Text + e.Delta.Thinking + e.Delta.Partial)
			b.sign.WriteString(e.Delta.Signature)
			d := delta{Content: e.Delta.Text, Reasoning: e.Delta.Thinking}
			if e.Delta.Partial != "" {
				d = callDelta(e.Index, "", "", e.Delta.Partial)
			}
			return piece(d, ""), nil
		case e.Type == "content_block_stop" && b != nil:
			text := b.text.String()
			switch b.head["type"] {
			case "text":
				b.head["text"] = text
			case "thinking":
				b.head["thinking"], b.head["signature"] = text, b.sign.String()
			case "tool_use":
				if b.head["input"] = json.RawMessage("{}"); json.Valid([]byte(text)) {
					b.head["input"] = json.RawMessage(text)
				}
				if text == "" {
					c = piece(callDelta(e.Index, "", "", "{}"), "")
				}
			default:
				return // whole from the start
			}
			b.whole, _ = json.Marshal(b.head)
			return c, nil
		case e.Type == "message_delta":
			if e.Usage != nil {
				seen(*e.Usage)
			}
			final, thought := use, false
			c = piece(delta{}, "")
			c.Usage = &final
			switch e.Delta.Stop {
			case "max_tokens", "model_context_window_exceeded":
				c.Choices[0].Finish = "length"
			case "refusal":
				return problem(strings.TrimSpace("the service declined to answer this. " + e.Delta.Details.Category + " " + e.Delta.Details.Explanation)), nil
			case "tool_use":
				for _, b := range blocks {
					thought = thought || b.head["type"] == "thinking" || b.head["type"] == "redacted_thinking"
					if b.head["type"] != "text" || strings.TrimSpace(b.text.String()) != "" {
						c.Replay = append(c.Replay, b.whole)
					}
				}
				if !thought {
					c.Replay = nil
				}
			}
			return c, nil
		}
		return
	}
}

// ---- OpenAI Responses ----

func responsesBody(q request, req map[string]any) (string, map[string]any) {
	out := map[string]any{"model": q.model, "stream": true, "store": false}
	input := []any{}
	add := func(item any) { input = append(input, item) }
	for _, m := range messagesOf(req) {
		text, images := parts(m["content"])
		switch m["role"] {
		case "system":
			out["instructions"] = text
		case "assistant":
			if raw, ok := m[replayKey].([]json.RawMessage); ok {
				for _, b := range raw {
					add(b)
				}
				continue
			}
			if text != "" {
				add(map[string]any{"role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": text}}})
			}
			for _, c := range callsOf(m) {
				add(map[string]any{"type": "function_call", "call_id": c.ID, "name": c.Function.Name, "arguments": string(argsJSON(c))})
			}
		case "tool":
			add(map[string]any{"type": "function_call_output", "call_id": m["tool_call_id"], "output": text})
		default:
			content := []any{map[string]string{"type": "input_text", "text": text}}
			for _, i := range images {
				content = append(content, map[string]string{"type": "input_image", "image_url": "data:" + i[0] + ";base64," + i[1]})
			}
			add(map[string]any{"role": "user", "content": content})
		}
	}
	out["input"] = input
	if tools := toolsOf(req); len(tools) > 0 {
		list := []any{}
		for _, t := range tools {
			list = append(list, map[string]any{"type": "function", "name": t.Function.Name, "description": t.Function.Description, "parameters": t.Function.Parameters, "strict": false})
		}
		out["tools"] = list
	}
	think := map[string]any{}
	carry(req, think, map[string]string{"reasoning_effort": "effort", "reasoning_summary": "summary"})
	if len(think) > 0 {
		out["reasoning"] = think
	}
	carry(req, out, map[string]string{"temperature": "temperature", "top_p": "top_p", "max_tokens": "max_output_tokens"})
	if s := schemaOf(req); s != nil {
		out["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": "reply", "schema": s}}
	}
	return "/v1/responses", out
}

func responsesEvents() func([]byte) (chunk, error) {
	var items []json.RawMessage
	inPieces := map[int]bool{} // calls whose arguments were streamed
	thought, called := false, false
	return func(data []byte) (c chunk, err error) {
		var e struct {
			Type, Delta, Code, Message string
			Index                      int `json:"output_index"`
			Part                       int `json:"summary_index"`
			Item                       json.RawMessage
			Response                   struct {
				Error      *struct{ Message string }
				Incomplete *struct{ Reason string } `json:"incomplete_details"`
				Usage      *struct {
					In      int `json:"input_tokens"`
					Out     int `json:"output_tokens"`
					Details struct {
						Cached int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
					OutDetails struct {
						Reasoning int `json:"reasoning_tokens"`
					} `json:"output_tokens_details"`
				}
			}
		}
		if err = json.Unmarshal(data, &e); err != nil {
			return
		}
		var item struct {
			Type, Name, Arguments string
			ID                    string `json:"call_id"`
		}
		if e.Item != nil {
			json.Unmarshal(e.Item, &item)
		}
		switch e.Type {
		case "response.output_text.delta", "response.refusal.delta":
			return piece(delta{Content: e.Delta}, ""), nil
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			return piece(delta{Reasoning: e.Delta}, ""), nil
		case "response.reasoning_summary_part.added":
			if e.Part > 0 {
				return piece(delta{Reasoning: "\n\n"}, ""), nil
			}
		case "response.output_item.added":
			if item.Type == "function_call" {
				return piece(callDelta(e.Index, item.ID, item.Name, ""), ""), nil
			}
		case "response.function_call_arguments.delta":
			inPieces[e.Index] = true
			return piece(callDelta(e.Index, "", "", e.Delta), ""), nil
		case "response.output_item.done":
			items = append(items, slices.Clone(e.Item))
			thought, called = thought || item.Type == "reasoning", called || item.Type == "function_call"
			if item.Type == "function_call" && !inPieces[e.Index] {
				return piece(callDelta(e.Index, "", "", item.Arguments), ""), nil
			}
		case "response.completed", "response.incomplete":
			c = piece(delta{}, "")
			if i := e.Response.Incomplete; i != nil {
				if i.Reason != "max_output_tokens" {
					return problem("the reply was cut off: " + i.Reason), nil
				}
				c.Choices[0].Finish = "length"
			}
			if u := e.Response.Usage; u != nil {
				c.Usage = &Usage{Prompt: u.In, Gen: u.Out}
				c.Usage.Details.Cached, c.Usage.GenDetails.Reasoning = u.Details.Cached, u.OutDetails.Reasoning
			}
			if thought && called {
				c.Replay = items
			}
			return c, nil
		case "response.failed":
			if x := e.Response.Error; x != nil {
				return problem(x.Message), nil
			}
			return problem("the reply failed"), nil
		case "error":
			return problem(cmp.Or(e.Message, e.Code, "unknown error")), nil
		}
		return
	}
}

// ---- Gemini ----

// Gemini refuses a call without the signature it gave out. For calls another model made there is none, and this
// text, from its documentation, stands in.
const noSignature = "context_engineering_is_the_way_to_go"

const ownID = "gen_" // starts an id made up here because the model gave none

func geminiBody(q request, req map[string]any) (string, map[string]any) {
	out := map[string]any{}
	msgs := turns{field: "parts", list: []map[string]any{}}
	words := func(role, text string) {
		if text != "" {
			msgs.add(role, map[string]any{"text": text})
		}
	}
	names := map[string]string{}
	for _, m := range messagesOf(req) {
		text, images := parts(m["content"])
		switch m["role"] {
		case "system":
			out["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": text}}}
		case "assistant":
			calls := callsOf(m)
			for _, c := range calls {
				names[c.ID] = c.Function.Name
			}
			if raw, ok := m[replayKey].([]json.RawMessage); ok {
				msgs.raw("model", raw)
				continue
			}
			words("model", text)
			for i, c := range calls {
				call := map[string]any{"name": c.Function.Name, "args": argsJSON(c)}
				if !strings.HasPrefix(c.ID, ownID) {
					call["id"] = c.ID
				}
				p := map[string]any{"functionCall": call}
				if i == 0 {
					p["thoughtSignature"] = noSignature
				}
				msgs.add("model", p)
			}
		case "tool":
			id, _ := m["tool_call_id"].(string)
			res := map[string]any{"name": names[id], "response": map[string]any{"result": text}}
			if !strings.HasPrefix(id, ownID) {
				res["id"] = id
			}
			msgs.add("user", map[string]any{"functionResponse": res})
		default:
			for _, i := range images {
				msgs.add("user", map[string]any{"inlineData": map[string]string{"mimeType": i[0], "data": i[1]}})
			}
			words("user", text)
		}
	}
	out["contents"] = msgs.list
	if tools := toolsOf(req); len(tools) > 0 {
		list := []any{}
		for _, t := range tools {
			list = append(list, map[string]any{"name": t.Function.Name, "description": t.Function.Description, "parametersJsonSchema": t.Function.Parameters})
		}
		out["tools"] = []any{map[string]any{"functionDeclarations": list}}
	}
	conf := map[string]any{}
	carry(req, conf, map[string]string{"temperature": "temperature", "top_p": "topP", "seed": "seed", "max_tokens": "maxOutputTokens", "stop": "stopSequences"})
	listed(conf, "stopSequences")
	if s := schemaOf(req); s != nil {
		conf["responseMimeType"], conf["responseJsonSchema"] = "application/json", s
	}
	if q.info.Think.Thinks {
		think := map[string]any{"includeThoughts": true}
		carry(req, think, map[string]string{"reasoning_effort": "thinkingLevel", capGemini: capGemini})
		if think[capGemini] == 0 {
			delete(think, "includeThoughts")
		}
		conf["thinkingConfig"] = think
	}
	if len(conf) > 0 {
		out["generationConfig"] = conf
	}
	return "/v1beta/models/" + url.PathEscape(q.model) + ":streamGenerateContent?alt=sse", out
}

func geminiEvents() func([]byte) (chunk, error) {
	var kept []json.RawMessage
	calls := 0
	return func(data []byte) (c chunk, err error) {
		var e struct {
			Candidates []struct {
				Content struct{ Parts []json.RawMessage }
				Finish  string `json:"finishReason"`
				Message string `json:"finishMessage"`
			}
			Feedback struct {
				Block string `json:"blockReason"`
			} `json:"promptFeedback"`
			Usage *struct {
				Prompt   int `json:"promptTokenCount"`
				Cached   int `json:"cachedContentTokenCount"`
				Out      int `json:"candidatesTokenCount"`
				Thoughts int `json:"thoughtsTokenCount"`
			} `json:"usageMetadata"`
			Error json.RawMessage
		}
		if err = json.Unmarshal(data, &e); err != nil {
			return
		}
		if e.Error != nil {
			return chunk{Error: e.Error}, nil
		}
		if e.Feedback.Block != "" {
			return problem("the service blocked this prompt: " + e.Feedback.Block), nil
		}
		if u := e.Usage; u != nil {
			c.Usage = &Usage{Prompt: u.Prompt, Gen: u.Out + u.Thoughts}
			c.Usage.Details.Cached, c.Usage.GenDetails.Reasoning = u.Cached, u.Thoughts
		}
		if len(e.Candidates) == 0 {
			return
		}
		var d delta
		for _, raw := range e.Candidates[0].Content.Parts {
			var p struct {
				Text    string
				Thought bool
				Call    *struct {
					ID, Name string
					Args     json.RawMessage
				} `json:"functionCall"`
			}
			if json.Unmarshal(raw, &p) != nil {
				continue
			}
			if p.Thought {
				d.Reasoning += p.Text
				continue
			}
			kept = append(kept, slices.Clone(raw))
			d.Content += p.Text
			if p.Call != nil {
				args := string(p.Call.Args)
				if args == "" || args == "null" {
					args = "{}"
				}
				d.Calls = append(d.Calls, callDelta(calls, cmp.Or(p.Call.ID, ownID+randID(4)), p.Call.Name, args).Calls...)
				calls++
			}
		}
		c.Choices = []choice{{Delta: d}}
		last := e.Candidates[0]
		switch last.Finish {
		case "":
			return c, nil
		case "STOP":
		case "MAX_TOKENS":
			c.Choices[0].Finish = "length"
		default:
			return problem("the reply was stopped: " + cmp.Or(last.Message, last.Finish)), nil
		}
		if calls > 0 {
			c.Replay = kept
		}
		return c, nil
	}
}
