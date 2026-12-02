"""Tests for structured example probes in engine.py (a2dlc-pe6.9)."""
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import engine  # noqa: E402


class StructuredExampleProbes(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = Path(self.tmp.name)
        self.io, self.base, self.cand, self.work = root / "io", root / "base", root / "cand", root / "work"
        for d in (self.io, self.base, self.cand, self.work):
            d.mkdir(parents=True)
        for name, val in (("IO", self.io), ("WORK", self.work)):
            p = mock.patch.object(engine, name, val)
            p.start()
            self.addCleanup(p.stop)

    def stage_cand(self, files: dict[str, str]) -> None:
        for rel, content in files.items():
            p = self.cand / rel
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(content, encoding="utf-8")
        engine.copy_py(self.cand, self.work / "a2dlc_cand")
        engine.rewrite_imports(self.work / "a2dlc_cand", "a2dlc_cand")

    def test_probe_rejects_faulty_candidate_and_accepts_fixed_candidate(self):
        p = {
            "id": "ESC-1",
            "description": "add keeps base result",
            "input": "x=3, y=5",
            "expected": "8",
            "kind": "example",
            "target": "src/calc.py::add",
        }
        self.stage_cand({"src/calc.py": "def add(x: int, y: int) -> int:\n    return x - y\n"})
        finding = engine.probe(p)
        self.assertIsNotNone(finding)
        self.assertEqual(finding["kind"], "probe")
        self.assertEqual(finding["file"], "src/calc.py")
        self.assertIsNone(finding["line"])
        self.assertIn("ESC-1", finding["message"])

        self.stage_cand({"src/calc.py": "def add(x: int, y: int) -> int:\n    return x + y\n"})
        self.assertIsNone(engine.probe(p))

    def test_probe_supports_positional_tuple_and_empty_inputs_and_returns_prefix(self):
        self.stage_cand({"m.py": "def add(x: int, y: int) -> int:\n    return x + y\n\ndef zero() -> int:\n    return 0\n"})
        for inp, sym, exp in (
            ("3, 5", "add", "8"),
            ("(3, 5)", "add", "8"),
            ("3, 5", "add", "returns 8"),
            ("()", "zero", "0"),
            ("", "zero", "0"),
        ):
            p = {"id": "ESC-2", "description": "d", "input": inp, "expected": exp, "kind": "example", "file": "m.py", "target": f"m.py::{sym}"}
            self.assertIsNone(engine.probe(p), (inp, sym, exp))

    def test_probe_resolves_class_method(self):
        self.stage_cand({
            "pkg/ops.py": (
                "class Calc:\n"
                "    @staticmethod\n"
                "    def mul(a: int, b: int) -> int:\n"
                "        return a * b\n"
            )
        })
        ok = {"id": "ESC-3", "description": "mul", "input": "3, 4", "expected": "12", "kind": "example", "target": "pkg/ops.py::Calc.mul"}
        self.assertIsNone(engine.probe(ok))
        bad = {**ok, "expected": "13"}
        f = engine.probe(bad)
        self.assertIsNotNone(f)
        self.assertEqual((f["kind"], f["file"], f["line"]), ("probe", "pkg/ops.py", None))

    def test_probe_fallback_repr_equality(self):
        self.stage_cand({"m.py": "class Tag:\n    def __repr__(self) -> str:\n        return 'Tag<v1>'\n\ndef make() -> Tag:\n    return Tag()\n"})
        p = {"id": "ESC-4", "description": "repr", "input": "()", "expected": "Tag<v1>", "kind": "example", "target": "m.py::make"}
        self.assertIsNone(engine.probe(p))

    def test_tier0_evaluates_structured_example_probes_alongside_expr_probes(self):
        (self.base / "src").mkdir()
        (self.cand / "src").mkdir()
        (self.base / "src" / "calc.py").write_text("def add(x: int, y: int) -> int:\n    return x + y\n", encoding="utf-8")
        (self.cand / "src" / "calc.py").write_text("def add(x: int, y: int) -> int:\n    return x - y\n", encoding="utf-8")
        req = {
            "base_dir": str(self.base),
            "candidate_dir": str(self.cand),
            "changed_files": ["src/calc.py"],
            "budget": {
                "probes": [
                    {
                        "id": "ESC-1",
                        "description": "regression",
                        "input": "x=3, y=5",
                        "expected": "8",
                        "kind": "example",
                        "file": "src/calc.py",
                        "target": "src/calc.py::add",
                    },
                    {
                        "id": "BP-1",
                        "description": "expr probe",
                        "input": "add(1, 2)",
                        "expected": "3",
                        "kind": "example",
                        "file": "src/calc.py",
                        "expr": "add(1, 2) == 3",
                    },
                ]
            },
        }
        self.assertEqual(engine.tier0(req), 0)
        resp = json.loads((self.io / "response.json").read_text(encoding="utf-8"))
        self.assertFalse(resp["ok"])
        self.assertEqual(len(resp["findings"]), 2)
        self.assertEqual([f["kind"] for f in resp["findings"]], ["probe", "probe"])


if __name__ == "__main__":
    unittest.main()
