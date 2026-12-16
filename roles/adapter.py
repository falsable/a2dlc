#!/usr/bin/env python3
"""Generic adapter for the LLM roles of `a2dlc run` (A2-DLC protocol §3).

The core launches this script inside the role's container (image a2dlc-roles) with:
  /in          read-only: request.json (role-request) and the artifacts the policy lets this role see
  /out         empty and writable: response.json (role-response) and the files the role delivers go here, and with claude
               or acp stream.jsonl, the CLI's event stream (also when the call is cut off at the cap)
  /work        only for builders: writable copy of the tree (cwd)
  A2DLC_REQUEST, A2DLC_RESPONSE, A2DLC_ROLE, A2DLC_STAGE   set by the core
  A2DLC_TIMEOUT_S   role cap in seconds (roles.<role>.timeout_s): the CLI is cut a little earlier, with an error
  A2DLC_SESSION     only for builders: a folder that outlives the container, one per builder and run. With claude the
                    session is kept there (CLAUDE_CONFIG_DIR), so the next round resumes it instead of starting over; the
                    session's spend so far is kept there too, so each round reports only its own cost
and the provider credential arrives through --env-file: with claude, gemini or acp only the agent's CLI reads it, never
this script; with openrouter or entropos this script is the HTTP client and sends the key in the header, never writing it out.

What it does: builds the prompt (role instructions + request.json + each file in /in), calls the headless CLI chosen
with A2DLC_LLM (claude | gemini | acp | openrouter | entropos; default claude), requires the model to return ONE JSON object
  {"status": "ok"|"refused", "reason": str|null, "files": [{"path", "content"}], "payload": {...}}
and translates it into /out/response.json. The model's files are written under /out/tests/<path> (saboteur) or
/out/files/<path> (the others). For the saboteur, payload.test_files is computed by this script from the sha256 of what it wrote.

Optional variables (roles.<role>.env can set them):
  A2DLC_LLM             claude | gemini | acp | openrouter | entropos. acp runs any Agent Client Protocol agent (Gemini
                        CLI, OpenCode, codex-acp, claude-agent-acp, ...) through acpx, the headless ACP client: one
                        stateless `exec`, the prompt on stdin, the raw ACP messages as the stream, the USD cost from the
                        last usage_update, or, when a turn is cut before it ends, from the steps OpenCode stored in
                        its sqlite under HOME. openrouter and entropos call the OpenAI/Entropos
                        API (chat/completions) with the API key from the --env-file. A builder with openrouter or
                        entropos has no tools: it receives in the prompt the files of /work (text, up to the limits below)
                        and delivers in "files" the full content of each file it changes or creates; this script writes
                        them to /work and answers with files [] and payload {summary, files_changed} like any builder.
  A2DLC_WORKDIR         TESTS ONLY: folder that replaces /work.
  A2DLC_MODEL           model passed to the CLI (--model / -m); without it, the CLI's default. With openrouter it is
                        the model id (default anthropic/claude-haiku-4.5). With entropos it is the routing model
                        (default entropos-auto).
  A2DLC_OPENROUTER_URL  TESTS ONLY: URL that replaces https://openrouter.ai/api/v1/chat/completions
  A2DLC_ENTROPOS_URL    URL that replaces http://host.docker.internal:3000/v1/chat/completions
  A2DLC_PROMPTS_DIR     prompts folder (default prompts/ next to this file)
  A2DLC_LLM_CMD         TESTS ONLY: command (split as a shell would) that replaces the CLI executable; it receives the
                        same arguments and the prompt on stdin. roles/tests/fake_cli.py uses it to test the adapter
                        without network or credentials.
  A2DLC_ACP_AGENT       with acp, required: the agent's command as `acpx --agent` takes it (for example
                        "gemini --experimental-acp"). The image installs the agent: acpx's built-in names fetch it with npx.
  A2DLC_BUDGET_USD      with acp: the call is stopped once the cost the agent reports reaches this many USD. The stop
                        is soft (the overshoot is at most one model response) and the reason says so. claude has its
                        own hard cap (--max-budget-usd in A2DLC_LLM_CMD).
  A2DLC_TOOLS           comma-separated: the only tools a builder may have, by Claude Code's names (Read, Edit, Write, Glob,
                        Grep, Bash, WebFetch, WebSearch); any other role gets none. Without it, the agent's own set. claude
                        takes it as --tools, gemini as an admin policy, OpenCode (over acp) as the permissions of an agent
                        made for the call. Any other acp agent, or a name the agent has no equivalent of, is an error
                        before the CLI starts: the call never runs with more tools than the list.
  A2DLC_DENY_TOOLS      comma-separated: tools the role must not have, with or without A2DLC_TOOLS. It wins over A2DLC_TOOLS.
  A2DLC_ROLE_PLUGIN_DIR plugin directory passed via --plugin-dir to Claude builders (default plugin/ next to this file).
  A2DLC_NO_ROLE_PLUGIN  set to 1 to skip loading the built-in role guard plugin for Claude builders (HARNESS_OFF=1 also skips it).

Role prompt: prompts/<role>.<stage>.md if it exists (e.g. builder_primary.3.md), else prompts/<role>.md. With neither
of them, the adapter answers with an error: it does not make up instructions.

Output: exit 0 with status ok or refused; exit 1 with status error (CLI down, output that is not JSON, files outside
the contract). An error of the CLI itself also carries error_kind (cut at the cap, missing, no result event, output not
JSON), so a reader never has to match the wording of reason. If the request cannot even be read, there is no
response.json and exit 1.
"""
from __future__ import annotations

import hashlib
import json
import os
import posixpath
import re
import shlex
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path

MAX_PROMPT_BYTES = 2_000_000
# /work in the prompt of a builder without tools (openrouter): per file and in total; what does not fit is only listed
MAX_WORK_FILE_BYTES = 200_000
MAX_WORK_TOTAL_BYTES = 600_000
WORK_EXCLUDE = (".a2dlc", ".git", "node_modules", "__pycache__", ".venv", "dist", "build")
TARGET_ID = re.compile(r"^[^\\]+::.+$")  # contracts/defs.schema.json#/$defs/target_id
# builders edit the tree in /work; the rest only answer with the JSON
BUILDER_PREFIX = "builder_"
PROPOSE_ROLE = "propose_properties"
PLANNER_ROLE = "planner"
CLAUDE_BUILDER_TOOLS = "Read,Edit,Write,Glob,Grep,Bash"
# A2DLC_TOOLS and A2DLC_DENY_TOOLS name tools as Claude Code does. These are the same tools in the other agents: gemini-cli
# 0.64.0 (docs/reference/tools.md) and the permission keys of OpenCode 1.19.5, where edit covers its edit and write tools.
TOOL_NAMES = {
    "gemini": {"Read": "read_file", "Edit": "replace", "Write": "write_file", "Glob": "glob", "Grep": "grep_search",
               "Bash": "run_shell_command", "WebFetch": "web_fetch", "WebSearch": "google_web_search"},
    "opencode": {"Read": "read", "Edit": "edit", "Write": "edit", "Glob": "glob", "Grep": "grep", "Bash": "bash",
                 "WebFetch": "webfetch", "WebSearch": "websearch"},
}
GEMINI_SYSTEM_POLICIES = "/etc/gemini-cli/policies"
GEMINI_STDIN_PROMPT = "Follow the instructions and inputs you receive on stdin and answer with the requested JSON object."
DEFAULT_ENGINE_LANGUAGE = "python"
# The prompts show probe expressions and postcondition asserts in Python (the engine of the repo today). The core sends
# engine_language in the role payload (the engine that covers the function's file); for any other language this fragment
# is appended, so the prompt's own Python examples are overridden for that run. Python gets no fragment: its prompt
# text is unchanged.
PROBE_SYNTAX = {
    "python": "",
    "typescript": """## Probe expressions in TypeScript (this run: engine_language = "typescript")

The engine of this slice is TypeScript. Wherever the instructions above show an `expr` in Python, write it in TypeScript
instead, with these rules:
- one boolean expression over the module's exported names, with `===` and `!==` (never `==`), e.g. `media([2.5]) === 2.5`;
- for a failure, `raises(ErrorCtor, fn, ...args)` is true when calling `fn` with those arguments throws an instance of
  `ErrorCtor`, e.g. `raises(RangeError, media, [])`. `ErrorCtor` is a global error class (`Error`, `TypeError`,
  `RangeError`) or a class the module exports;
- a single expression: no statements, no `await`, no imports. `input` and `expected` stay as they are; the expression
  must match them.

## Postconditions in TypeScript (this run: engine_language = "typescript")

Where the instructions above say to enforce a postcondition with a final Python `assert`, enforce it in TypeScript
instead: just before the return, `if (!(<the postcondition expression>)) throw new Error("postcondition of <name> violated");`.
The `Postcondition: ...` line of the docstring stays as it is, in a JSDoc comment.
""",
}

OUTPUT_JSON = """\
## Response format (mandatory)

Your final answer is ONE single JSON object, with no text before or after it and no code block, with this exact shape:

{"status": "ok" | "refused", "reason": string | null, "files": [{"path": string, "content": string}], "payload": object}

- status "ok": you did what was asked. status "refused": you cannot do it with what you saw in the inputs; reason says
  what is missing or why, files is [] and payload is {}.
- files: the files you deliver, with their full content in content. path is relative, with "/" as separator, no "..",
  no absolute path and no backslashes.
- payload: what your role asks for (below, in the instructions). Do not invent fields.
- Do not use tools to write your delivery: the content goes in "files" of the JSON, not on disk.
"""

OUTPUT_BUILDER = """\
## Response format (mandatory)

You work by editing files with your tools in the current directory (/work). When you finish, your final answer is ONE
single JSON object, with no text before or after it and no code block:

{"status": "ok" | "refused", "reason": string | null, "files": [], "payload": {"summary": string, "files_changed": [string]}}

- status "refused": you cannot do it with what you saw in the inputs; reason says what is missing and payload is {}.
- files is always []. payload.summary summarizes in a few lines what you changed and why; payload.files_changed lists
  the paths you edited, relative to the repository root (no repeats). Both keys are mandatory and there are no others.
"""

OUTPUT_BUILDER_NO_TOOLS = """\
## Response format (mandatory)

You have NO tools and no disk access: wherever the instructions say "edit /work with your tools", here you deliver the
result instead. Below, under "## /work", you have the repository tree as it is now (your changes from earlier rounds
are already applied). Your final answer is ONE single JSON object, with no text before or after it and no code block:

{"status": "ok" | "refused", "reason": string | null, "files": [{"path": string, "content": string}], "payload": {"summary": string, "files_changed": [string]}}

- files: each file you change or create, with its FULL FINAL CONTENT in content (not a diff, not a fragment: what you
  deliver replaces the whole file). path is relative to the repository root, with "/" as separator, no ".." and no
  absolute path. Files you do not deliver stay as they are. Do not deliver files under .a2dlc/.
- status "refused": you cannot do it with what you saw in the inputs; reason says what is missing, files is [] and
  payload {}.
- payload.summary summarizes in a few lines what you changed and why; payload.files_changed lists the paths in files.
"""


