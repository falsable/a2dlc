"""Network-free before/after measurement and tests for role prompt context trimming (a2dlc-awi).

  python -I -X utf8 roles/tests/test_prompt_trim.py
"""
from __future__ import annotations

import importlib.util
import json
import unittest
from pathlib import Path

ADAPTER = Path(__file__).resolve().parents[1] / "adapter.py"


def load_adapter():
    spec = importlib.util.spec_from_file_location("a2dlc_adapter_prompt_trim", ADAPTER)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


adapter = load_adapter()


def _sample_builder_round2_request() -> tuple[str, list[tuple[str, str]]]:
    tier0_fb = {
        "schema_version": 1,
        "findings": [
            {"kind": "test", "file": "src/calc.py", "line": 14, "message": "AssertionError: expected 42, got 0"},
            {"kind": "lint", "file": "src/calc.py", "line": 3, "message": "unused import os"},
        ],
    }
    intent = {"schema_version": 1, "slice_id": "calc.v1", "goal": "Fix mean calculation on empty list", "invariants": ["never divide by zero"]}
    req = {
        "schema_version": 1,
        "run_id": "run-3f9a1c2b7d4e",
        "slice_id": "calc.v1",
        "mode": "lite",
        "role": "builder_primary",
        "stage": "3",
        "attempt": 2,
        "workdir": "/work",
        "inputs": [
            {"path": "/in/intent.json", "sha256": "a" * 64},
            {"path": "/in/contract.json", "sha256": "b" * 64},
            {"path": "/in/probes.json", "sha256": "c" * 64},
            {"path": "/in/tier0_feedback.json", "sha256": "d" * 64},
        ],
        "payload": {
            "round": 2,
            "max_rounds": 3,
            "engine_language": "python",
            "paradigm": "guided",
            "header": {
                "slice_id": "calc.v1",
                "mode": "lite",
                "protected_invariants": ["never divide by zero"],
                "rejected_alternatives": [],
                "do_not_refactor": [],
            },
            "intent": intent,
            "tier0_feedback": tier0_fb,
        },
    }
    inputs = [
        ("contract.json", json.dumps({"schema_version": 1, "slice_id": "calc.v1"}, indent=2)),
        ("intent.json", json.dumps(intent, indent=2)),
        ("tier0_feedback.json", json.dumps(tier0_fb, indent=2)),
    ]
    return json.dumps(req, indent=2), inputs


class PromptTrimTest(unittest.TestCase):
    def test_build_prompt_drops_envelope_and_embedded_duplicates(self):
        req_text, inputs = _sample_builder_round2_request()
        raw_size = len(req_text) + sum(len(c) for _, c in inputs)
        prompt = adapter.build_prompt("builder_primary", "3", "# Role: Builder", req_text, inputs)
        # Envelope noise removed, role & policy-visible artifacts kept.
        self.assertNotIn("a" * 64, prompt)
        self.assertNotIn('"run_id"', prompt)
        self.assertNotIn('"workdir"', prompt)
        self.assertIn('"role": "builder_primary"', prompt)
        self.assertIn("### contract.json", prompt)
        # Embedded duplicates omitted from /in listing, still present once in request.json.
        self.assertNotIn("### tier0_feedback.json", prompt)
        self.assertNotIn("### intent.json", prompt)
        self.assertEqual(prompt.count("AssertionError: expected 42, got 0"), 1)
        # Prompt inputs section is strictly smaller than raw untrimmed inputs.
        inputs_section = prompt.split("### request.json", 1)[1]
        self.assertLess(len(inputs_section), raw_size)

    def test_build_resumed_prompt_drops_static_round1_payload(self):
        req_text, _ = _sample_builder_round2_request()
        prompt = adapter.build_resumed_prompt("builder_primary", req_text, [("src/calc.py", "def mean(xs): return 0\n")])
        self.assertNotIn("a" * 64, prompt)
        self.assertNotIn('"header"', prompt)
        self.assertNotIn('"intent"', prompt)
        self.assertIn('"role": "builder_primary"', prompt)
        self.assertIn("AssertionError: expected 42, got 0", prompt)
        self.assertLess(len(prompt), len(req_text))

    def test_non_embedded_inputs_are_never_dropped(self):
        req_text = json.dumps({"role": "saboteur", "stage": "4", "payload": {"round": 1}})
        inputs = [("signatures.json", '{"files":[]}'), ("intent.json", '{"goal":"x"}')]
        prompt = adapter.build_prompt("saboteur", "4", "# Role: Saboteur", req_text, inputs)
        self.assertIn("### signatures.json", prompt)
        self.assertIn("### intent.json", prompt)


if __name__ == "__main__":
    unittest.main()
