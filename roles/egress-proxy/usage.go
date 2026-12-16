package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const usagePath = "/__a2dlc/usage"

// UsageSummary holds proxy-verified LLM call, token, and USD spend counters. InputTokens is the whole prompt, cache
// included, as in the run ledger. USD only has what the provider put in its answers: OpenRouter does, Anthropic does not.
type UsageSummary struct {
	Calls                    int     `json:"calls"`
	InputTokens              int     `json:"input_tokens"`
	OutputTokens             int     `json:"output_tokens"`
	CacheReadInputTokens     int     `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int     `json:"cache_creation_input_tokens"`
	USD                      float64 `json:"usd"`
	// Unparsed counts responses from which no usage could be read: their spend is missing from the totals.
	Unparsed int `json:"unparsed"`
	// Refused counts the requests a route's Deny stopped: they reached no provider and are not in Calls.
	Refused int `json:"refused"`
}

type usageTracker struct {
	mu      sync.Mutex
	summary UsageSummary
}

func (u *usageTracker) add(r UsageSummary) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.summary.Calls += r.Calls
	u.summary.InputTokens += r.InputTokens
	u.summary.OutputTokens += r.OutputTokens
	u.summary.CacheReadInputTokens += r.CacheReadInputTokens
	u.summary.CacheCreationInputTokens += r.CacheCreationInputTokens
	u.summary.USD += r.USD
	u.summary.Unparsed += r.Unparsed
	u.summary.Refused += r.Refused
}

type usageFields struct {
	InputTokens              int     `json:"input_tokens"`
	OutputTokens             int     `json:"output_tokens"`
	PromptTokens             int     `json:"prompt_tokens"`
	CompletionTokens         int     `json:"completion_tokens"`
	CacheReadInputTokens     int     `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int     `json:"cache_creation_input_tokens"`
	Cost                     float64 `json:"cost"`
}