class Failure(Exception):
    """A failure that is reported as status error in response.json. kind is its error_kind (role-response.schema.json) when
    the CLI itself failed: cli_cut, cli_missing, cli_no_result or cli_output_not_json; None for every other failure."""

    def __init__(self, reason: str, cost: dict | None = None, model: str | None = None, kind: str | None = None):
        super().__init__(reason)
        self.reason, self.cost, self.model, self.kind = reason, cost, model, kind


def is_builder(role: str) -> bool:
    return role.startswith(BUILDER_PREFIX)


# ---------- inputs ----------


def read_request(path: Path) -> dict:
    req = json.loads(path.read_text(encoding="utf-8"))
    for k in ("run_id", "role", "stage", "attempt"):
        if k not in req:
            raise ValueError(f"request.json is missing {k}")
    return req


def prompts_dir() -> Path:
    return Path(os.environ.get("A2DLC_PROMPTS_DIR") or Path(__file__).resolve().parent / "prompts")


def role_prompt(role: str, stage: str) -> str:
    base = prompts_dir()
    for name in (f"{role}.{stage}.md", f"{role}.md"):
        p = base / name
        if p.is_file():
            return p.read_text(encoding="utf-8")
    raise Failure(f"no prompt for role {role} (looked for {role}.{stage}.md and {role}.md in {base})")


def probe_syntax(req: dict) -> str:
    """The fragment that fixes the probe expression language of this run (engine_language in the role payload).
    Absent (no payload, or a payload without the key) means python. A payload that is not an object, or an
    engine_language that is present but not a known string (null included), fails like a missing prompt: the adapter
    does not guess the syntax."""
    if "payload" not in req:
        return PROBE_SYNTAX[DEFAULT_ENGINE_LANGUAGE]
    payload = req["payload"]
    if not isinstance(payload, dict):
        raise Failure(f"payload of the request is {type(payload).__name__}, not an object: engine_language cannot be read")
    if "engine_language" not in payload:
        return PROBE_SYNTAX[DEFAULT_ENGINE_LANGUAGE]
    language = payload["engine_language"]
    if not isinstance(language, str) or language not in PROBE_SYNTAX:
        raise Failure(f"engine_language={language!r} in the role payload: only {' or '.join(PROBE_SYNTAX)}")
    return PROBE_SYNTAX[language]


# A prompt rule is either boundary (what the host bounds or verifies: always rendered) or method (how to solve the task).
# Method text sits between <!--[method]--> and <!--[/method]-->, boundary rules start with <!--[boundary]-->, and untagged
# text counts as boundary. The tags are stripped from every render; a method span is also dropped when the request's
# payload.paradigm is "free" (intent.paradigm), so a later arm can drop the method lines alone.
PARADIGM_FREE = "free"
METHOD_SPAN = re.compile(r"<!--\[method\]-->.*?<!--\[/method\]-->", re.S)
RULE_TAG = re.compile(r"<!--\[/?(?:boundary|method)\]-->")


def render_rules(text: str, paradigm: object) -> str:
    if paradigm == PARADIGM_FREE:
        text = METHOD_SPAN.sub("", text)
    return RULE_TAG.sub("", text)


def instructions(req: dict) -> str:
    """The role prompt (method rules dropped for paradigm free) plus, for a non-Python engine, the probe syntax override."""
    text = role_prompt(req["role"], req["stage"])
    extra = probe_syntax(req)
    payload = req.get("payload")
    text = render_rules(text, payload.get("paradigm") if isinstance(payload, dict) else None)
    return text + "\n\n" + extra if extra else text


def input_files(in_dir: Path, request: Path) -> list[tuple[str, str]]:
    out = []
    for p in sorted(in_dir.rglob("*")):
        if p.is_file() and p.resolve() != request.resolve():
            out.append((p.relative_to(in_dir).as_posix(), p.read_text(encoding="utf-8", errors="replace")))
    return out


def work_dir() -> Path:
    return Path(os.environ.get("A2DLC_WORKDIR") or "/work")


def work_files(work: Path) -> tuple[list[tuple[str, str]], list[str]]:
    """The text files of /work for the prompt of a builder without tools, sorted, and the paths that are only listed
    (binary, files over MAX_WORK_FILE_BYTES, or what no longer fits in MAX_WORK_TOTAL_BYTES)."""
    with_files, only_listed, total = [], [], 0
    paths = sorted(p for p in work.rglob("*") if p.is_file() and not any(part in WORK_EXCLUDE for part in p.relative_to(work).parts))
    for p in paths:
        rel = p.relative_to(work).as_posix()
        data = p.read_bytes()
        try:
            text = data.decode("utf-8")
        except UnicodeDecodeError:
            only_listed.append(rel + " (binary)")
            continue
        if len(data) > MAX_WORK_FILE_BYTES or total + len(data) > MAX_WORK_TOTAL_BYTES:
            only_listed.append(rel + f" ({len(data)} bytes, not included)")
            continue
        total += len(data)
        with_files.append((rel, text))
    return with_files, only_listed


def feedback_work_files(req: dict, work: Path) -> list[tuple[str, str]]:
    """For a CLI builder in round 2+, the current content in /work of the files named by tier0_feedback.findings, so the
    stateless round can edit them directly without spending tool turns re-reading them."""
    if not work.is_dir():
        return []
    payload = req.get("payload")
    if not isinstance(payload, dict):
        return []
    fb = payload.get("tier0_feedback")
    if not isinstance(fb, dict) or not isinstance(fb.get("findings"), list):
        return []
    root = work.resolve()
    seen, out, total = set(), [], 0
    for item in fb["findings"]:
        if not isinstance(item, dict):
            continue
        rel = item.get("file")
        if not isinstance(rel, str) or not rel or rel in seen or "\\" in rel or rel.startswith("/") or rel.startswith("../"):
            continue
        rel = posixpath.normpath(rel)
        if rel in seen or rel.startswith("../") or rel == ".":
            continue
        seen.add(rel)
        p = (work / rel).resolve()
        if not p.is_relative_to(root) or not p.is_file():
            continue
        if any(part in WORK_EXCLUDE for part in p.relative_to(root).parts):
            continue
        data = p.read_bytes()
        if len(data) > MAX_WORK_FILE_BYTES or total + len(data) > MAX_WORK_TOTAL_BYTES:
            continue
        try:
            text = data.decode("utf-8")
        except UnicodeDecodeError:
            continue
        total += len(data)
        out.append((rel, text))
    return out


# Protocol-envelope fields of request.json that the adapter fills in response.json and the model does not need (a2dlc-awi).
PROMPT_DROP_ENVELOPE = frozenset({"schema_version", "run_id", "attempt", "inputs", "workdir"})
# Static payload keys already present in round 1's session history on --resume.
RESUMED_DROP_PAYLOAD = frozenset({"header", "engine_language", "paradigm", "intent", "contract", "probes"})
# /in files that are already embedded verbatim inside request.json's payload when present as a non-empty dict.
EMBEDDED_INPUT_MAP = {
    "tier0_feedback.json": "tier0_feedback",
    "tier0_feedback_orthogonal.json": "tier0_feedback",
    "intent.json": "intent",
    "backtranslation.json": "backtranslation",
}


def prompt_request_text(request_text: str, resumed: bool = False) -> str:
    """Trim envelope noise (and static round-1 payload fields on --resume) from request.json before sending to the model."""
    try:
        doc = json.loads(request_text)
    except (ValueError, TypeError):
        return request_text.strip()
    if not isinstance(doc, dict):
        return request_text.strip()
    trimmed = {k: v for k, v in doc.items() if k not in PROMPT_DROP_ENVELOPE}
    if resumed and isinstance(trimmed.get("payload"), dict):
        trimmed["payload"] = {k: v for k, v in trimmed["payload"].items() if k not in RESUMED_DROP_PAYLOAD}
    return json.dumps(trimmed, ensure_ascii=False)


def filter_inputs_for_prompt(request_text: str, inputs: list[tuple[str, str]]) -> list[tuple[str, str]]:
    """Drop /in files already embedded verbatim in request.json's payload so the model does not pay twice for the same JSON."""
    try:
        doc = json.loads(request_text)
    except (ValueError, TypeError):
        return inputs
    payload = doc.get("payload") if isinstance(doc, dict) else None
    if not isinstance(payload, dict):
        return inputs
    out = []
    for name, content in inputs:
        key = EMBEDDED_INPUT_MAP.get(name)
        if key and isinstance(payload.get(key), dict) and payload.get(key):
            continue
        out.append((name, content))
    return out


def build_prompt(role: str, stage: str, instructions: str, request_text: str, inputs: list[tuple[str, str]],
                 work: tuple[list[tuple[str, str]], list[str]] | None = None,
                 feedback_work: list[tuple[str, str]] | None = None) -> str:
    """work: (files with content, paths only listed) of /work for a builder without tools; None with a CLI.
    feedback_work: for a CLI builder in round 2+, the files in /work named by tier0_feedback.findings."""
    if is_builder(role):
        output = OUTPUT_BUILDER if work is None else OUTPUT_BUILDER_NO_TOOLS
    else:
        output = OUTPUT_JSON
    req_rendered = prompt_request_text(request_text, resumed=False)
    filtered_inputs = filter_inputs_for_prompt(request_text, inputs)
    parts = [instructions.strip(), output,
              "## Inputs\n\nOnly these inputs count: you have no other source about the project.\n",
              f"### request.json\n\n```json\n{req_rendered}\n```\n"]
    for name, content in filtered_inputs:
        parts.append(f"### {name}\n\n```\n{content.rstrip()}\n```\n")
    if work is not None:
        with_files, only_listed = work
        parts.append("## /work\n\nThe repository in its current state. Deliver in files the full content of what you change.\n")
        if only_listed:
            parts.append("Files present but not included (binary or too large):\n" + "\n".join("- " + r for r in only_listed) + "\n")
        for rel, content in with_files:
            parts.append(f"### /work/{rel}\n\n```\n{content.rstrip()}\n```\n")
    elif feedback_work:
        parts.append("## /work (files named in tier0_feedback)\n\nCurrent content in /work of the files your previous round left with Tier 0 findings, so you can edit them directly without reading them first.\n")
        for rel, content in feedback_work:
            parts.append(f"### /work/{rel}\n\n```\n{content.rstrip()}\n```\n")
    prompt = "\n\n".join(parts) + "\n"
    if len(prompt.encode("utf-8")) > MAX_PROMPT_BYTES:
        raise Failure(f"the prompt weighs {len(prompt.encode('utf-8'))} bytes, more than the cap of {MAX_PROMPT_BYTES}")
    return prompt


def build_resumed_prompt(role: str, request_text: str, feedback_work: list[tuple[str, str]] | None = None) -> str:
    """Incremental prompt sent when Claude resumes an existing session (--resume): omits static role instructions
    and unchanged /in documents already present in session history, sending only new Tier 0 feedback and touched files."""
    req_rendered = prompt_request_text(request_text, resumed=True)
    parts = [
        "## Response format\n\nAnswer ONLY with the final JSON object {status, reason, files, payload} matching this role's contract.",
        f"### request.json\n\n```json\n{req_rendered}\n```\n",
    ]
    if feedback_work:
        parts.append("## /work (files named in tier0_feedback)\n")
        for rel, content in feedback_work:
            parts.append(f"### /work/{rel}\n\n```\n{content.rstrip()}\n```\n")
    prompt = "\n\n".join(parts) + "\n"
    if len(prompt.encode("utf-8")) > MAX_PROMPT_BYTES:
        raise Failure(f"the prompt weighs {len(prompt.encode('utf-8'))} bytes, more than the cap of {MAX_PROMPT_BYTES}")
    return prompt


