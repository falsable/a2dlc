package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProxyUsageAccountingJSONAndSSEAndEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":25,\"cost\":0.004}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":50,"output_tokens":10,"cache_read_input_tokens":5,"cost":0.002}}`))
	}))
	defer upstream.Close()

	allow, err := ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := ParseRoutes(`{"llm":{"target":"`+upstream.URL+`","allow_http":true}}`, allow)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProxy(allow, routes)
	srv := httptest.NewServer(p)
	defer srv.Close()

	// 1. JSON call
	resp1, err := http.Post(srv.URL+"/r/llm/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()

	// 2. SSE call
	resp2, err := http.Post(srv.URL+"/r/llm/stream", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()

	// 3. Query /__a2dlc/usage
	uResp, err := http.Get(srv.URL + "/__a2dlc/usage")
	if err != nil {
		t.Fatal(err)
	}
	defer uResp.Body.Close()
	var got UsageSummary
	if err := json.NewDecoder(uResp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Calls != 2 || got.InputTokens != 155 || got.OutputTokens != 35 || got.CacheReadInputTokens != 5 {
		t.Fatalf("usage = %+v", got)
	}
	if got.USD < 0.0059 || got.USD > 0.0061 {
		t.Fatalf("USD = %v, want ~0.006", got.USD)
	}
}

// Anthropic's stream reports its usage twice: message_start has the prompt, message_delta the final output and the prompt
// again. It is one call, and its input_tokens leaves the cache out while the ledger's is the whole prompt.
func TestProxyUsageReadsAnAnthropicStreamOnce(t *testing.T) {
	got := proxyUsage(t, "text/event-stream", `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5,"output_tokens":1}}}

