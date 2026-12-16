# Mock model for e2e/role_tools.sh: answers in the dialect of the request (Anthropic, Gemini or OpenAI-compatible) with one
# final JSON, and writes the names of the tools each request offered to /tmp/tools.jsonl. No model, no network.
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ANSWER = json.dumps({"status": "ok", "reason": None, "files": [], "payload": {"summary": "probe", "files_changed": []}})


def offered(req):
    names = []
    for t in req.get("tools") or []:
        if "functionDeclarations" in t:
            names += [f["name"] for f in t["functionDeclarations"]]
        else:
            names.append(t.get("name") or (t.get("function") or {}).get("name") or ",".join(t))
    return sorted(names)


class H(BaseHTTPRequestHandler):
    def log_message(self, *a): pass

    def reply(self, body, kind="application/json"):
        self.send_response(200); self.send_header("content-type", kind); self.end_headers(); self.wfile.write(body.encode())

    def do_HEAD(self): self.reply("")
    def do_GET(self): self.reply('{"data": []}')

    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers.get("content-length", 0))) or b"{}")
        if "ount" in self.path and "oken" in self.path:  # countTokens, count_tokens
            return self.reply('{"totalTokens": 10, "input_tokens": 10}')
        with open("/tmp/tools.jsonl", "a") as f:
            f.write(json.dumps(offered(req)) + "\n")
        sse = lambda events: self.reply("".join(events), "text/event-stream")
        data = lambda o: f"data: {json.dumps(o)}\n\n"
        if "enerateContent" in self.path:
            return sse([data({"candidates": [{"content": {"role": "model", "parts": [{"text": ANSWER}]}, "finishReason": "STOP", "index": 0}],
                              "usageMetadata": {"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15}})])
        if "/messages" in self.path:
            msg = {"id": "msg_1", "type": "message", "role": "assistant", "model": "mock", "content": [], "stop_reason": None,
                   "stop_sequence": None, "usage": {"input_tokens": 10, "output_tokens": 1}}
            events = [{"type": "message_start", "message": msg},
                      {"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}},
                      {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": ANSWER}},
                      {"type": "content_block_stop", "index": 0},
                      {"type": "message_delta", "delta": {"stop_reason": "end_turn", "stop_sequence": None}, "usage": {"output_tokens": 5}},
                      {"type": "message_stop"}]
            return sse([f"event: {e['type']}\n" + data(e) for e in events])
        base = {"id": "c1", "object": "chat.completion.chunk", "created": 1, "model": "mock-1"}
        sse([data({**base, "choices": [{"index": 0, "delta": {"role": "assistant", "content": ANSWER}, "finish_reason": None}]}),
             data({**base, "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}]}),
             data({**base, "choices": [], "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}}), "data: [DONE]\n\n"])


ThreadingHTTPServer(("127.0.0.1", 8000), H).serve_forever()