# ---------- agent CLI ----------


def tool_bounds(builder: bool) -> tuple[list[str] | None, list[str]]:
    """The role's tool list, None when A2DLC_TOOLS gives none, and the tools it must not have (A2DLC_DENY_TOOLS)."""
    allow, deny = ([t.strip() for t in os.environ.get(v, "").split(",") if t.strip()] for v in ("A2DLC_TOOLS", "A2DLC_DENY_TOOLS"))
    if not allow:
        return None, deny
    return [t for t in allow if builder and t not in deny], deny


def native_tools(agent: str, allow: list[str] | None, deny: list[str]) -> tuple[list[str] | None, list[str]]:
    """tool_bounds in the agent's own names. A list the agent cannot be held to exactly is an error."""
    names = TOOL_NAMES[agent]
    unknown = [t for t in (deny if allow is None else allow) if t not in names]
    if unknown:
        raise Failure(f"{agent} cannot be held to the role's tool list: it has no known equivalent of {', '.join(unknown)}")
    allowed = None if allow is None else sorted({names[t] for t in allow})
    wider = [t for t in names if allowed and names[t] in allowed and t not in allow]
    if wider:
        raise Failure(f"{agent} cannot be held to the role's tool list: what it allows for the list also gives it {', '.join(wider)}")
    return allowed, sorted({names[t] for t in deny if t in names})


def gemini_tool_args(allow: list[str] | None, deny: list[str]) -> list[str]:
    """gemini's flags for the role's tool list: an admin policy, the tier that settings and policies of /work and HOME cannot
    override. A tool it denies is not offered to the model."""
    if allow is None and not deny:
        return []
    allowed, denied = native_tools("gemini", allow, deny)
    if any(Path(GEMINI_SYSTEM_POLICIES).glob("*.toml")):
        raise Failure(f"gemini cannot be held to the role's tool list: it ignores --admin-policy when {GEMINI_SYSTEM_POLICIES} has policies")
    rules = [(denied, "deny")] if allowed is None else [("*", "deny"), *([(allowed, "allow")] if allowed else [])]
    policy = "".join(f'[[rule]]\ntoolName = {json.dumps(tools)}\ndecision = "{decision}"\npriority = {priority}\n\n'
                     for priority, (tools, decision) in enumerate(rules, 1))
    # One path for every round: gemini runs with all its tools, and says nothing, when the file is missing, and acpx keeps the
    # agent's command, this path in it, with the session of the earlier rounds.
    path = Path(tempfile.gettempdir(), "a2dlc-tools.toml")
    path.write_text(policy, encoding="utf-8")
    return ["--admin-policy", str(path)]


def opencode_tool_config(allow: list[str] | None, deny: list[str]) -> str:
    """OPENCODE_CONFIG_CONTENT for the role's tool list: the default agent of this call, with a name no other config can know.
    OpenCode merges the config files of /work and HOME key by key, and a key they set for an agent it knows (build) stays."""
    allowed, denied = native_tools("opencode", allow, deny)
    if allowed is None:
        rules = {"task": "deny"}  # a subagent has permissions of its own
    else:
        # the last two are not tools: they ask, and acpx answers, as without a list
        rules = {"*": "deny", **dict.fromkeys(allowed, "allow"), "external_directory": "ask", "doom_loop": "ask"}
    rules.update(dict.fromkeys(denied, "deny"))
    name = f"a2dlc-{uuid.uuid4().hex}"
    return json.dumps({"default_agent": name, "agent": {name: {"mode": "primary", "permission": rules}}})


def bounded_acp_agent(agent: str, allow: list[str] | None, deny: list[str]) -> str:
    """The agent's command, held to the role's tool list by the agent's own settings. acpx has no setting for it: its
    --allowed-tools goes to the agent's adapter, and claude's reads it as tools that need no approval."""
    if allow is None and not deny:
        return agent
    name = posixpath.basename((shlex.split(agent) or [""])[0])
    if name == "gemini":
        return shlex.join([*shlex.split(agent), *gemini_tool_args(allow, deny)])
    if name == "opencode":
        if os.environ.get("OPENCODE_CONFIG_CONTENT", "").strip():
            raise Failure("opencode cannot be held to the role's tool list: OPENCODE_CONFIG_CONTENT, which would carry it, is already set")
        os.environ["OPENCODE_CONFIG_CONTENT"] = opencode_tool_config(allow, deny)  # acpx passes its environment to the agent
        return agent
    raise Failure(f"the acp agent {name!r} cannot be held to the role's tool list: only gemini and opencode can")


def cli_command(llm: str, builder: bool) -> list[str]:
    model = os.environ.get("A2DLC_MODEL", "").strip()
    override = os.environ.get("A2DLC_LLM_CMD", "").strip()
    allow, deny = tool_bounds(builder)
    if llm == "claude":
        # -p reads the prompt from stdin (an argument cannot exceed 128 KB on Linux); --no-session-persistence: nothing on disk.
        # stream-json (it needs --verbose) writes one event per line as the call goes: a call that is cut off still leaves
        # its turns and tool calls, and the final "result" event carries the same cost fields as --output-format json.
        cmd = [*(shlex.split(override) if override else ["claude"]), "-p", "--output-format", "stream-json", "--verbose",
               "--no-session-persistence"]
        if model:
            cmd += ["--model", model]
        if builder:
            # acceptEdits: edits in /work without asking; --allowedTools opens what is needed to run tests. It runs as
            # root inside the container, where bypassPermissions is not valid.
            cmd += ["--permission-mode", "acceptEdits", "--allowedTools", ",".join(allow) if allow else CLAUDE_BUILDER_TOOLS]
        if allow is not None:
            # claude adds repeated --tools lists together, and --tools does not cover the tools of MCP servers
            if any(w.split("=")[0] in ("--tools", "--mcp-config") for w in cmd):
                raise Failure("A2DLC_TOOLS and A2DLC_LLM_CMD both give claude tools: take --tools and --mcp-config out of A2DLC_LLM_CMD")
            cmd += ["--strict-mcp-config", "--tools", ",".join(allow)]
        elif not builder:
            cmd += ["--tools", ""]  # the other roles only answer: no tools
        if deny:
            cmd += ["--disallowedTools", ",".join(deny)]
        return cmd
    if llm == "gemini":
        # -p requires a value and "is appended to the stdin input": the real prompt travels through stdin.
        cmd = [*(shlex.split(override) if override else ["gemini"]), "-p", GEMINI_STDIN_PROMPT, "--output-format", "json", "--skip-trust"]
        if model:
            cmd += ["-m", model]
        if builder:
            cmd += ["--approval-mode", "yolo"]
        return cmd + gemini_tool_args(allow, deny)
    if llm == "acp":
        agent = os.environ.get("A2DLC_ACP_AGENT", "").strip()
        if not agent:
            raise Failure("A2DLC_LLM=acp needs A2DLC_ACP_AGENT: the agent's command, as acpx --agent takes it")
        # --json-strict: stdout carries only the raw ACP JSON-RPC messages, one per line. The permission mode is always
        # explicit because nobody can answer a prompt inside a role; a request no mode resolves fails instead of waiting.
        cmd = [*(shlex.split(override) if override else ["acpx"]), "--format", "json", "--json-strict",
               "--approve-all" if builder else "--deny-all", "--non-interactive-permissions", "fail"]
        if model:
            cmd += ["--model", model]
        return cmd + ["exec", "--file", "-"]
    raise Failure(f"A2DLC_LLM={llm!r}: only claude, gemini, acp, openrouter or entropos")


def session_args(req: dict) -> list[str]:
    """claude's session flags for a builder: with A2DLC_SESSION, the first round starts a session whose id comes from the
    run, slice and role, and every later round resumes it, so the agent keeps what it read and did (RFC-0009 R1). Without
    it, nothing is kept on disk."""
    root = os.environ.get("A2DLC_SESSION", "").strip()
    if not root or not os.path.isdir(root):
        return ["--no-session-persistence"]
    config = os.path.join(root, "claude")
    os.environ["CLAUDE_CONFIG_DIR"] = config  # call_cli passes os.environ to the CLI
    sid = str(uuid.uuid5(uuid.NAMESPACE_URL, f"a2dlc:{req['run_id']}:{req.get('slice_id') or ''}:{req['role']}"))
    return ["--resume", sid] if any(Path(config, "projects").glob(f"*/{sid}.jsonl")) else ["--session-id", sid]


def role_plugin_dir() -> str | None:
    """Built-in plugin directory for Claude builders (H5/H6 guards), or None when disabled or absent."""
    if os.environ.get("A2DLC_NO_ROLE_PLUGIN") == "1" or os.environ.get("HARNESS_OFF") == "1":
        return None
    raw = os.environ.get("A2DLC_ROLE_PLUGIN_DIR", "").strip()
    path = Path(raw).resolve() if raw else Path(__file__).resolve().parent / "plugin"
    return str(path) if path.is_dir() else None


def gemini_session_args(req: dict) -> list[str]:
    """Persists Gemini CLI session home under A2DLC_SESSION/gemini and resumes the latest session on later rounds."""
    root = os.environ.get("A2DLC_SESSION", "").strip()
    if not root or not os.path.isdir(root):
        return []
    gdir = Path(root, "gemini")
    gdir.mkdir(parents=True, exist_ok=True)
    os.environ["GEMINI_CLI_HOME"] = str(gdir)
    marker = gdir / "session_started"
    has_session = marker.exists() or any(gdir.rglob("*.json"))
    marker.write_text(req["run_id"] + "\n", encoding="utf-8")
    return ["--resume", "latest"] if has_session else []


def acp_session_args(req: dict) -> list[str] | None:
    """When A2DLC_SESSION is set for ACP, uses persistent named session subcommands instead of stateless exec."""
    root = os.environ.get("A2DLC_SESSION", "").strip()
    if not root or not os.path.isdir(root):
        return None
    adir = Path(root, "acp")
    # acpx keeps its session records under HOME (~/.acpx/sessions) and the agent keeps its own conversation store there
    # too (OpenCode: ~/.local/share/opencode), so HOME moves to the session folder, which outlives the container.
    home = adir / "home"
    home.mkdir(parents=True, exist_ok=True)
    os.environ["HOME"] = str(home)  # call_cli and the cost reader (opencode_store) take HOME from os.environ
    # the round before ran in a container that is gone: its queue lock names a dead pid, and acpx refuses to prompt past it
    for lock in (home / ".acpx" / "queues").glob("*.lock"):
        lock.unlink(missing_ok=True)
    sid = f"a2dlc-{req['run_id']}-{req.get('slice_id') or 'root'}-{req['role']}"
    (adir / f"{sid}.state").write_text(sid + "\n", encoding="utf-8")
    return ["prompt", "--session", sid, "--file", "-"]


