import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import format_pr_comment


SCRIPT_PATH = Path(__file__).resolve().parent / "format_pr_comment.py"


class TestFormatPrComment(unittest.TestCase):
    def _write_verdict(self, tmpdir: str, payload: object) -> Path:
        path = Path(tmpdir) / "verdict.json"
        if isinstance(payload, str):
            path.write_text(payload, encoding="utf-8")
        else:
            path.write_text(json.dumps(payload), encoding="utf-8")
        return path

    def test_fail_with_counterexample(self) -> None:
        verdict = {
            "schema_version": 1,
            "a2dlc_version": "0.6.1",
            "verdict": "FAIL",
            "base_ref": "9d45962efcf863c3befa0b39d5748ede2ae5870e",
            "tree_hash": "git-tree:4b825dc642cb6eb9a060e54bf8d69288fbee4904",
            "created_at": "2026-10-16T12:00:00Z",
            "targets": [
                {
                    "target": "src/lib/routes.ts::tabToPath",
                    "engine": "fast-check",
                    "engine_version": "3.23.2",
                    "verdict": "FAIL",
                    "reason": "output mismatch on input",
                    "search_budget": {"examples": 2000, "seed": 42},
                    "generators": "repo_override",
                    "typed": True,
                    "domain_guard": None,
                    "equivalence": "strict",
                    "counterexample": {
                        "args": '["playground","developer"]',
                        "old": '{"ok":"/app/playground?plan=developer"}',
                        "new": '{"ok":"/app/connect?plan=developer"}',
                    },
                    "waived": False,
                }
            ],
            "out_of_scope": [],
            "pending_waivers": [],
        }
        with tempfile.TemporaryDirectory() as tmp:
            path = self._write_verdict(tmp, verdict)
            out = format_pr_comment.format_verdict_file(path, exit_status=1)

        lines = out.splitlines()
        self.assertEqual(lines[0], "<!-- a2dlc-check -->")
        self.assertIn("FAIL", out)
        self.assertIn("src/lib/routes.ts::tabToPath", out)
        self.assertIn("output mismatch on input", out)
        self.assertIn("```text", out)
        self.assertIn('args: ["playground","developer"]', out)
        self.assertIn('old:  {"ok":"/app/playground?plan=developer"}', out)
        self.assertIn('new:  {"ok":"/app/connect?plan=developer"}', out)
        self.assertIn(".a2dlc/waivers.json", out)
        self.assertIn("a2dlc approve", out)
        self.assertIn('"target": "src/lib/routes.ts::tabToPath"', out)

    def test_inconclusive_with_nop_oracle_test(self) -> None:
        verdict = {
            "schema_version": 1,
            "a2dlc_version": "0.6.1",
            "verdict": "INCONCLUSIVE",
            "base_ref": "9d45962efcf863c3befa0b39d5748ede2ae5870e",
            "tree_hash": "git-tree:4b825dc642cb6eb9a060e54bf8d69288fbee4904",
            "created_at": "2026-10-16T12:00:00Z",
            "targets": [],
            "out_of_scope": [],
            "pending_waivers": ["tests/test_calc.py::tests.test_calc::test_media"],
            "tests": [
                {
                    "target": "tests/test_calc.py::tests.test_calc::test_media",
                    "gate": "nop_oracle",
                    "verdict": "INCONCLUSIVE",
                    "reason": "test could not be evaluated on base with stubs",
                    "base": "error",
                    "candidate": "passed",
                    "waived": False,
                }
            ],
        }
        with tempfile.TemporaryDirectory() as tmp:
            path = self._write_verdict(tmp, verdict)
            out = format_pr_comment.format_verdict_file(path, exit_status=2)

        self.assertTrue(out.startswith("<!-- a2dlc-check -->\n"))
        self.assertIn("INCONCLUSIVE", out)
        self.assertIn("nop_oracle", out)
        self.assertIn("tests/test_calc.py::tests.test_calc::test_media", out)
        self.assertIn("test could not be evaluated on base with stubs", out)
        self.assertIn("`base`: `error`, `candidate`: `passed`", out)
        self.assertIn("Pending Waivers", out)

    def test_pass_single_line_summary(self) -> None:
        verdict = {
            "schema_version": 1,
            "a2dlc_version": "0.6.1",
            "verdict": "PASS",
            "base_ref": "9d45962efcf863c3befa0b39d5748ede2ae5870e",
            "tree_hash": "git-tree:4b825dc642cb6eb9a060e54bf8d69288fbee4904",
            "created_at": "2026-10-16T12:00:00Z",
            "targets": [
                {
                    "target": "src/calc.py::media",
                    "engine": "crosshair-diffbehavior",
                    "engine_version": "0.0.111",
                    "verdict": "PASS",
                    "search_budget": {"iterations": 216, "per_condition_timeout_s": 10},
                    "generators": "typed_default",
                    "typed": True,
                    "domain_guard": None,
                    "equivalence": "strict",
                    "counterexample": None,
                    "waived": False,
                }
            ],
            "out_of_scope": [],
            "pending_waivers": [],
        }
        with tempfile.TemporaryDirectory() as tmp:
            path = self._write_verdict(tmp, verdict)
            out = format_pr_comment.format_verdict_file(path, exit_status=0)

        lines = out.strip().splitlines()
        self.assertEqual(len(lines), 2)
        self.assertEqual(lines[0], "<!-- a2dlc-check -->")
        self.assertTrue(lines[1].startswith("**a2dlc check: PASS** — "))

    def test_missing_file_cli_returns_zero_without_traceback(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            missing = Path(tmp) / "does-not-exist.json"
            proc = subprocess.run(
                [sys.executable, str(SCRIPT_PATH), str(missing), "--exit-status", "2"],
                capture_output=True,
                text=True,
                check=False,
            )
        self.assertEqual(proc.returncode, 0)
        self.assertEqual(proc.stderr, "")
        self.assertTrue(proc.stdout.startswith("<!-- a2dlc-check -->\n"))
        self.assertIn("UNAVAILABLE", proc.stdout)
        self.assertIn("exit status `2`", proc.stdout)

    def test_invalid_json_cli_returns_zero_without_traceback(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = self._write_verdict(tmp, "{not valid json")
            proc = subprocess.run(
                [sys.executable, str(SCRIPT_PATH), str(path), "--exit-status", "1"],
                capture_output=True,
                text=True,
                check=False,
            )
        self.assertEqual(proc.returncode, 0)
        self.assertEqual(proc.stderr, "")
        self.assertTrue(proc.stdout.startswith("<!-- a2dlc-check -->\n"))
        self.assertIn("invalid JSON", proc.stdout)


if __name__ == "__main__":
    unittest.main()
