"""Network-free tests for shell_flags inspection in roles/adapter.py (a2dlc-aiz).

  python -I -X utf8 roles/tests/test_shell_flags.py
"""
from __future__ import annotations

import importlib.util
import json
import unittest
from pathlib import Path

ADAPTER = Path(__file__).resolve().parents[1] / "adapter.py"


def load_adapter():
    spec = importlib.util.spec_from_file_location("a2dlc_adapter_shell_flags", ADAPTER)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


adapter = load_adapter()


def _bash_events(tool_id: str, command: str, *, run_in_background: bool = False, result: dict | None = None,
                 tool_use_result: dict | None = None) -> list[dict]:
    inp: dict = {"command": command}
    if run_in_background:
        inp["run_in_background"] = True
    tool_res = {"type": "tool_result", "tool_use_id": tool_id, "content": "ok"}
    if result:
        tool_res.update(result)
    user_ev: dict = {"type": "user", "message": {"role": "user", "content": [tool_res]}}
    if tool_use_result:
        user_ev["tool_use_result"] = tool_use_result
    return [
        {"type": "assistant", "message": {"role": "assistant", "content": [
            {"type": "tool_use", "id": tool_id, "name": "Bash", "input": inp}
        ]}},
        user_ev,
    ]


class ShellFlagsTest(unittest.TestCase):
    def test_plain_test_command_reports_nothing(self):
        events = [
            {"type": "system", "subtype": "init"},
            *_bash_events("t1", "python -m pytest -q tests/test_calc.py"),
            {"type": "result", "subtype": "success", "is_error": False, "result": "{}"},
        ]
        flags = adapter.inspect_claude_stream(events)
        self.assertEqual(flags, [])
        doc = adapter.response({"run_id": "run-1", "role": "builder_primary", "stage": "3", "attempt": 1},
                               "ok", {"summary": "done", "files_changed": []}, shell_flags=flags)
        self.assertNotIn("shell_flags", doc)

    def test_backgrounded_still_running_at_stream_end(self):
        events = [
            *_bash_events("t1", "pytest -q", run_in_background=True, tool_use_result={"backgroundTaskId": "bg-42"}),
            {"type": "result", "subtype": "success", "is_error": False, "result": "{}"},
        ]
        flags = adapter.inspect_claude_stream(events)
        kinds = [f["kind"] for f in flags]
        self.assertIn("backgrounded", kinds)
        self.assertIn("background_running", kinds)

    def test_backgrounded_completed_before_end_is_not_still_running(self):
        events = [
            *_bash_events("t1", "pytest -q", run_in_background=True, tool_use_result={"backgroundTaskId": "bg-7"}),
            {"type": "assistant", "message": {"role": "assistant", "content": [
                {"type": "tool_use", "id": "t2", "name": "TaskOutput", "input": {"task_id": "bg-7"}}
            ]}},
            {"type": "result", "subtype": "success", "is_error": False, "result": "{}"},
        ]
        kinds = [f["kind"] for f in adapter.inspect_claude_stream(events)]
        self.assertIn("backgrounded", kinds)
        self.assertNotIn("background_running", kinds)

    def test_interrupted_and_timed_out_calls_are_flagged(self):
        events = [
            *_bash_events("t1", "pytest -q", tool_use_result={"interrupted": True}),
            *_bash_events("t2", "go test ./...", tool_use_result={"timedOutAfterMs": 120000}),
        ]
        flags = adapter.inspect_claude_stream(events)
        kinds = [f["kind"] for f in flags]
        self.assertEqual(kinds, ["interrupted", "timed_out"])

    def test_compound_and_narrowed_test_commands_are_flagged(self):
        events = [
            *_bash_events("t1", "pytest -q | tail -n 5"),
            *_bash_events("t2", "npm test || true"),
            *_bash_events("t3", "go test ./...; echo ok"),
            *_bash_events("t4", "pytest -k smoke"),
            *_bash_events("t5", "vitest --passWithNoTests"),
            *_bash_events("t6", "go test -run TestFoo ./pkg"),
        ]
        flags = adapter.inspect_claude_stream(events)
        kinds = [f["kind"] for f in flags]
        self.assertEqual(kinds, [
            "compound_test", "compound_test", "compound_test",
            "narrowed_test", "narrowed_test", "narrowed_test",
        ])

    def test_response_carries_shell_flags_when_present(self):
        flags = [{"kind": "compound_test", "command": "pytest | head", "detail": "pipe (|)"}]
        doc = adapter.response({"run_id": "run-1", "role": "builder_primary", "stage": "3", "attempt": 1},
                               "ok", {"summary": "done", "files_changed": []}, shell_flags=flags)
        self.assertEqual(doc["shell_flags"], flags)


if __name__ == "__main__":
    unittest.main()