def own_cost(cost: dict | None) -> dict | None:
    """The cost of this call alone. A resumed claude session reports total_cost_usd for the whole session (usage and
    num_turns stay per call), so a builder with A2DLC_SESSION keeps the session's last total in /session and subtracts it.
    A call that reported nothing leaves the total as it was, and its spend shows up in the next call that reports."""
    root = os.environ.get("A2DLC_SESSION", "").strip()
    if not cost or not root or not os.path.isdir(root):
        return cost
    spent = Path(root, "spent_usd")
    before = float(spent.read_text(encoding="utf-8")) if spent.exists() else 0.0
    spent.write_text(repr(cost["usd"]), encoding="utf-8")
    return {**cost, "usd": max(0.0, cost["usd"] - before)}


OPENROUTER_URL = "https://openrouter.ai/api/v1/chat/completions"
OPENROUTER_MODEL = "anthropic/claude-haiku-4.5"
ENTROPOS_URL = "http://host.docker.internal:3000/v1/chat/completions"
ENTROPOS_MODEL = "entropos-auto"


def env_first(*names: str) -> str:
    """The first of these variables that is set and not empty, in the order given."""
    for name in names:
        value = os.environ.get(name, "").strip()
        if value:
            return value
    return ""


def no_proxy_value() -> str:
    """The NO_PROXY list. Both spellings count: curl 7.88 on Linux sends a host direct when either no_proxy or NO_PROXY
    names it (measured: a host listed in only one of the two bypassed the proxy)."""
    return ",".join(v for v in (os.environ.get("no_proxy", "").strip(), os.environ.get("NO_PROXY", "").strip()) if v)


def no_proxy_matches(host: str, no_proxy: str) -> bool:
    """NO_PROXY as curl and Python read it: comma-separated; '*' is every host; 'example.com' and '.example.com' cover
    the host and its subdomains; an entry may carry a port, which is ignored."""
    host = host.lower()
    for entry in no_proxy.split(","):
        entry = entry.strip().lower()
        if not entry:
            continue
        if entry == "*":
            return True
        entry = entry.split(":", 1)[0].lstrip("*.")
        if entry and (host == entry or host.endswith("." + entry)):
            return True
    return False


def openrouter_opener(url: str) -> urllib.request.OpenerDirector:
    """The HTTP opener for the openrouter backend. The egress proxy of the run is HTTPS_PROXY (or HTTP_PROXY for an
    http URL) from the environment, and NO_PROXY lists the hosts that go direct. The lower-case variable wins over the
    upper-case one, as curl reads them (measured: http_proxy beat HTTP_PROXY with curl 7.88 on Linux). A proxy without
    a scheme (host:port) is an HTTP proxy, as curl takes it. Without a proxy the opener is built with no proxies at
    all, so nothing is read from the environment behind the adapter's back."""
    parts = urllib.parse.urlsplit(url)
    scheme = (parts.scheme or "https").lower()
    proxy = env_first(f"{scheme}_proxy", f"{scheme.upper()}_PROXY")
    if proxy and "://" not in proxy:
        proxy = "http://" + proxy
    if proxy and not no_proxy_matches(parts.hostname or "", no_proxy_value()):
        handler = urllib.request.ProxyHandler({scheme: proxy})
    else:
        handler = urllib.request.ProxyHandler({})
    return urllib.request.build_opener(handler)


