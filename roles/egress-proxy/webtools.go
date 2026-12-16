package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// maxCheckedBody is the largest request a route with a deny takes: the body is held whole to be read before it is sent.
const maxCheckedBody = 8 << 20

// A provider can run a web tool itself: the request asks for it and the fetch leaves from the provider, not from the
// role. serverTools are the fields that ask for one, with the tool of the role's list that each is; anyWebTool is what
// reads the web whichever of them is denied, a remote MCP server for one. A tool is told by its type or by its own key,
// never by its name: a client-side tool may be called web_search.
const anyWebTool = ""

var serverTools = struct{ typePrefix, toolKey, bodyKey map[string]string }{
	// "type" of an entry of "tools", without OpenRouter's "openrouter:"; the rest of the type is a version
	typePrefix: map[string]string{"web_search": "WebSearch", "google_search": "WebSearch", "web_fetch": "WebFetch",
		"url_context": "WebFetch", "mcp": anyWebTool},
	// key of an entry of "tools" (Gemini), in fieldName's form
	toolKey: map[string]string{"googlesearch": "WebSearch", "googlesearchretrieval": "WebSearch", "urlcontext": "WebFetch"},
	// key at any other level, in fieldName's form
	// (preset is what the account saved at OpenRouter, its tools included; networkpolicy opens the network of a shell that
	// OpenAI hosts, which has none without it)
	bodyKey: map[string]string{"websearchoptions": "WebSearch", "mcpservers": anyWebTool, "preset": anyWebTool, "networkpolicy": anyWebTool},
}

// webModels are the models that read the web with no tool in the request, told by a part of their name: the suffix and the
// saved presets of OpenRouter, the search models of OpenAI and Perplexity, and the research ones.
var webModels = map[string]string{":online": "WebSearch", "@preset/": anyWebTool, "-search-preview": "WebSearch",
	"-search-api": "WebSearch", "perplexity/sonar": "WebSearch", "deep-research": anyWebTool}

// freeForm are the values a provider passes along without reading them as request fields: JSON schemas, a tool's
// arguments and its result. The key is "parent.key", or the key alone, in fieldName's form.
var freeForm = map[string]bool{"properties": true, "$defs": true, "definitions": true, "arguments": true, "result": true,
	"inputexamples": true, "content.input": true, "functioncall.args": true, "functionresponse.response": true}

// fieldName is a key as compared here: Gemini takes google_search and googleSearch, and a lenient parser any case.
func fieldName(k string) string { return strings.ToLower(strings.ReplaceAll(k, "_", "")) }

func (rt Route) denies(tool string) bool {
	return len(rt.Deny) > 0 && (tool == anyWebTool || slices.Contains(rt.Deny, tool))
}

// serverTool returns the first denied tool that the JSON value at dec asks the provider to run, "" if none. key is the
// member the value belongs to and parent the one that holds it; the items of an array have the array's. Every member is
// looked at, a repeated one too: parsers do not agree on which of the two counts.
func (rt Route) serverTool(dec *json.Decoder, parent, key string) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if tok != nil && tok != json.Delim('[') {
		if tool, ok := serverTools.toolKey[key]; ok && parent == "tools" && rt.denies(tool) {
			return key, nil
		}
		if tool, ok := serverTools.bodyKey[key]; ok && rt.denies(tool) {
			return key, nil
		}
	}
	switch v := tok.(type) {
	case string:
		switch {
		case parent == "tools" && key == "type":
			for prefix, tool := range serverTools.typePrefix {
				if strings.HasPrefix(strings.TrimPrefix(strings.ToLower(v), "openrouter:"), prefix) && rt.denies(tool) {
					return prefix, nil
				}
			}
		case parent == "plugins" && key == "id" && v == "web" && rt.denies("WebSearch"):
			return "web plugin", nil
		case key == "model" || key == "models" || key == "agent":
			for part, tool := range webModels {
				if strings.Contains(strings.ToLower(v), part) && rt.denies(tool) {
					return "a model that reads the web (" + part + ")", nil
				}
			}
		}
	case json.Delim:
		for dec.More() {
			p, k := parent, key
			if v == '{' {
				name, err := dec.Token()
				if err != nil {
					return "", err
				}
				p, k = key, fieldName(name.(string))
				if freeForm[k] || freeForm[p+"."+k] {
					if err := skipValue(dec); err != nil {
						return "", err
					}
					continue
				}
			}
			if found, err := rt.serverTool(dec, p, k); found != "" || err != nil {
				return found, err
			}
		}
		_, err = dec.Token() // the closing delimiter
	}
	return "", err
}

func skipValue(dec *json.Decoder) error {
	for depth := 0; ; {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

// checkedBody reads the whole request and returns it when it asks the provider for no denied tool. A body that cannot be
// read is refused on every path: an uploaded file can carry the requests of a batch. On a refusal status is the answer's;
// it is never 403, which the CLIs and the run take for a bad credential. The error never quotes the request.
func (rt Route) checkedBody(w http.ResponseWriter, r *http.Request) (body []byte, status int, err error) {
	var buf bytes.Buffer
	if r.ContentLength > 0 {
		buf.Grow(int(min(r.ContentLength, maxCheckedBody)) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(http.MaxBytesReader(w, r.Body, maxCheckedBody)); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("the request is over %d MB and cannot be checked for them", maxCheckedBody>>20)
		}
		return nil, http.StatusBadRequest, errors.New("the request could not be read whole to be checked for them")
	}
	if buf.Len() == 0 {
		return nil, 0, nil
	}
	if enc := r.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil, http.StatusUnsupportedMediaType, errors.New("the request is compressed and cannot be checked for them")
	}
	if !json.Valid(buf.Bytes()) { // Token alone lets some malformed documents through
		return nil, http.StatusUnsupportedMediaType, errors.New("the request is not JSON and cannot be checked for them")
	}
	found, err := rt.serverTool(json.NewDecoder(bytes.NewReader(buf.Bytes())), "", "")
	if err != nil {
		return nil, http.StatusBadRequest, errors.New("the request could not be checked for them")
	}
	if found != "" {
		return nil, http.StatusBadRequest, fmt.Errorf("the request asks for %s", found)
	}
	return buf.Bytes(), 0, nil
}
