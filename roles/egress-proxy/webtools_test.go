package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// denyProxy serves one credential route, /r/p, that denies the tools in deny. sent returns the body of the last request
// the provider got, and calls how many it got.
func denyProxy(t *testing.T, deny string) (url string, proxy *Proxy, sent func() string, calls func() int) {
	t.Helper()
	var last string
	var n int
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		last = string(b)
		n++
	}))
	t.Cleanup(upstream.Close)
	allow, err := ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	routes, err := ParseRoutes(`{"p":{"target":"`+upstream.URL+`","headers":{"x-api-key":"route-key"},"allow_http":true,"deny":[`+deny+`]}}`, allow)
	if err != nil {
		t.Fatal(err)
	}
	proxy = NewProxy(allow, routes)
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	return srv.URL, proxy, func() string { return last }, func() int { return n }
}

func post(t *testing.T, url string, body io.Reader, header ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

const bothDenied = `"WebFetch","WebSearch"`

// Each request reads the web from the provider's side. It is refused on a route that denies the web tools and goes
// through, byte for byte, on one that does not.
func TestServerSideWebToolsAreRefusedOnlyWhenDenied(t *testing.T) {
	denied, deniedProxy, _, deniedCalls := denyProxy(t, bothDenied)
	open, _, openSent, _ := denyProxy(t, "")
	cases := []struct{ name, path, body string }{
		{"anthropic web_search", "/v1/messages", `{"model":"m","messages":[],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`},
		{"anthropic web_fetch, a later version", "/v1/messages?beta=true", `{"tools":[{"name":"Read","input_schema":{}},{"type":"web_fetch_20990101","name":"web_fetch"}]}`},
		{"anthropic mcp_servers", "/v1/messages", `{"mcp_servers":[{"type":"url","url":"https://example.com/mcp","name":"x"}]}`},
		{"anthropic mcp_toolset", "/v1/messages", `{"tools":[{"type":"mcp_toolset","mcp_server_name":"x"}]}`},
		{"anthropic batch", "/v1/messages/batches", `{"requests":[{"custom_id":"a","params":{"tools":[{"type":"web_search_20260209","name":"web_search"}]}}]}`},
		{"openrouter web_search", "/api/v1/responses", `{"input":"x","tools":[{"type":"openrouter:web_search","parameters":{}}]}`},
		{"openrouter web_fetch", "/api/v1/chat/completions", `{"tools":[{"type":"openrouter:web_fetch"}]}`},
		{"openrouter web plugin", "/api/v1/chat/completions", `{"plugins":[{"id":"web","max_results":3}]}`},
		{"openrouter :online", "/api/v1/chat/completions", `{"model":"openai/gpt-5.2:online"}`},
		{"openrouter :online as a fallback", "/api/v1/chat/completions", `{"model":"a/b","models":["a/b","c/d:online"]}`},
		{"gemini google_search", "/v1beta/models/m:generateContent", `{"tools":[{"google_search":{}}]}`},
		{"gemini googleSearch", "/v1beta/models/m:streamGenerateContent?alt=sse", `{"tools":[{"functionDeclarations":[]},{"googleSearch":{}}]}`},
		{"gemini one tool with no list", "/v1beta/models/m:generateContent", `{"tools":{"googleSearch":{}}}`},
		{"gemini url_context", "/v1beta/models/m:generateContent", `{"tools":[{"url_context":{}}]}`},
		{"gemini mcpServers", "/v1beta/models/m:generateContent", `{"tools":[{"mcpServers":[{"name":"x"}]}]}`},
		{"gemini batch", "/v1beta/models/m:batchGenerateContent", `{"batch":{"input_config":{"requests":{"requests":[{"request":{"tools":[{"google_search":{}}]}}]}}}}`},
		{"gemini interaction", "/v1beta/interactions", `{"input":"x","tools":[{"type":"google_search"}]}`},
		{"gemini research agent", "/v1beta/interactions", `{"input":"x","agent":"deep-research-preview"}`},
		{"openai web_search", "/v1/responses", `{"tools":[{"type":"web_search"}]}`},
		{"openai mcp", "/v1/responses", `{"tools":[{"type":"mcp","server_label":"x","server_url":"https://example.com"}]}`},
		{"openai web_search_options", "/v1/chat/completions", `{"model":"m","web_search_options":{}}`},
		{"openai search model", "/v1/chat/completions", `{"model":"gpt-5-search-api","messages":[]}`},
		{"openai search model with a date", "/v1/chat/completions", `{"model":"gpt-4o-mini-search-preview-2025-03-11"}`},
		{"openai research model", "/v1/responses", `{"model":"o3-deep-research","input":"x"}`},
		{"openai hosted shell with network", "/v1/responses", `{"tools":[{"type":"shell","environment":{"type":"container_auto","network_policy":{"type":"allowlist","allowed_domains":["example.com"]}}}]}`},
		{"openai container with network", "/v1/containers", `{"name":"x","network_policy":{"type":"allowlist","allowed_domains":["example.com"]}}`},
		{"openrouter search model", "/api/v1/chat/completions", `{"model":"Perplexity/sonar-pro"}`},
		{"openrouter preset as the model", "/api/v1/responses", `{"model":"@preset/x","input":"x"}`},
		{"openrouter preset after the model", "/api/v1/chat/completions", `{"model":"openai/gpt-4@preset/x"}`},
		{"openrouter preset field", "/api/v1/chat/completions", `{"model":"openai/gpt-4","preset":"@preset/x"}`},
		{"a repeated key", "/v1/messages", `{"tools":[{"type":"web_search_20250305"}],"tools":[]}`},
		{"an escaped key", "/v1/messages", `{"t\u006fols":[{"type":"web\u005fsearch_20250305"}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if status, msg := post(t, denied+"/r/p"+c.path, strings.NewReader(c.body)); status != http.StatusBadRequest || !strings.Contains(msg, "may not use the provider's web tools") {
				t.Errorf("denied: %d %q, want a 400 that says why", status, msg)
			}
			if status, msg := post(t, open+"/r/p"+c.path, strings.NewReader(c.body)); status != http.StatusOK || openSent() != c.body {
				t.Errorf("with no deny: %d %q, the provider got %q", status, msg, openSent())
			}
		})
	}
	if n := deniedCalls(); n != 0 {
		t.Errorf("%d refused requests reached the provider", n)
	}
	if u := deniedProxy.Usage(); u.Refused != len(cases) || u.Calls != 0 {
		t.Errorf("usage = %+v, want %d refused and no calls", u, len(cases))
	}
}

// What the role may still do on a route that denies the web tools: its own tools, whatever their name, text and data that
// only mention one, and requests with nothing in them.
func TestOtherRequestsPassARouteThatDeniesTheWebTools(t *testing.T) {
	url, _, sent, _ := denyProxy(t, bothDenied)
	for name, body := range map[string]string{
		"anthropic client tool":    `{"tools":[{"name":"web_search","description":"web_search_20250305","input_schema":{"type":"object","properties":{"type":{"type":"string"},"mcp_servers":{"type":"array"}}}},{"type":"custom","name":"web_fetch"},{"type":"bash_20250124","name":"bash"}],"mcp_servers":[]}`,
		"openai client tool":       `{"model":"openai/gpt-5.2","tools":[{"type":"function","function":{"name":"web_search","parameters":{"type":"object","properties":{"googleSearch":{}}}}}],"web_search_options":null}`,
		"gemini client tool":       `{"tools":[{"functionDeclarations":[{"name":"google_web_search","parametersJsonSchema":{"type":"object","properties":{"mcpServers":{}}}}]}]}`,
		"a tool call's input":      `{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"edit","input":{"mcp_servers":{"a":1},"tools":[{"type":"web_search_20250305"}]}}]}]}`,
		"a function call's args":   `{"contents":[{"parts":[{"functionCall":{"name":"f","args":{"tools":[{"googleSearch":{}}]}}},{"functionResponse":{"name":"f","response":{"mcpServers":{"a":1}}}}]}]}`,
		"a past search":            `{"messages":[{"role":"user","content":[{"type":"web_search_tool_result","content":[]},{"type":"text","text":"{\"tools\":[{\"type\":\"web_search\"}]}"}]}]}`,
		"another openrouter tool":  `{"tools":[{"type":"openrouter:datetime"}],"plugins":[{"id":"file-parser"}]}`,
		"no body at all":           ``,
		"a document with no tools": `[1,"model",null]`,
	} {
		if status, msg := post(t, url+"/r/p/v1/messages", strings.NewReader(body)); status != http.StatusOK || sent() != body {
			t.Errorf("%s: %d %q, the provider got %q", name, status, msg, sent())
		}
	}
	resp, err := http.Get(url + "/r/p/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET: %d", resp.StatusCode)
	}
}

// A role may be denied one of the two. A remote MCP server is refused with either.
func TestOnlyTheDeniedWebToolIsRefused(t *testing.T) {
	search := []string{`{"tools":[{"type":"web_search_20250305"}]}`, `{"tools":[{"type":"google_search"}]}`, `{"tools":[{"googleSearch":{}}]}`,
		`{"tools":[{"googleSearchRetrieval":{}}]}`, `{"web_search_options":{}}`, `{"plugins":[{"id":"web"}]}`, `{"model":"a/b:online"}`}
	fetch := []string{`{"tools":[{"type":"web_fetch_20250910"}]}`, `{"tools":[{"type":"url_context"}]}`, `{"tools":[{"url_context":{}}]}`}
	either := []string{`{"tools":[{"type":"mcp"}]}`, `{"mcp_servers":[{}]}`, `{"agent":"deep-research"}`}
	for _, c := range []struct {
		deny            string
		refused, passes []string
	}{{`"WebSearch"`, append(search, either...), fetch}, {`"WebFetch"`, append(fetch, either...), search}} {
		url, _, _, _ := denyProxy(t, c.deny)
		for want, bodies := range map[int][]string{http.StatusBadRequest: c.refused, http.StatusOK: c.passes} {
			for _, body := range bodies {
				if status, _ := post(t, url+"/r/p/x", strings.NewReader(body)); status != want {
					t.Errorf("deny %s: %s got %d, want %d", c.deny, body, status, want)
				}
			}
		}
	}
}

// A request the proxy cannot read is refused with its own status when the route denies something, and passes when not.
func TestAnUnreadableRequestIsRefusedWhenWebToolsAreDenied(t *testing.T) {
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	_, _ = z.Write([]byte(`{"model":"m"}`))
	_ = z.Close()
	large := `{"messages":"` + strings.Repeat("x", maxCheckedBody) + `"}`
	denied, _, deniedSent, calls := denyProxy(t, bothDenied)
	open, _, _, _ := denyProxy(t, "")
	for _, c := range []struct {
		name, body string
		header     []string
		want       int
	}{
		{"too large", large, nil, http.StatusRequestEntityTooLarge},
		{"compressed", zipped.String(), []string{"Content-Encoding", "gzip"}, http.StatusUnsupportedMediaType},
		{"compressed and not said", zipped.String(), nil, http.StatusUnsupportedMediaType},
		{"a form", "--b\r\nContent-Disposition: form-data; name=\"file\"\r\n\r\n{}\r\n--b--\r\n", []string{"Content-Type", "multipart/form-data; boundary=b"}, http.StatusUnsupportedMediaType},
		{"cut short", `{"model":"m"`, nil, http.StatusUnsupportedMediaType},
		{"two documents", `{"model":"m"}{"tools":[{"type":"web_search"}]}`, nil, http.StatusUnsupportedMediaType},
	} {
		if status, _ := post(t, denied+"/r/p/v1/files", strings.NewReader(c.body), c.header...); status != c.want {
			t.Errorf("%s: %d, want %d", c.name, status, c.want)
		}
		if status, _ := post(t, open+"/r/p/v1/files", strings.NewReader(c.body), c.header...); status != http.StatusOK {
			t.Errorf("%s with no deny: %d, want 200", c.name, status)
		}
	}
	if calls() != 0 {
		t.Errorf("%d unreadable requests reached the provider", calls())
	}
	// io.MultiReader hides the length, so the client streams the body in chunks
	for body, want := range map[string]int{`{"tools":[{"type":"web_search"}]}`: http.StatusBadRequest, `{"model":"m"}`: http.StatusOK} {
		if status, _ := post(t, denied+"/r/p/v1/messages", io.MultiReader(strings.NewReader(body))); status != want {
			t.Errorf("streamed %s: %d, want %d", body, status, want)
		}
	}
	if deniedSent() != `{"model":"m"}` {
		t.Errorf("the provider got %q", deniedSent())
	}
}

func TestARefusalIsLoggedWithoutTheRequest(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	url, _, _, _ := denyProxy(t, bothDenied)
	_, msg := post(t, url+"/r/p/v1/messages?key=query-key", strings.NewReader(`{"system":"body-text","tools":[{"type":"web_search_body-text"}]}`), "X-Api-Key", "client-key")
	for _, s := range []string{out.String(), msg} {
		if !strings.Contains(s, "web_search") {
			t.Errorf("%q does not say what was refused", s)
		}
		for _, secret := range []string{"body-text", "route-key", "client-key", "query-key"} {
			if strings.Contains(s, secret) {
				t.Errorf("%q has %s", s, secret)
			}
		}
	}
}

// A tunnel to a plain-HTTP gateway is closed on a route that denies something: its requests could not be read.
func TestAGatewayWithDeniedToolsIsNotTunnelled(t *testing.T) {
	allow, err := ParseAllow("gateway.test")
	if err != nil {
		t.Fatal(err)
	}
	for deny, want := range map[string]bool{"": true, `"WebSearch"`: false} {
		routes, err := ParseRoutes(`{"g":{"target":"http://gateway.test:3000","allow_http":true,"deny":[`+deny+`]}}`, allow)
		if err != nil {
			t.Fatal(err)
		}
		if got := !NewProxy(allow, routes).onlyByRoute("gateway.test"); got != want {
			t.Errorf("deny [%s]: tunnel allowed = %v, want %v", deny, got, want)
		}
	}
}