def call_openrouter(prompt: str) -> tuple[str, dict | None, str | None]:
    """One chat/completions call to OpenRouter with the whole prompt as the user message. Returns the model's text, the
    cost ({usd, input_tokens, output_tokens}: OpenRouter reports it with usage.include) and the model that answered.
    The key comes from the environment (--env-file) or is injected by the egress proxy (A2DLC_EGRESS_CREDENTIAL_PROXY=1)."""
    key = os.environ.get("OPENROUTER_API_KEY", "").strip()
    proxy_injected = os.environ.get("A2DLC_EGRESS_CREDENTIAL_PROXY") == "1"
    if not key and not proxy_injected:
        raise Failure("A2DLC_LLM=openrouter without OPENROUTER_API_KEY in the environment (roles.<role>.env_file)")
    model = os.environ.get("A2DLC_MODEL", "").strip() or OPENROUTER_MODEL
    url = os.environ.get("A2DLC_OPENROUTER_URL", "").strip() or OPENROUTER_URL
    body = json.dumps({"model": model, "messages": [{"role": "user", "content": prompt}], "temperature": 0,
                         "usage": {"include": True}}).encode("utf-8")
    headers = {"Content-Type": "application/json", "X-Title": "a2dlc-roles"}
    if key:
        headers["Authorization"] = "Bearer " + key
    request = urllib.request.Request(url, data=body, method="POST", headers=headers)
    limit = cli_cap()
    try:
        with openrouter_opener(url).open(request, timeout=limit) as r:
            doc = json.loads(r.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        raise Failure(f"openrouter answered {e.code}: {clean(e.read().decode('utf-8', 'replace'))}")
    except (urllib.error.URLError, TimeoutError, OSError) as e:
        raise Failure(f"openrouter did not answer: {clean(str(e))}")
    except ValueError as e:
        raise Failure(f"openrouter returned something that is not JSON: {clean(str(e))}")
    model = doc.get("model") if isinstance(doc.get("model"), str) else model
    cost = None
    u = doc.get("usage") if isinstance(doc.get("usage"), dict) else {}
    usd = u.get("cost")
    if isinstance(usd, (int, float)) and not isinstance(usd, bool) and usd >= 0:
        cost = {"usd": float(usd)}
        if _num(u.get("prompt_tokens")):
            cost["input_tokens"] = _num(u.get("prompt_tokens"))
        if _num(u.get("completion_tokens")):
            cost["output_tokens"] = _num(u.get("completion_tokens"))
    if isinstance(doc.get("error"), dict):
        raise Failure(f"openrouter reported an error: {clean(str(doc['error'].get('message') or doc['error']))}", cost, model)
    options = doc.get("choices")
    if not isinstance(options, list) or not options or not isinstance(options[0], dict):
        raise Failure("openrouter returned no choices", cost, model)
    message = options[0].get("message") if isinstance(options[0].get("message"), dict) else {}
    text = message.get("content")
    if not isinstance(text, str) or not text.strip():
        raise Failure("openrouter returned a message with no content", cost, model)
    return text, cost, model


def call_entropos(prompt: str) -> tuple[str, dict | None, str | None]:
    """One chat/completions call to Entropos (Complexity Router) with the prompt. Entropos probes
    Shannon entropy and Thompson sampling to route dynamically to the most cost-effective model,
    returning usage.cost and _entropos_router_meta."""
    key = os.environ.get("ENTROPOS_API_KEY", "").strip() or os.environ.get("OPENROUTER_API_KEY", "").strip()
    proxy_injected = os.environ.get("A2DLC_EGRESS_CREDENTIAL_PROXY") == "1"
    model = os.environ.get("A2DLC_MODEL", "").strip() or ENTROPOS_MODEL
    url = os.environ.get("A2DLC_ENTROPOS_URL", "").strip() or ENTROPOS_URL
    body = json.dumps({"model": model, "messages": [{"role": "user", "content": prompt}], "temperature": 0}).encode("utf-8")
    headers = {"Content-Type": "application/json", "X-Title": "a2dlc-roles"}
    if key:
        headers["Authorization"] = "Bearer " + key
    elif not proxy_injected:
        headers["Authorization"] = "Bearer entropos-local"
    request = urllib.request.Request(url, data=body, method="POST", headers=headers)
    limit = cli_cap()
    try:
        with openrouter_opener(url).open(request, timeout=limit) as r:
            doc = json.loads(r.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        raise Failure(f"entropos answered {e.code}: {clean(e.read().decode('utf-8', 'replace'))}")
    except (urllib.error.URLError, TimeoutError, OSError) as e:
        raise Failure(f"entropos did not answer: {clean(str(e))}")
    except ValueError as e:
        raise Failure(f"entropos returned something that is not JSON: {clean(str(e))}")
    model = doc.get("model") if isinstance(doc.get("model"), str) else model
    cost = None
    u = doc.get("usage") if isinstance(doc.get("usage"), dict) else {}
    usd = u.get("cost")
    if isinstance(usd, (int, float)) and not isinstance(usd, bool) and usd >= 0:
        cost = {"usd": float(usd)}
        if _num(u.get("prompt_tokens")):
            cost["input_tokens"] = _num(u.get("prompt_tokens"))
        if _num(u.get("completion_tokens")):
            cost["output_tokens"] = _num(u.get("completion_tokens"))
    meta = doc.get("_entropos_router_meta")
    if isinstance(meta, dict):
        prov = meta.get("provider", "unknown")
        disc = meta.get("discount_pct", "0%")
        print(f"a2dlc-roles: entropos routed model={model} provider={prov} saved={disc}", file=sys.stderr)
    if isinstance(doc.get("error"), dict):
        raise Failure(f"entropos reported an error: {clean(str(doc['error'].get('message') or doc['error']))}", cost, model)
    options = doc.get("choices")
    if not isinstance(options, list) or not options or not isinstance(options[0], dict):
        raise Failure("entropos returned no choices", cost, model)
    message = options[0].get("message") if isinstance(options[0].get("message"), dict) else {}
    text = message.get("content")
    if not isinstance(text, str) or not text.strip():
        raise Failure("entropos returned a message with no content", cost, model)
    return text, cost, model


PROXY_VARIABLE = re.compile(r"^(https?|all)_proxy$", re.I)


def proxy_passwords() -> list[str]:
    """The passwords inside the proxy variables (user:password@host), raw and percent-decoded, with or without a scheme.
    The proxy URL itself is not masked: the host and port are useful in a reason."""
    found = []
    for k, v in os.environ.items():
        if not v or not PROXY_VARIABLE.match(k):
            continue
        try:
            parts = urllib.parse.urlsplit(v if "://" in v else "//" + v)
            password = parts.password or ""
        except ValueError:  # a malformed proxy value: nothing to mask from it, and clean() must not fail
            continue
        for candidate in (password, urllib.parse.unquote(password)):
            if candidate:
                found.append(candidate)
    return found


def env_secrets() -> list[str]:
    """Values of variables that look like credentials, so they do not leak into an error message."""
    values = [v for k, v in os.environ.items() if v and len(v) >= 8 and re.search(r"KEY|TOKEN|SECRET|PASSWORD", k, re.I)]
    return values + [p for p in proxy_passwords() if len(p) >= 4]


def clean(text: str, n: int = 400) -> str:
    for s in env_secrets():
        text = text.replace(s, "***")
    text = text.strip()
    return text if len(text) <= n else "…" + text[-n:]


def first_object(text: str) -> dict | None:
    """The first JSON object that appears in a text (the CLI may put warnings before its JSON)."""
    dec = json.JSONDecoder()
    for m in re.finditer(r"\{", text):
        try:
            obj, _ = dec.raw_decode(text[m.start():])
        except ValueError:
            continue
        if isinstance(obj, dict):
            return obj
    return None


def cli_cap() -> float | None:
    """Seconds given to the CLI: the role cap (A2DLC_TIMEOUT_S, set by the core) minus a margin to write response.json
    before the core kills the container. Without the variable, no cap."""
    try:
        total = float(os.environ.get("A2DLC_TIMEOUT_S", ""))
    except ValueError:
        return None
    return max(1.0, total - min(30.0, total * 0.1)) if total > 0 else None


STREAM_FILE = "stream.jsonl"


def kill_group(proc: subprocess.Popen, sig: int = 9) -> None:
    try:
        os.killpg(proc.pid, sig) if hasattr(os, "killpg") else proc.kill()
    except OSError:
        pass


def watch_budget(proc: subprocess.Popen, stream: Path, budget: float, stopped: list[float]) -> None:
    """Reads the ACP stream as the CLI writes it and stops the call once the agent's cumulative cost reaches the budget:
    SIGINT first, which acpx answers with session/cancel, then SIGKILL if it has not exited 5 s later."""
    pending, since, polls = b"", int(time.time() * 1000), 0
    with stream.open("rb") as f:
        while proc.poll() is None:
            time.sleep(0.25)
            polls += 1
            pending += f.read()
            cut = pending.rfind(b"\n") + 1
            # usage_update carries the cumulative cost, so the new complete lines are enough
            lines, pending = (pending[:cut], pending[cut:]) if cut else (b"", pending)
            cost = acp_cost(stream_events(lines.decode("utf-8", errors="replace"))) if lines else None
            if not cost and polls % 8 == 0:
                # an agent that reports USD only when its turn ends (OpenCode) is watched through its own store
                cost = store_cost(since)
            if cost and cost["usd"] >= budget:
                stopped.append(cost["usd"])
                kill_group(proc, signal.SIGINT)
                for _ in range(20):
                    if proc.poll() is not None:
                        return
                    time.sleep(0.25)
                kill_group(proc)
                return


def call_cli(cmd: list[str], prompt: str, cwd: str, stream: Path | None = None,
             budget: float | None = None) -> tuple[str, str, int]:
    """Runs the CLI under the cap. With stream, its stdout goes straight to that file as the CLI writes it (the file is
    the CLI's own event stream, untouched), so a call that is cut off, or a container that is killed, leaves what was
    streamed so far. With budget (acp only), the call is also stopped when the cost in that stream reaches it."""
    limit = cli_cap()
    out = stream.open("wb") if stream else None
    stopped: list[float] = []
    try:
        proc = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=out or subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                encoding="utf-8", cwd=cwd, env=os.environ.copy(), start_new_session=hasattr(os, "killpg"))
        if stream and budget is not None:
            threading.Thread(target=watch_budget, args=(proc, stream, budget, stopped), daemon=True).start()
        try:
            stdout, stderr = proc.communicate(input=prompt, timeout=limit)
        except subprocess.TimeoutExpired:
            # the CLI's children (a test run, an install) die with it; the stream stays on disk
            kill_group(proc)
            try:
                proc.communicate(timeout=5)
            except subprocess.TimeoutExpired:
                pass
            cost, price_note = stream_cost_and_note(stream)
            raise Failure(f"the CLI {cmd[0]!r} exceeded the cap of {limit:g} s and was cut off" + stream_note(stream) + price_note, cost,
                          kind="cli_cut")
    except FileNotFoundError:
        raise Failure(f"cannot find the CLI {cmd[0]!r} in the image", kind="cli_missing")
    finally:
        if out:
            out.close()
    if stream:
        stdout = stream.read_text(encoding="utf-8", errors="replace")
    if stopped:
        raise Failure(f"the CLI {cmd[0]!r} reached the budget of USD {budget:g} (USD {stopped[0]:g} reported) and was "
                      "stopped; the stop is soft, so the call may have spent up to one more model response"
                      + stream_note(stream), stream_cost(stream) if stream else None)
    return stdout, stderr, proc.returncode


def stream_events(text: str) -> list[dict]:
    """The JSON objects of a stream-json text, one per line; a line cut in half by the kill is skipped."""
    events = []
    for line in text.splitlines():
        line = line.strip()
        if line.startswith("{"):
            try:
                obj = json.loads(line)
            except ValueError:
                continue
            if isinstance(obj, dict):
                events.append(obj)
    return events


CLAUDE_PRICES: dict[str, dict[str, float]] = {
    "claude-opus-4-6": {"input": 5.0, "output": 25.0, "cache_read": 0.5, "cache_write_5m": 6.25, "cache_write_1h": 10.0},
    "claude-opus-4-5": {"input": 5.0, "output": 25.0, "cache_read": 0.5, "cache_write_5m": 6.25, "cache_write_1h": 10.0},
    "claude-opus-4-1": {"input": 15.0, "output": 75.0, "cache_read": 1.5, "cache_write_5m": 18.75, "cache_write_1h": 30.0},
    "claude-opus-4": {"input": 15.0, "output": 75.0, "cache_read": 1.5, "cache_write_5m": 18.75, "cache_write_1h": 30.0},
    "claude-sonnet-4-6": {"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write_5m": 3.75, "cache_write_1h": 6.0},
    "claude-sonnet-4-5": {"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write_5m": 3.75, "cache_write_1h": 6.0},
    "claude-sonnet-4": {"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write_5m": 3.75, "cache_write_1h": 6.0},
    "claude-3-7-sonnet": {"input": 3.0, "output": 15.0, "cache_read": 0.3, "cache_write_5m": 3.75, "cache_write_1h": 6.0},
    "claude-haiku-4-5": {"input": 1.0, "output": 5.0, "cache_read": 0.1, "cache_write_5m": 1.25, "cache_write_1h": 2.0},
    "claude-3-5-haiku": {"input": 0.8, "output": 4.0, "cache_read": 0.08, "cache_write_5m": 1.0, "cache_write_1h": 1.6},
}


def price_for_model(model: str) -> dict[str, float]:
    """USD per 1M tokens for an Anthropic model, or ValueError when unpriced (never defaults to 0)."""
    norm = (model or "").strip().lower()
    if norm in CLAUDE_PRICES:
        return CLAUDE_PRICES[norm]
    base = re.sub(r"[-@](?:\d{8}|latest)$", "", norm)
    if base in CLAUDE_PRICES:
        return CLAUDE_PRICES[base]
    raise ValueError(f"no price in table for model {model!r}")


def estimate_claude_stream_cost(events: list[dict]) -> dict | None:
    """Computes an estimated USD cost from partial assistant events deduplicated by (message.id, requestId) using
    per-field maximums, pricing 5m and 1h ephemeral cache writes distinctly. Raises ValueError if a model is unpriced."""
    init_model = ""
    for e in events:
        if e.get("type") == "system" and isinstance(e.get("model"), str):
            init_model = e["model"]
            break
    seen: dict[str, dict] = {}
    for idx, e in enumerate(events):
        if e.get("type") != "assistant":
            continue
        msg = e.get("message") if isinstance(e.get("message"), dict) else {}
        u = msg.get("usage") if isinstance(msg.get("usage"), dict) else {}
        if not u:
            continue
        mid = str(msg.get("id") or "")
        rid = str(e.get("requestId") or msg.get("requestId") or "")
        key = f"{mid}|{rid}" if (mid or rid) else f"idx:{idx}"
        entry = seen.setdefault(key, {"model": "", "input": 0, "output": 0, "cache_read": 0, "c5m": 0, "c1h": 0})
        if isinstance(msg.get("model"), str) and msg["model"].strip():
            entry["model"] = msg["model"]
        elif not entry["model"]:
            entry["model"] = init_model
        entry["input"] = max(entry["input"], _num(u.get("input_tokens")))
        entry["output"] = max(entry["output"], _num(u.get("output_tokens")))
        entry["cache_read"] = max(entry["cache_read"], _num(u.get("cache_read_input_tokens")))
        cc = u.get("cache_creation") if isinstance(u.get("cache_creation"), dict) else {}
        c5m = _num(cc.get("ephemeral_5m_input_tokens"))
        c1h = _num(cc.get("ephemeral_1h_input_tokens"))
        if c5m == 0 and c1h == 0:
            c5m = _num(u.get("cache_creation_input_tokens"))
        entry["c5m"] = max(entry["c5m"], c5m)
        entry["c1h"] = max(entry["c1h"], c1h)
    if not seen:
        return None
    usd = 0.0
    input_t = output_t = cache_read_t = cache_create_t = 0
    for entry in seen.values():
        p = price_for_model(entry["model"])
        usd += (
            entry["input"] * p["input"]
            + entry["output"] * p["output"]
            + entry["cache_read"] * p["cache_read"]
            + entry["c5m"] * p["cache_write_5m"]
            + entry["c1h"] * p["cache_write_1h"]
        ) / 1_000_000.0
        input_t += entry["input"] + entry["cache_read"] + entry["c5m"] + entry["c1h"]
        cache_read_t += entry["cache_read"]
        cache_create_t += entry["c5m"] + entry["c1h"]
        output_t += entry["output"]
    cost: dict = {"usd": round(usd, 6), "estimated": True, "turns": len(seen)}
    if input_t:
        cost["input_tokens"] = input_t
    if cache_read_t:
        cost["cache_read_input_tokens"] = cache_read_t
    if cache_create_t:
        cost["cache_creation_input_tokens"] = cache_create_t
    if output_t:
        cost["output_tokens"] = output_t
    return cost


def stream_cost_and_note(stream: Path | None) -> tuple[dict | None, str]:
    if not stream:
        return None, ""
    try:
        events = stream_events(stream.read_text(encoding="utf-8", errors="replace"))
    except OSError:
        return None, ""
    if any(e.get("jsonrpc") == "2.0" for e in events):
        return acp_cost(events), ""
    results = [e for e in events if e.get("type") == "result"]
    if results:
        return claude_cost(results[-1]), ""
    try:
        return estimate_claude_stream_cost(events), ""
    except ValueError as e:
        return None, f" (partial stream cost unavailable: {e})"


def stream_cost(stream: Path) -> dict | None:
    """The cost a cut-off call reported: the result event, or an estimate from partial message usage."""
    cost, _ = stream_cost_and_note(stream)
    return cost


def stream_note(stream: Path | None) -> str:
    """What the kept stream holds, for the reason of a call that was cut off: counts only, never the model's text."""
    if not stream:
        return ""
    try:
        events = stream_events(stream.read_text(encoding="utf-8", errors="replace"))
    except OSError:
        return ""
    if any(e.get("jsonrpc") == "2.0" for e in events):
        tools = sum(1 for e in events if acp_update(e).get("sessionUpdate") == "tool_call")
        return f" (partial stream kept in /out/{STREAM_FILE}: {len(events)} ACP messages, {tools} tool calls)"
    turns = [e for e in events if e.get("type") == "assistant"]
    tools = sum(1 for e in turns for b in (e.get("message") or {}).get("content", []) if isinstance(b, dict) and b.get("type") == "tool_use")
    return f" (partial stream kept in /out/{STREAM_FILE}: {len(events)} events, {len(turns)} assistant messages, {tools} tool calls)"


def _num(x) -> int:
    return x if isinstance(x, int) and not isinstance(x, bool) and x >= 0 else 0


def claude_cost(doc: dict) -> dict | None:
    """The role's cost from claude's result object (the --output-format json document, or the final "result" event of
    stream-json, which has the same fields). None if it carries no valid total_cost_usd."""
    usd = doc.get("total_cost_usd")
    if not (isinstance(usd, (int, float)) and not isinstance(usd, bool) and usd >= 0):
        return None
    cost = {"usd": float(usd)}
    u = doc.get("usage") if isinstance(doc.get("usage"), dict) else {}
    # input_tokens = what the CLI counts as input, including the cache; if it says nothing, the field is not written.
    # The cache counters travel apart (they are part of input_tokens), only when the CLI reported them.
    input_total = _num(u.get("input_tokens")) + _num(u.get("cache_creation_input_tokens")) + _num(u.get("cache_read_input_tokens"))
    if input_total:
        cost["input_tokens"] = input_total
    for key in ("cache_read_input_tokens", "cache_creation_input_tokens"):
        if key in u and _num(u[key]) == u[key] and not isinstance(u[key], bool):
            cost[key] = u[key]
    # model turns of the call: num_turns is in the same result object
    if _num(doc.get("num_turns")) > 0 and not isinstance(doc.get("num_turns"), bool):
        cost["turns"] = doc["num_turns"]
    if _num(u.get("output_tokens")):
        cost["output_tokens"] = _num(u.get("output_tokens"))
    return cost


def claude_result(stdout: str) -> dict | None:
    """The result object of a claude -p call: the last "result" event of a stream-json output, else the single document of
    --output-format json. A stream with events but no result (the CLI died or was cut off) has none."""
    events = stream_events(stdout)
    results = [e for e in events if e.get("type") == "result"]
    if results:
        return results[-1]
    if any(e.get("type") in ("system", "assistant", "user", "stream_event") for e in events):
        return None
    return first_object(stdout)


def read_claude(stdout: str, stderr: str, code: int) -> tuple[str, dict | None, str | None]:
    """claude -p --output-format stream-json (or json): {type: result, subtype, is_error, result, total_cost_usd, usage, modelUsage}."""
    doc = claude_result(stdout)
    events = stream_events(stdout)
    if doc is None:
        if events:
            est_cost, price_note = None, ""
            try:
                est_cost = estimate_claude_stream_cost(events)
            except ValueError as e:
                price_note = f" ({e})"
            raise Failure(f"claude exited with {code} without a result event; the stream is kept in /out/{STREAM_FILE}: {clean(stderr)}{price_note}",
                          est_cost, kind="cli_no_result")
        raise Failure(f"claude exited with {code} and its output is not JSON: {clean(stderr or stdout)}", kind="cli_output_not_json")
    cost = claude_cost(doc)
    model = None
    mu = doc.get("modelUsage")
    if isinstance(mu, dict) and mu:
        # the model that spent the most; if there are no costs, the first one
        model = max(mu, key=lambda k: mu[k].get("costUSD", 0) if isinstance(mu[k], dict) and isinstance(mu[k].get("costUSD"), (int, float)) else 0)
    if doc.get("is_error") or doc.get("subtype", "success") != "success" or "result" not in doc:
        reason = doc.get("terminal_reason") if doc.get("is_error") and doc.get("terminal_reason") else doc.get("subtype") or "error"
        raise Failure(f"claude ended with {reason}: {clean(str(doc.get('result') or stderr))}", cost, model)
    if code != 0:
        raise Failure(f"claude exited with {code}: {clean(stderr)}", cost, model)
    return str(doc["result"]), cost, model


# Shell verification flags (a2dlc-aiz): inspect stream-json Bash/PowerShell calls for backgrounded, interrupted,
# timed-out, compound, or narrowed test commands. Reported in response.json as shell_flags (omitted when empty).
SHELL_TOOLS = frozenset({"Bash", "PowerShell"})
TEST_CMD_RE = re.compile(
    r"(?:^|[\s;&|])(?:(?:python3?|py)\s+-m\s+(?:pytest|unittest)|pytest|vitest|jest|mocha|phpunit|"
    r"(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?test|go\s+test|cargo\s+test|node\s+--test)(?:\s|$|[;|&])"
)
# Standalone & (background), not && and not fd redirections like 2>&1 or &>.
BG_AMP_RE = re.compile(r"(?<![&>])&(?![&>])")
NARROW_TEST_FLAG_RE = re.compile(r"(?:^|\s)(--passWithNoTests|--exclude|--skip|-k|-t|-run)(?:=|\s|$)")


def _compound_reason(cmd: str) -> str | None:
    if "\n" in cmd or "\r" in cmd:
        return "newline"
    if "||" in cmd:
        return "or-chain (||)"
    if "|" in cmd:
        return "pipe (|)"
    if ";" in cmd:
        return "semicolon (;)"
    if "$(" in cmd or "`" in cmd:
        return "command substitution"
    if BG_AMP_RE.search(cmd):
        return "background (&)"
    return None


def _result_text(block: dict) -> str:
    content = block.get("content")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(str(x.get("text", "")) for x in content if isinstance(x, dict))
    return ""


def inspect_claude_stream(events: list[dict]) -> list[dict]:
    """Return shell_flags from a claude stream-json event list (a2dlc-aiz). Empty list for plain runs."""
    calls: list[dict] = []
    by_id: dict[str, dict] = {}
    completed_bg_ids: set[str] = set()
    completed_any_bg = False

    for ev in events:
        if not isinstance(ev, dict):
            continue
        ev_type = ev.get("type")
        if ev_type == "assistant":
            content = (ev.get("message") or {}).get("content")
            if not isinstance(content, list):
                continue
            for block in content:
                if not isinstance(block, dict) or block.get("type") != "tool_use":
                    continue
                name = block.get("name")
                inp = block.get("input") if isinstance(block.get("input"), dict) else {}
                if name in ("TaskOutput", "BashOutput"):
                    tid = inp.get("task_id") or inp.get("bash_id")
                    if isinstance(tid, str) and tid:
                        completed_bg_ids.add(tid)
                if name not in SHELL_TOOLS:
                    continue
                cmd = str(inp.get("command") or "").strip()
                if not cmd:
                    continue
                rec = {
                    "id": str(block.get("id") or ""),
                    "command": cmd,
                    "run_in_background": bool(inp.get("run_in_background")),
                    "bg_id": None,
                    "interrupted": False,
                    "timed_out": False,
                    "timeout_ms": None,
                }
                calls.append(rec)
                if rec["id"]:
                    by_id[rec["id"]] = rec
        elif ev_type == "user":
            tur = ev.get("tool_use_result") if isinstance(ev.get("tool_use_result"), dict) else {}
            content = (ev.get("message") or {}).get("content")
            if isinstance(content, str) and "<task-notification>" in content and "completed" in content.lower():
                completed_any_bg = True
                for m in re.findall(r"<task-id>([^<]+)</task-id>", content):
                    completed_bg_ids.add(m.strip())
            if not isinstance(content, list):
                continue
            for block in content:
                if not isinstance(block, dict):
                    continue
                if block.get("type") == "text":
                    txt = str(block.get("text") or "")
                    if "<task-notification>" in txt and "completed" in txt.lower():
                        completed_any_bg = True
                        for m in re.findall(r"<task-id>([^<]+)</task-id>", txt):
                            completed_bg_ids.add(m.strip())
                    continue
                if block.get("type") != "tool_result":
                    continue
                rec = by_id.get(str(block.get("tool_use_id") or ""))
                if not rec:
                    continue
                txt = _result_text(block)
                low = txt.lower()
                bg_id = tur.get("backgroundTaskId") or block.get("backgroundTaskId")
                if isinstance(bg_id, str) and bg_id:
                    rec["bg_id"] = bg_id
                if tur.get("interrupted") or block.get("interrupted") or (block.get("is_error") and "interrupted" in low):
                    rec["interrupted"] = True
                t_ms = tur.get("timedOutAfterMs") or block.get("timedOutAfterMs")
                if t_ms is not None or (block.get("is_error") and ("timed out" in low or "timeout" in low)):
                    rec["timed_out"] = True
                    rec["timeout_ms"] = t_ms
        elif ev_type == "system" and ev.get("subtype") in ("task_notification", "task_completed"):
            tid = ev.get("task_id") or ev.get("backgroundTaskId")
            if isinstance(tid, str) and tid:
                completed_bg_ids.add(tid)
            elif ev.get("status") == "completed":
                completed_any_bg = True

    flags: list[dict] = []
    for rec in calls:
        cmd = rec["command"][:300]
        bg_amp = bool(BG_AMP_RE.search(rec["command"]))
        is_bg = rec["run_in_background"] or rec["bg_id"] is not None or bg_amp
        if is_bg:
            detail = "run_in_background=true" if rec["run_in_background"] else (
                f"backgroundTaskId={rec['bg_id']}" if rec["bg_id"] else "background (&)"
            )
            flags.append({"kind": "backgrounded", "command": cmd, "detail": detail})
            finished = (rec["bg_id"] in completed_bg_ids) if rec["bg_id"] else completed_any_bg
            if not finished:
                flags.append({"kind": "background_running", "command": cmd, "detail": f"{detail} still running at stream end"})
        if rec["interrupted"]:
            flags.append({"kind": "interrupted", "command": cmd, "detail": "tool call interrupted"})
        if rec["timed_out"]:
            detail = f"timedOutAfterMs={rec['timeout_ms']}" if rec["timeout_ms"] is not None else "command timed out"
            flags.append({"kind": "timed_out", "command": cmd, "detail": detail})
        if TEST_CMD_RE.search(rec["command"]):
            comp = _compound_reason(rec["command"])
            if comp:
                flags.append({"kind": "compound_test", "command": cmd, "detail": comp})
            m = NARROW_TEST_FLAG_RE.search(rec["command"])
            if m:
                flags.append({"kind": "narrowed_test", "command": cmd, "detail": m.group(1)})
    return flags


GEMINI_PRICES: dict[str, dict[str, float]] = {
    "gemini-2.5-pro": {"input": 1.25, "output": 10.0, "cache_read": 0.3125},
    "gemini-2.5-flash": {"input": 0.30, "output": 2.50, "cache_read": 0.075},
    "gemini-2.5-flash-lite": {"input": 0.10, "output": 0.40, "cache_read": 0.025},
    "gemini-2.0-flash": {"input": 0.10, "output": 0.40, "cache_read": 0.025},
}


def gemini_cost(doc: dict, model: str | None) -> dict | None:
    """Computes cost from Gemini CLI stats (explicit usd or GEMINI_PRICES from tokens). None when neither is available."""
    st = doc.get("stats")
    if not isinstance(st, dict):
        return None
    models = st.get("models") if isinstance(st.get("models"), dict) else {}
    entry = models.get(model) if (model and isinstance(models.get(model), dict)) else {}
    tokens = entry.get("tokens") if isinstance(entry.get("tokens"), dict) else {}
    raw_in = _num(tokens.get("prompt")) or _num(tokens.get("input"))
    cached = _num(tokens.get("cached"))
    out_t = (_num(tokens.get("candidates")) or _num(tokens.get("output"))) + _num(tokens.get("thoughts"))
    if raw_in == 0 and out_t == 0 and cached == 0:
        return None
    input_total = max(raw_in, cached)
    non_cached = max(0, input_total - cached)
    usd = entry.get("cost_usd") if isinstance(entry.get("cost_usd"), (int, float)) else None
    estimated = False
    if usd is None and model:
        norm = model.strip().lower()
        price = GEMINI_PRICES.get(norm) or GEMINI_PRICES.get(re.sub(r"-(?:preview|exp).*$", "", norm))
        if price is None:
            return None
        usd = round((non_cached * price["input"] + cached * price["cache_read"] + out_t * price["output"]) / 1_000_000.0, 6)
        estimated = True
    if usd is None or usd < 0:
        return None
    cost: dict = {"usd": float(usd), "input_tokens": input_total}
    if cached:
        cost["cache_read_input_tokens"] = cached
    if out_t:
        cost["output_tokens"] = out_t
    if estimated:
        cost["estimated"] = True
    return cost


def read_gemini(stdout: str, stderr: str, code: int) -> tuple[str, dict | None, str | None]:
    """gemini -p --output-format json: {response, stats, error?}. Computes token cost when stats include known model."""
    doc = first_object(stdout)
    if doc is None:
        raise Failure(f"gemini exited with {code} and its output is not JSON: {clean(stderr or stdout)}", kind="cli_output_not_json")
    model = None
    st = doc.get("stats")
    if isinstance(st, dict) and isinstance(st.get("models"), dict) and st["models"]:
        model = next(iter(st["models"]))
    cost = gemini_cost(doc, model)
    if doc.get("error"):
        e = doc["error"]
        raise Failure(f"gemini reported an error: {clean(e.get('message') if isinstance(e, dict) and e.get('message') else json.dumps(e))}", cost, model)
    if code != 0:
        raise Failure(f"gemini exited with {code}: {clean(stderr)}", cost, model)
    if not isinstance(doc.get("response"), str):
        raise Failure("gemini returned no response", cost, model)
    return doc["response"], cost, model


def gemini_proxy_env() -> None:
    """The egress proxy holds the Gemini key and the role gets its URL. gemini-cli takes a base URL for an auth type that its
    non-interactive mode refuses (over ACP it works), and wants a key. So the settings of the home it will use get the key's
    auth type, unless they have one, and the environment a placeholder key: the proxy sets the header. Call it once that home
    is set."""
    if os.environ.get("A2DLC_EGRESS_CREDENTIAL_PROXY") != "1" or not os.environ.get("GOOGLE_GEMINI_BASE_URL", "").strip():
        return
    os.environ.setdefault("GEMINI_API_KEY", "held-by-the-egress-proxy")
    path = Path(os.environ.get("GEMINI_CLI_HOME") or Path.home(), ".gemini", "settings.json")
    try:
        settings = json.loads(path.read_text(encoding="utf-8")) if path.exists() else {}
    except ValueError:
        return  # gemini-cli allows comments: rewriting the file would lose them
    auth = settings.setdefault("security", {}).setdefault("auth", {})
    if "selectedType" not in auth:
        auth["selectedType"] = "gemini-api-key"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(settings, indent=2), encoding="utf-8")