// usageMetadata is Gemini's. Its prompt has the cache in it, and it counts the thinking and the prompts of its own tools
// apart from the answer and the prompt.
type usageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	ToolUsePromptTokenCount int `json:"toolUsePromptTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
}

// recordPayload reads the usage found in one JSON document of the response. The documents of one response repeat their
// counters or grow them (Anthropic's message_start and message_delta), so the response keeps the highest of each.
func (s *streamUsageInspector) recordPayload(b []byte) {
	var parsed struct {
		Usage   *usageFields `json:"usage"`
		Message *struct {
			Usage *usageFields `json:"usage"`
		} `json:"message"`
		UsageMetadata *usageMetadata `json:"usageMetadata"`
	}
	if json.Unmarshal(b, &parsed) != nil {
		return
	}
	u := parsed.Usage
	if u == nil && parsed.Message != nil {
		u = parsed.Message.Usage
	}
	if g := parsed.UsageMetadata; u == nil && g != nil {
		u = &usageFields{PromptTokens: g.PromptTokenCount + g.ToolUsePromptTokenCount, CacheReadInputTokens: g.CachedContentTokenCount,
			CompletionTokens: g.CandidatesTokenCount + g.ThoughtsTokenCount}
	}
	if u == nil {
		return
	}
	s.found = true
	in := u.PromptTokens
	if in == 0 { // Anthropic's input_tokens leaves the cache out
		in = u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	}
	s.seen.InputTokens = max(s.seen.InputTokens, in)
	s.seen.OutputTokens = max(s.seen.OutputTokens, u.OutputTokens, u.CompletionTokens)
	s.seen.CacheReadInputTokens = max(s.seen.CacheReadInputTokens, u.CacheReadInputTokens)
	s.seen.CacheCreationInputTokens = max(s.seen.CacheCreationInputTokens, u.CacheCreationInputTokens)
	s.seen.USD = max(s.seen.USD, u.Cost)
}

func (u *usageTracker) snapshot() UsageSummary {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.summary
}

// Usage returns the proxy-verified token and USD usage recorded so far.
func (p *Proxy) Usage() UsageSummary {
	if p.usage == nil {
		return UsageSummary{}
	}
	return p.usage.snapshot()
}

type streamUsageInspector struct {
	tracker *usageTracker
	isSSE   bool
	buf     bytes.Buffer
	tail    []byte
	total   int
	lineBuf bytes.Buffer
	seen    UsageSummary // of this response
	found   bool
}

func (s *streamUsageInspector) write(chunk []byte) {
	if s.tracker == nil || len(chunk) == 0 {
		return
	}
	if s.isSSE {
		s.lineBuf.Write(chunk)
		for {
			b := s.lineBuf.Bytes()
			idx := bytes.IndexByte(b, '\n')
			if idx < 0 {
				break
			}
			line := strings.TrimSpace(string(b[:idx]))
			s.lineBuf.Next(idx + 1)
			if strings.HasPrefix(line, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if payload != "" && payload != "[DONE]" {
					s.recordPayload([]byte(payload))
				}
			}
		}
		return
	}
	s.total += len(chunk)
	if s.buf.Len() < maxHeadBuf {
		rem := maxHeadBuf - s.buf.Len()
		if len(chunk) > rem {
			s.buf.Write(chunk[:rem])
		} else {
			s.buf.Write(chunk)
		}
	}
	// Keep the last maxTailBuf bytes of the whole body: providers put `usage` after the content.
	s.tail = append(s.tail, chunk...)
	if len(s.tail) > 2*maxTailBuf {
		s.tail = append(s.tail[:0], s.tail[len(s.tail)-maxTailBuf:]...)
	}
}

// Non-streamed bodies are held as a head (parsed whole when the body fits in it) and a tail window.
const (
	maxHeadBuf = 256 * 1024
	maxTailBuf = 64 * 1024
)

// trailingUsage returns the last `"usage":{...}` object of a JSON body tail, or Gemini's `"usageMetadata":{...}`, as a
// one-key document. Either name unescaped can only be an object key: inside strings the quotes are escaped.
func trailingUsage(tail []byte) []byte {
	if doc := trailingObject(tail, `"usage"`); doc != nil {
		return doc
	}
	return trailingObject(tail, `"usageMetadata"`)
}

func trailingObject(tail []byte, name string) []byte {
	key := []byte(name)
	for end := len(tail); end > 0; {
		i := bytes.LastIndex(tail[:end], key)
		if i < 0 {
			return nil
		}
		end = i
		rest := bytes.TrimLeft(tail[i+len(key):], " \t\r\n")
		if len(rest) == 0 || rest[0] != ':' {
			continue
		}
		rest = bytes.TrimLeft(rest[1:], " \t\r\n")
		if len(rest) == 0 || rest[0] != '{' {
			continue
		}
		var obj json.RawMessage
		if json.NewDecoder(bytes.NewReader(rest)).Decode(&obj) != nil {
			continue
		}
		return append(append([]byte("{"+name+":"), obj...), '}')
	}
	return nil
}

// start counts the call and reads the cost OpenRouter may put in a header, which is the one its body repeats.
func (s *streamUsageInspector) start(resp *http.Response) {
	if s.tracker == nil {
		return
	}
	s.tracker.add(UsageSummary{Calls: 1})
	if usd, err := strconv.ParseFloat(strings.TrimSpace(resp.Header.Get("X-OpenRouter-Cost")), 64); err == nil && usd > 0 {
		s.seen.USD = usd
	}
}

func (s *streamUsageInspector) finish() {
	if s.tracker == nil {
		return
	}
	if s.isSSE {
		if rem := strings.TrimSpace(s.lineBuf.String()); strings.HasPrefix(rem, "data:") {
			s.recordPayload([]byte(strings.TrimSpace(strings.TrimPrefix(rem, "data:"))))
		}
	} else if s.total > 0 && s.total <= maxHeadBuf {
		s.recordPayload(s.buf.Bytes())
	} else if doc := trailingUsage(s.tail); doc != nil {
		s.recordPayload(doc)
	}
	if !s.found && (s.isSSE || s.total > 0) {
		s.seen.Unparsed = 1
	}
	s.tracker.add(s.seen)
}