event: message_delta
data: {"type":"message_delta","usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5,"output_tokens":40}}

`)
	want := map[string]float64{"calls": 1, "input_tokens": 115, "cache_read_input_tokens": 100, "cache_creation_input_tokens": 5,
		"output_tokens": 40, "usd": 0, "unparsed": 0}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestProxyUsageCountsAStreamWithoutUsageAsUnparsed(t *testing.T) {
	got := proxyUsage(t, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
	if got["calls"] != float64(1) || got["unparsed"] != float64(1) {
		t.Fatalf("usage = %v, want calls=1 unparsed=1", got)
	}
}

// Clients accept compressed answers, and a provider that compressed one would hide its usage from the proxy.
func TestProxyUsageReadsTheAnswerToAClientThatAcceptsCompression(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := io.Writer(w)
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			defer gz.Close()
			body = gz
		}
		_, _ = io.WriteString(body, `{"usage":{"input_tokens":7,"output_tokens":3}}`)
	}))
	defer upstream.Close()
	allow, err := ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := ParseRoutes(`{"llm":{"target":"`+upstream.URL+`","allow_http":true}}`, allow)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProxy(allow, routes)
	srv := httptest.NewServer(p)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/r/llm/v1/messages", "application/json", strings.NewReader("{}")) // Go's client asks for gzip
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if got := p.Usage(); got.InputTokens != 7 || got.OutputTokens != 3 || got.Unparsed != 0 {
		t.Fatalf("usage = %+v", got)
	}
}

// -usage is what the launcher runs inside the proxy's container.
func TestPrintUsageWritesTheTotals(t *testing.T) {
	srv := httptest.NewServer(NewProxy(nil, nil))
	defer srv.Close()
	var out bytes.Buffer
	if err := printUsage(&out, srv.URL); err != nil {
		t.Fatal(err)
	}
	var got UsageSummary
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got != (UsageSummary{}) {
		t.Fatalf("-usage wrote %q (%v)", out.String(), err)
	}
}

// proxyUsage sends one POST through a proxy whose upstream answers with body,
// then returns the raw /__a2dlc/usage document.
func proxyUsage(t *testing.T, contentType, body string) map[string]any {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()
	allow, err := ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := ParseRoutes(`{"llm":{"target":"`+upstream.URL+`","allow_http":true}}`, allow)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewProxy(allow, routes))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/r/llm/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	uResp, err := http.Get(srv.URL + "/__a2dlc/usage")
	if err != nil {
		t.Fatal(err)
	}
	defer uResp.Body.Close()
	var got map[string]any
	if err := json.NewDecoder(uResp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestProxyUsageLongJSONCompletionKeepsTrailingUsage(t *testing.T) {
	// Providers put `usage` after the content, so a 300 KB completion pushes it past the head buffer.
	body := `{"choices":[{"message":{"content":"` + strings.Repeat("x", 300*1024) +
		`"}}],"usage":{"prompt_tokens":120,"completion_tokens":75000,"cost":0.40,"prompt_tokens_details":{"cached_tokens":3}}}`
	got := proxyUsage(t, "application/json", body)
	if got["calls"] != float64(1) || got["input_tokens"] != float64(120) || got["output_tokens"] != float64(75000) {
		t.Fatalf("usage = %v", got)
	}
	if usd, _ := got["usd"].(float64); usd < 0.3999 || usd > 0.4001 {
		t.Fatalf("USD = %v, want 0.40", got["usd"])
	}
	if got["unparsed"] != float64(0) {
		t.Fatalf("unparsed = %v, want 0", got["unparsed"])
	}
}

func TestProxyUsageIgnoresUsageLookalikeInsideContent(t *testing.T) {
	// The only real usage is the trailing one; the escaped text inside the content must not win.
	fake := `\"usage\":{\"prompt_tokens\":9999,\"cost\":9}`
	body := `{"choices":[{"message":{"content":"` + strings.Repeat("y", 300*1024) + fake +
		`"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"cost":0.01}}`
	got := proxyUsage(t, "application/json", body)
	if got["input_tokens"] != float64(1) || got["output_tokens"] != float64(2) {
		t.Fatalf("usage = %v", got)
	}
}

func TestProxyUsageCountsResponsesWithoutParsableUsage(t *testing.T) {
	cases := map[string]string{
		"not json":                 "upstream exploded",
		"long body without usage":  `{"choices":[{"message":{"content":"` + strings.Repeat("z", 300*1024) + `"}}]}`,
		"short body without usage": `{"error":{"message":"rate limited"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got := proxyUsage(t, "application/json", body)
			if got["calls"] != float64(1) || got["unparsed"] != float64(1) {
				t.Fatalf("usage = %v, want calls=1 unparsed=1", got)
			}
			if got["usd"] != float64(0) {
				t.Fatalf("usd = %v, want 0", got["usd"])
			}
		})
	}
}

// Gemini names its usage usageMetadata, repeats it in every event of a stream, and counts the thinking apart from the
// answer and its tools' prompts apart from the prompt.
func TestProxyUsageReadsGemini(t *testing.T) {
	last := `"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":60,"toolUsePromptTokenCount":7,"candidatesTokenCount":20,"thoughtsTokenCount":5,"totalTokenCount":132}`
	for name, c := range map[string]struct{ contentType, body string }{
		"stream":    {"text/event-stream", `data: {"candidates":[],"usageMetadata":{"promptTokenCount":100,"totalTokenCount":100}}` + "\r\n\r\n" + `data: {"candidates":[],` + last + "}\r\n\r\n"},
		"body":      {"application/json", `{"candidates":[],` + last + `,"modelVersion":"m"}`},
		"long body": {"application/json", `{"candidates":[{"text":"` + strings.Repeat("x", maxHeadBuf) + ` \"usageMetadata\":{}"}],` + last + `}`},
	} {
		got := proxyUsage(t, c.contentType, c.body)
		for k, v := range map[string]float64{"calls": 1, "input_tokens": 107, "cache_read_input_tokens": 60, "output_tokens": 25, "unparsed": 0} {
			if got[k] != v {
				t.Errorf("%s: %s = %v, want %v", name, k, got[k], v)
			}
		}
	}
}