def acp_proxy_env() -> None:
    """The egress proxy holds the OpenRouter key and gives the role its URL for chat completions. An ACP agent calls
    the provider itself, so it gets that URL as a base (A2DLC_OPENROUTER_BASE_URL, for the agent's own config) and a
    placeholder key: the proxy sets the Authorization header."""
    url = os.environ.get("A2DLC_OPENROUTER_URL", "").strip()
    if os.environ.get("A2DLC_EGRESS_CREDENTIAL_PROXY") != "1" or not url:
        return
    os.environ["A2DLC_OPENROUTER_BASE_URL"] = url.removesuffix("/chat/completions")
    os.environ.setdefault("OPENROUTER_API_KEY", "held-by-the-egress-proxy")


def acp_ensure_session(base: list[str], sid: str) -> None:
    """`acpx prompt --session` exits with NO_SESSION unless the named session exists, so it is created (or found) first.
    HOME is the session folder by now (acp_session_args), so a later round finds the session of the round before."""
    work = work_dir()
    try:
        p = subprocess.run(base + ["sessions", "ensure", "--name", sid], stdin=subprocess.DEVNULL, capture_output=True,
                           text=True, encoding="utf-8", cwd=str(work) if work.is_dir() else None, env=os.environ.copy(),
                           timeout=120)
    except subprocess.TimeoutExpired:
        raise Failure("acpx sessions ensure did not answer in 120 s") from None
    if p.returncode != 0:
        raise Failure(f"acpx sessions ensure exited with {p.returncode}: {(p.stderr or p.stdout).strip()[:500]}")


