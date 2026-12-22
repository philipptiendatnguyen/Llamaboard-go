// Live numbers for a reply while it streams.
package main

import (
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	sampleEvery = 100 * time.Millisecond // shortest span a speed is measured over
	smoothing   = time.Second            // time constant of the average
	settle      = 300 * time.Millisecond // the first burst of tokens is not a peak
)

// Live is what the page shows while a reply is being written.
type Live struct {
	TPS       float64 `json:"tps"`
	Peak      float64 `json:"peak"`
	TTFTMs    int64   `json:"ttft_ms"`
	ElapsedMs int64   `json:"elapsed_ms"`
	PromptN   int     `json:"prompt_n"`
	CacheN    int     `json:"cache_n"`
	GenN      int     `json:"gen_n"`
	Chars     int     `json:"chars"`
	ReasonN   int     `json:"reason_n"`
	ReasonMs  int64   `json:"reason_ms"`
	Thinking  bool    `json:"thinking"`
	Source    string  `json:"source,omitempty"` // client: tokens counted here because the server sends no timings
}

// meter turns stream progress into those numbers. now is time.Now outside tests.
type meter struct {
	Live
	now          func() time.Time
	start, first time.Time
	last         time.Time // newest token
	mark         time.Time // start of the running sample
	markN        int
	sent         time.Time
	think        thinkScan
	thinkFrom    time.Time
}

func newMeter(now func() time.Time) *meter {
	return &meter{now: now, start: now(), Live: Live{Source: "client"}}
}

// add records one chunk. calls is its part of the tool calls. t is nil when the server sends no timings with it.
func (m *meter) add(text, reasoning, calls string, t *Timings) {
	now, before := m.now(), m.GenN
	fresh := text+reasoning+calls != ""
	if t != nil && t.PredN > 0 {
		m.GenN, m.Source = int(t.PredN), ""
	} else if fresh && m.Source == "client" {
		m.GenN++ // servers without timings send one token per chunk
	}
	if t != nil {
		m.PromptN, m.CacheN = int(t.PromptN), int(t.CacheN)
	}
	if !fresh {
		return
	}
	m.last = now
	m.Chars += utf8.RuneCountInString(text) + utf8.RuneCountInString(reasoning) + utf8.RuneCountInString(calls)
	if m.first.IsZero() {
		m.first, m.mark, m.markN = now, now, m.GenN
		m.TTFTMs = max(1, now.Sub(m.start).Milliseconds())
	}
	was := m.Thinking
	m.Thinking = reasoning != "" || m.think.feed(text)
	switch {
	case m.Thinking && !was:
		m.thinkFrom = now
	case was && !m.Thinking:
		m.ReasonMs += now.Sub(m.thinkFrom).Milliseconds()
	}
	if m.Thinking {
		m.ReasonN += max(0, m.GenN-before)
	}
	if span := now.Sub(m.mark); span >= sampleEvery {
		rate := float64(m.GenN-m.markN) / span.Seconds()
		if m.TPS == 0 {
			m.TPS = rate
		} else {
			m.TPS += (1 - math.Exp(-span.Seconds()/smoothing.Seconds())) * (rate - m.TPS)
		}
		if now.Sub(m.first) >= settle {
			m.Peak = max(m.Peak, m.TPS)
		}
		m.mark, m.markN = now, m.GenN
	}
}

// due reports whether it is time to show the numbers again.
func (m *meter) due() (Live, bool) {
	now := m.now()
	if now.Sub(m.sent) < sampleEvery {
		return Live{}, false
	}
	m.sent = now
	l := m.Live
	l.ElapsedMs = now.Sub(m.start).Milliseconds()
	if l.Thinking {
		l.ReasonMs += now.Sub(m.thinkFrom).Milliseconds()
	}
	return l, true
}

// stats closes the books on a reply. t holds the server's last timings, usage what it billed.
func (m *meter) stats(t Timings, usage *Usage) *Stats {
	if m.Thinking {
		m.ReasonMs += m.last.Sub(m.thinkFrom).Milliseconds()
		m.Thinking = false
	}
	s := &Stats{PromptN: m.PromptN, CacheN: m.CacheN, GenN: m.GenN, PromptPS: t.PromptPS, GenPS: t.PredPS,
		TTFTMs: m.TTFTMs, ElapsedMs: max(m.TTFTMs, m.now().Sub(m.start).Milliseconds()), PeakPS: m.Peak,
		ReasonN: m.ReasonN, ReasonMs: m.ReasonMs, Chars: m.Chars, Source: m.Source}
	if m.Source == "client" && usage != nil && usage.Gen > 0 {
		if m.GenN > 0 && m.ReasonN > 0 { // some servers put several tokens into a chunk
			s.ReasonN = min(usage.Gen, m.ReasonN*usage.Gen/m.GenN)
		}
		s.GenN, s.CacheN = usage.Gen, usage.Details.Cached
		s.PromptN = max(0, usage.Prompt-s.CacheN)
	}
	if usage != nil && usage.GenDetails.Reasoning > 0 {
		s.ReasonN = usage.GenDetails.Reasoning
	}
	if span := m.last.Sub(m.first).Seconds(); s.GenPS == 0 && span > 0 && s.GenN > 1 {
		s.GenPS = float64(s.GenN-1) / span
	}
	if s.GenN < 2 { // the time between tokens is what makes a speed
		s.GenPS = 0
	}
	s.PeakPS = max(s.PeakPS, s.GenPS) // short replies have no samples
	return s
}

// Usage is the token count at the end of an OpenAI-style stream.
type Usage struct {
	Prompt  int `json:"prompt_tokens"`
	Gen     int `json:"completion_tokens"`
	Details struct {
		Cached int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	GenDetails struct {
		Reasoning int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

const thinkOpen, thinkClose = "<think>", "</think>"

// thinkScan follows a reply that carries its reasoning inline as <think>…</think>.
type thinkScan struct {
	state int // 0 at the start, 1 inside, 2 after
	tail  string
}

// feed takes the next piece of text and reports whether the reply is still inside its reasoning.
func (t *thinkScan) feed(text string) bool {
	switch t.state {
	case 0:
		t.tail += text
		s := strings.TrimLeft(t.tail, " \t\r\n")
		switch {
		case strings.HasPrefix(s, thinkOpen):
			t.state, t.tail = 1, ""
			return t.feed(s[len(thinkOpen):])
		case !strings.HasPrefix(thinkOpen, s):
			t.state, t.tail = 2, ""
		}
	case 1:
		t.tail += text
		if strings.Contains(t.tail, thinkClose) {
			t.state, t.tail = 2, ""
			return false
		}
		t.tail = t.tail[max(0, len(t.tail)-len(thinkClose)):]
		return true
	}
	return false
}

// cutThink separates inline reasoning from the answer. A block that never closed is all reasoning.
func cutThink(content string) (reasoning, answer string) {
	s := strings.TrimLeft(content, " \t\r\n")
	if !strings.HasPrefix(s, thinkOpen) {
		return "", content
	}
	reasoning, answer, _ = strings.Cut(s[len(thinkOpen):], thinkClose)
	return strings.TrimSpace(reasoning), strings.TrimLeft(answer, "\r\n")
}