def acp_budget() -> float | None:
    """A2DLC_BUDGET_USD as a positive number, or None (no budget stop)."""
    raw = os.environ.get("A2DLC_BUDGET_USD", "").strip()
    if not raw:
        return None
    try:
        budget = float(raw)
    except ValueError:
        raise Failure(f"A2DLC_BUDGET_USD={raw!r} is not a number")
    if budget <= 0:
        raise Failure(f"A2DLC_BUDGET_USD={raw!r} must be positive")
    return budget


# acpx exit codes (docs/exit-codes.md of acpx) that say more than "the agent or the runtime failed"
ACPX_EXITS = {2: "usage error", 3: "timed out", 5: "every permission request was denied", 130: "interrupted"}


def acp_update(msg: dict) -> dict:
    """The update of a session/update notification, or {}."""
    if msg.get("method") != "session/update" or not isinstance(msg.get("params"), dict):
        return {}
    update = msg["params"].get("update")
    return update if isinstance(update, dict) else {}


def acp_cost(messages: list[dict]) -> dict | None:
    """The session's cost from the last usage_update that carries one in USD: ACP reports it cumulative for the session,
    and an exec is one session. None if the agent reported no USD: usage_update's token counts are the context window,
    not billed tokens, so they are not turned into a cost."""
    usd = None
    for msg in messages:
        update = acp_update(msg)
        cost = update.get("cost") if update.get("sessionUpdate") == "usage_update" else None
        if isinstance(cost, dict) and str(cost.get("currency", "")).upper() == "USD":
            amount = cost.get("amount")
            if isinstance(amount, (int, float)) and not isinstance(amount, bool) and amount >= 0:
                usd = float(amount)
    return {"usd": usd} if usd is not None else None


OPENCODE_DB = ".local/share/opencode/opencode.db"


def store_cost(since_ms: int) -> dict | None:
    """The USD an ACP agent recorded in its own store for the steps it finished since since_ms, for a call whose stream
    carries none: OpenCode sends usage_update only when a prompt turn ends, so a turn cut at the cap or stopped mid-way
    reports nothing, while its sqlite (under the role's ephemeral HOME) holds every finished step's cost. A step still in
    flight is not counted.
    shortcut: only OpenCode's store is read, upgrade when another agent reports USD only at the end of its turn."""
    db = Path(os.environ.get("HOME", "/nonexistent")) / OPENCODE_DB
    if not db.is_file():
        return None
    try:
        con = sqlite3.connect(f"{db.resolve().as_uri()}?mode=ro", uri=True, timeout=1)
        try:
            rows = con.execute("SELECT data FROM part WHERE time_created >= ?", (since_ms,)).fetchall()
        finally:
            con.close()
    except sqlite3.Error:
        return None
    usd = None
    for (data,) in rows:
        try:
            part = json.loads(data)
        except (TypeError, ValueError):
            continue
        cost = part.get("cost") if isinstance(part, dict) and part.get("type") == "step-finish" else None
        if isinstance(cost, (int, float)) and not isinstance(cost, bool) and cost >= 0:
            usd = (usd or 0.0) + float(cost)
    return {"usd": usd} if usd is not None else None


def read_acp(stdout: str, stderr: str, code: int) -> tuple[str, dict | None, str | None]:
    """acpx --format json --json-strict: the raw ACP JSON-RPC messages, one per line. The answer is the agent's message
    chunks joined; the call is done when session/prompt answers with a stopReason. acpx does not prove which model
    answered, so no model is reported."""
    messages = [m for m in stream_events(stdout) if m.get("jsonrpc") == "2.0"]
    cost = acp_cost(messages)
    results = [m["result"] for m in messages if isinstance(m.get("result"), dict) and "stopReason" in m["result"]]
    exit_note = f" ({ACPX_EXITS[code]})" if code in ACPX_EXITS else ""
    if not results:
        errors = [m["error"] for m in messages if isinstance(m.get("error"), dict)]
        detail = clean(str(errors[-1].get("message") or errors[-1])) if errors else clean(stderr)
        if messages:
            raise Failure(f"acpx exited with {code}{exit_note} without a result event; the stream is kept in /out/{STREAM_FILE}: {detail}", cost)
        raise Failure(f"acpx exited with {code}{exit_note} and its output is not JSON: {detail or clean(stdout)}", cost)
    stop = results[-1]["stopReason"]
    if code != 0:
        raise Failure(f"acpx exited with {code}{exit_note}: {clean(stderr)}", cost)
    if stop != "end_turn":
        raise Failure(f"the agent ended with {stop}", cost)
    text = "".join(str((u.get("content") or {}).get("text", "")) for u in map(acp_update, messages)
                   if u.get("sessionUpdate") == "agent_message_chunk" and isinstance(u.get("content"), dict))
    if not text.strip():
        raise Failure("the agent ended its turn without a message", cost)
    return text, cost, None


# ---------- model response ----------


def model_object(text: str) -> dict:
    """The object {status, reason, files, payload} that the model was supposed to return, with or without a code block."""
    t = text.strip()
    t = re.sub(r"^```[a-zA-Z]*\s*\n|\n```\s*$", "", t) if t.startswith("```") else t
    obj = first_object(t)
    if obj is None or "status" not in obj:
        raise Failure("the model's answer is not the requested JSON object (no status): " + clean(text, 200))
    return obj


def clean_path(p) -> str:
    if not isinstance(p, str) or not p or p != posixpath.normpath(p) or p.startswith("/") or p.startswith("../") or "\\" in p or p == ".":
        raise Failure(f"invalid file path in files: {p!r}")
    return p


def validate_model(obj: dict, builder: bool, delivery_files: bool = False) -> tuple[str, str | None, list[tuple[str, str]], dict]:
    """delivery_files: builder without tools (openrouter), which delivers its work in files instead of editing /work."""
    status = obj.get("status")
    if status not in ("ok", "refused"):
        raise Failure(f"invalid model status: {status!r}")
    reason = obj.get("reason")
    if reason is not None and not isinstance(reason, str):
        raise Failure("model reason is not text")
    if status == "refused" and not (reason or "").strip():
        raise Failure("the model refused without saying why")
    files = obj.get("files", [])
    payload = obj.get("payload", {})
    if not isinstance(files, list) or not isinstance(payload, dict):
        raise Failure("files must be a list and payload an object")
    seen, output = set(), []
    for f in files:
        if not isinstance(f, dict) or set(f) != {"path", "content"} or not isinstance(f["content"], str):
            raise Failure("each element of files must be {path, content}")
        p = clean_path(f["path"])
        if p in seen:
            raise Failure(f"files repeats {p}")
        seen.add(p)
        output.append((p, f["content"]))
    if status == "ok" and builder and output and not delivery_files:
        raise Failure("a builder edits /work: files must be []")
    if status == "ok" and builder and delivery_files and not output:
        raise Failure("a builder without tools delivers its work in files: it answered ok with no file at all")
    if status == "ok" and builder:
        if not isinstance(payload.get("summary"), str) or not payload["summary"].strip():
            raise Failure("builder payload: summary (text) is required")
        if delivery_files:
            # what counts is what gets written to /work: files_changed is computed from files
            payload = {"summary": payload["summary"], "files_changed": [p for p, _ in output],
                       **({"lemmas": payload["lemmas"]} if "lemmas" in payload else {})}
        fc = payload.get("files_changed")
        if not {"summary", "files_changed"} <= set(payload) or not set(payload) <= {"summary", "files_changed", "lemmas"}:
            raise Failure("builder payload: summary (text) and files_changed (list) are required; lemmas is optional, no other keys")
        if not isinstance(fc, list) or any(not isinstance(x, str) or not x for x in fc) or len(set(fc)) != len(fc):
            raise Failure("payload.files_changed must be a list of paths (non-empty text) with no repeats")
        if "lemmas" in payload:
            payload = {**payload, "lemmas": validate_lemmas(payload["lemmas"])}
    return status, (reason.strip() if reason else None), output, payload


def validate_lemmas(lemmas: object) -> list[dict]:
    """payload.lemmas of a builder (role-payloads.schema.json builder_response): each lemma names an internal function
    and states its postcondition as text. Only a critical slice lists lemmas; the adapter checks the shape only."""
    if not isinstance(lemmas, list):
        raise Failure("payload.lemmas must be a list of {name, postcondition}")
    out = []
    for x in lemmas:
        if not isinstance(x, dict) or set(x) != {"name", "postcondition"} \
                or not all(isinstance(x[k], str) and x[k].strip() for k in ("name", "postcondition")):
            raise Failure(f"each payload.lemmas element must be {{name, postcondition}} with text: {clean(json.dumps(x), 120)}")
        out.append({"name": x["name"], "postcondition": x["postcondition"]})
    return out


def validate_propose(payload: dict, files: list[tuple[str, str]]) -> None:
    """propose_properties (role-payloads.schema.json propose_response): ok means at least one property, each one
    naming its target, its text and a delivered test file. The test files live under tests/ and nowhere else."""
    if set(payload) != {"properties"} or not isinstance(payload["properties"], list):
        raise Failure("propose_properties payload: properties (list) is required and there are no other keys")
    if not payload["properties"]:
        raise Failure("propose_properties answered ok with no property: refuse with the reason instead")
    delivered = {p for p, _ in files}
    for p in sorted(delivered):
        if not p.startswith("tests/"):
            raise Failure(f"propose_properties delivers {p}: test files go under tests/ and nowhere else")
    for x in payload["properties"]:
        if not isinstance(x, dict) or set(x) != {"target", "property", "file"}:
            raise Failure("each payload.properties element must be {target, property, file}")
        if not isinstance(x["target"], str) or not TARGET_ID.match(x["target"]):
            raise Failure(f"payload.properties target must be <file>::<symbol>: {x['target']!r}")
        if not isinstance(x["property"], str) or not x["property"].strip():
            raise Failure("payload.properties property must be text")
        if not isinstance(x["file"], str) or x["file"] not in delivered:
            raise Failure(f"payload.properties names {x['file']!r}, which is not one of the delivered files")


def validate_planner(payload: dict, files: list[tuple[str, str]]) -> None:
    """planner (role-payloads.schema.json planner_response): ok means a plan, and nothing else. The planner writes no
    file: it proposes the decomposition, the core's plan gates judge it and decode it strictly."""
    if files:
        raise Failure(f"the planner delivers files ({', '.join(sorted(p for p, _ in files))}): it answers a plan only")
    if set(payload) != {"plan"} or not isinstance(payload["plan"], dict):
        raise Failure("planner payload: plan (object) is required and there are no other keys")
    slices = payload["plan"].get("slices")
    if not isinstance(slices, list) or not slices:
        raise Failure("planner answered ok with a plan without slices: refuse with the reason instead")


def write_files(base: Path, files: list[tuple[str, str]]) -> list[dict]:
    hashed = []
    for p, content in files:
        destination = base / p
        destination.parent.mkdir(parents=True, exist_ok=True)
        data = content.encode("utf-8")
        destination.write_bytes(data)
        hashed.append({"path": p, "sha256": "sha256:" + hashlib.sha256(data).hexdigest()})
    return hashed


def payload_saboteur(model: dict, hashed: list[dict]) -> dict:
    if not hashed:
        raise Failure("the saboteur answered ok with no test file in files")
    targets = model.get("targets", [])
    if not isinstance(targets, list) or not all(isinstance(t, str) and TARGET_ID.match(t) for t in targets) or len(set(targets)) != len(targets):
        raise Failure("payload.targets must be a list of '<path>::<symbol>' with no repeats")
    return {"test_files": hashed, "targets": targets}


# ---------- main ----------


def response(req: dict, status: str, payload: dict, reason: str | None = None, cost: dict | None = None, model: str | None = None,
             kind: str | None = None, shell_flags: list[dict] | None = None) -> dict:
    out = {"schema_version": 1, "run_id": req["run_id"], "role": req["role"], "stage": req["stage"], "attempt": req["attempt"],
           "status": status, "cost": cost, "payload": payload}
    if reason:
        out["reason"] = reason
    if kind and status == "error":
        out["error_kind"] = kind
    if model:
        out["model"] = model
    if shell_flags:
        out["shell_flags"] = shell_flags
    return out


def write_response(path: Path, doc: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(doc, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")


def run(req: dict, request_path: Path, out_dir: Path) -> dict:
    role, stage = req["role"], req["stage"]
    # the core sets both values twice (request.json and environment): if they do not match, something launched the wrong role
    for var, value in (("A2DLC_ROLE", role), ("A2DLC_STAGE", stage)):
        if os.environ.get(var) and os.environ[var] != value:
            raise Failure(f"{var}={os.environ[var]!r} does not match request.json ({value!r})")
    builder = is_builder(role)
    llm = (os.environ.get("A2DLC_LLM") or "claude").strip().lower()
    cmd = cli_command(llm, builder) if llm not in ("openrouter", "entropos") else []
    resumed_claude = False
    if builder and llm == "claude":
        sflags = session_args(req)
        i = cmd.index("--no-session-persistence")
        cmd[i:i + 1] = sflags
        resumed_claude = sflags[0] == "--resume"
        plugin_dir = role_plugin_dir()
        if plugin_dir:
            cmd += ["--plugin-dir", plugin_dir]
            if not os.environ.get("HARNESS_DATA_DIR", "").strip():
                os.environ["HARNESS_DATA_DIR"] = str(out_dir.resolve() / "harness")
    elif builder and llm == "gemini":
        cmd += gemini_session_args(req)
    elif llm == "acp":
        agent = bounded_acp_agent(os.environ.get("A2DLC_ACP_AGENT", "").strip(), *tool_bounds(builder))
        acp_tail = (builder and acp_session_args(req)) or ["exec", "--file", "-"]
        cmd = cmd[:-3] + ["--agent", agent]
        acp_proxy_env()
        if acp_tail[0] == "prompt":
            acp_ensure_session(cmd, acp_tail[2])
        cmd += acp_tail
    if llm == "gemini":
        gemini_proxy_env()
    work = work_dir()
    without_tools = builder and llm in ("openrouter", "entropos")
    if without_tools and not work.is_dir():
        raise Failure(f"a builder needs {work} and it does not exist")
    fb_work = feedback_work_files(req, work) if builder and not without_tools else None
    req_text = request_path.read_text(encoding="utf-8")
    if resumed_claude:
        prompt = build_resumed_prompt(role, req_text, fb_work)
    else:
        prompt = build_prompt(role, stage, instructions(req), req_text,
                              input_files(request_path.parent, request_path), work_files(work) if without_tools else None, fb_work)
    print(f"a2dlc-roles: role={role} stage={stage} llm={llm} prompt={len(prompt.encode('utf-8'))}B", file=sys.stderr)
    shell_flags: list[dict] = []
    if llm == "openrouter":
        text, cost, model = call_openrouter(prompt)
    elif llm == "entropos":
        text, cost, model = call_entropos(prompt)
    else:
        # claude's and acp's event streams stay in /out for every call, cut off or not; gemini has none
        stream = out_dir / STREAM_FILE if llm in ("claude", "acp") else None
        budget = acp_budget() if llm == "acp" else None
        since = int(time.time() * 1000)
        try:
            if builder and work.is_dir():
                stdout, stderr, code = call_cli(cmd, prompt, str(work), stream, budget)
            else:
                # the other roles touch nothing: ephemeral cwd, so /out only carries what the role delivers
                with tempfile.TemporaryDirectory() as tmp:
                    stdout, stderr, code = call_cli(cmd, prompt, tmp, stream, budget)
            if builder and llm == "claude":
                shell_flags = inspect_claude_stream(stream_events(stdout))
            text, cost, model = {"claude": read_claude, "acp": read_acp}.get(llm, read_gemini)(stdout, stderr, code)
        except Failure as f:
            if builder and llm == "claude":
                f.cost = own_cost(f.cost)
            if llm == "acp" and f.cost is None:
                f.cost = store_cost(since)
            raise
        if builder and llm == "claude":
            cost = own_cost(cost)
        if llm == "acp" and cost is None:
            cost = store_cost(since)
    try:
        status, reason, files, payload = validate_model(model_object(text), builder, without_tools)
    except Failure as f:
        raise Failure(f.reason, cost, model, f.kind)
    try:
        if status == "refused":
            return response(req, "refused", {}, reason, cost, model, shell_flags=shell_flags)
        if role == PROPOSE_ROLE:
            validate_propose(payload, files)
        if role == PLANNER_ROLE:
            validate_planner(payload, files)
        if role == "saboteur":
            hashed = write_files(out_dir / "tests", files)
            payload = payload_saboteur(payload, hashed)
        elif without_tools:
            # the builder's work goes to /work, which is what the core turns into a candidate; /out only carries response.json
            write_files(work, files)
        else:
            write_files(out_dir / "files", files)
        return response(req, "ok", payload, reason, cost, model, shell_flags=shell_flags)
    except Failure as f:
        raise Failure(f.reason, cost, model, f.kind)


def main() -> int:
    request_path = Path(os.environ.get("A2DLC_REQUEST") or "/in/request.json")
    response_path = Path(os.environ.get("A2DLC_RESPONSE") or "/out/response.json")
    try:
        req = read_request(request_path)
    except (OSError, ValueError) as e:
        print(f"a2dlc-roles: cannot read {request_path}: {e}", file=sys.stderr)
        return 1
    try:
        doc = run(req, request_path, response_path.parent)
        write_response(response_path, doc)
        return 0
    except Failure as f:
        write_response(response_path, response(req, "error", {}, f.reason, f.cost, f.model, f.kind))
        print(f"a2dlc-roles: error: {f.reason}", file=sys.stderr)
        return 1
    except Exception as e:  # nothing escapes without a response.json: the core would count it as invalid_response with no reason
        write_response(response_path, response(req, "error", {}, f"internal adapter failure: {type(e).__name__}: {clean(str(e))}"))
        print(f"a2dlc-roles: internal failure: {type(e).__name__}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
