"""Zero-cost test of the acp backend of roles/adapter.py (A2DLC_LLM=acp): the command it gives acpx, how it reads the ACP
messages acpx relays, and the stop at A2DLC_BUDGET_USD. roles/tests/fake_acpx.py stands in for acpx through A2DLC_LLM_CMD.
No network, no model.

  python -I -X utf8 roles/tests/test_acp.py          (standard library only)
  docker run --rm --network none -v "<worktree>:/src" -w /src --entrypoint python3 a2dlc-roles:0.14 \
      -I -X utf8 roles/tests/test_acp.py              (what the image runs)
"""
from __future__ import annotations

import json
import os
import shlex
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
ADAPTER = HERE.parent / "adapter.py"
REQUEST = HERE.parents[1] / "contracts" / "examples" / "valid" / "role-request__saboteur.json"


def run_adapter(scenario: str, extra_env: dict[str, str] | None = None) -> tuple[int, float, dict, Path]:
    tmp = Path(tempfile.mkdtemp())
    for d in ("in", "out", "work"):
        (tmp / d).mkdir()
    req = json.loads(REQUEST.read_text(encoding="utf-8"))
    req["role"], req["stage"], req["workdir"], req["payload"] = "builder_primary", "3", "/work", {}
    (tmp / "in" / "request.json").write_text(json.dumps(req), encoding="utf-8")
    env = {**os.environ, "A2DLC_REQUEST": str(tmp / "in" / "request.json"), "A2DLC_RESPONSE": str(tmp / "out" / "response.json"),
           "A2DLC_ROLE": "builder_primary", "A2DLC_STAGE": "3", "A2DLC_LLM": "acp", "A2DLC_WORKDIR": str(tmp / "work"),
           "A2DLC_PROMPTS_DIR": str(HERE.parent / "prompts"), "A2DLC_ACP_AGENT": "gemini --experimental-acp",
           "A2DLC_LLM_CMD": f"{Path(sys.executable).as_posix()} {(HERE / 'fake_acpx.py').as_posix()}",
           "A2DLC_MODEL": "fake-model", "FAKE_ACPX": scenario, "HOME": str(tmp / "home"), "FAKE_ACPX_ARGV": str(tmp / "argv.json"), **(extra_env or {})}
    started = time.monotonic()
    done = subprocess.run([sys.executable, str(ADAPTER)], env=env, capture_output=True, text=True, timeout=60)
    took = time.monotonic() - started
    return done.returncode, took, json.loads((tmp / "out" / "response.json").read_text(encoding="utf-8")), tmp


class Acp(unittest.TestCase):
    def test_a_builder_turn_is_answered_with_the_cost_the_agent_reported(self):
        code, _, response, tmp = run_adapter("ok")
        self.assertEqual(code, 0, response)
        self.assertEqual(response["status"], "ok")
        self.assertEqual(response["payload"], {"summary": "wrote done.txt", "files_changed": ["done.txt"]})
        self.assertEqual(response["cost"], {"usd": 0.0123})
        self.assertNotIn("model", response)  # acpx does not prove which model answered
        self.assertEqual((tmp / "work" / "done.txt").read_text(encoding="utf-8"), "done\n")
        methods = [json.loads(x).get("method") for x in (tmp / "out" / "stream.jsonl").read_text(encoding="utf-8").splitlines()]
        self.assertEqual(methods[0], "session/prompt")  # the stream is acpx's stdout, untouched

    def test_the_command_is_explicit_about_permissions_and_reads_the_prompt_from_stdin(self):
        _, _, _, tmp = run_adapter("ok")
        argv = json.loads((tmp / "argv.json").read_text(encoding="utf-8"))
        self.assertEqual(argv, ["--format", "json", "--json-strict", "--approve-all", "--non-interactive-permissions", "fail",
                                "--model", "fake-model", "--agent", "gemini --experimental-acp", "exec", "--file", "-"])

    def test_an_agent_that_cannot_be_held_to_the_tool_list_never_runs(self):
        code, _, response, tmp = run_adapter("ok", {"A2DLC_TOOLS": "Read", "A2DLC_ACP_AGENT": "codex-acp"})
        self.assertEqual((code, response["status"]), (1, "error"))
        self.assertIn("cannot be held to the role's tool list", response["reason"])
        self.assertFalse((tmp / "argv.json").exists())

    def test_no_usd_in_the_stream_means_no_cost(self):
        code, _, response, _ = run_adapter("no_cost")
        self.assertEqual(code, 0)
        self.assertIsNone(response["cost"])

    def test_a_turn_that_does_not_end_normally_is_an_error(self):
        code, _, response, _ = run_adapter("refusal")
        self.assertEqual(code, 1)
        self.assertEqual(response["reason"], "the agent ended with refusal")

    def test_an_agent_error_keeps_the_stream_and_says_so(self):
        code, _, response, _ = run_adapter("error")
        self.assertEqual(code, 1)
        self.assertIn("acpx exited with 1 without a result event", response["reason"])
        self.assertIn("the agent crashed", response["reason"])

    def test_the_call_stops_once_the_reported_cost_reaches_the_budget(self):
        code, took, response, _ = run_adapter("budget", {"A2DLC_BUDGET_USD": "0.5", "A2DLC_TIMEOUT_S": "60"})
        self.assertEqual(code, 1)
        self.assertLess(took, 20)  # stopped at the second report, not at the 60 s cap
        # the watcher reads every 0.25 s and the fake reports every 0.2 s, so it may already see the third report
        self.assertRegex(response["reason"], r"reached the budget of USD 0\.5 \(USD 0\.[69] reported\) and was stopped")
        self.assertIn(response["cost"]["usd"], (0.6, 0.9))

    def test_a_turn_cut_at_the_cap_reports_the_steps_the_agent_stored(self):
        code, took, response, _ = run_adapter("store_cut", {"A2DLC_TIMEOUT_S": "4"})
        self.assertEqual(code, 1)
        self.assertLess(took, 30)
        self.assertEqual(response["error_kind"], "cli_cut")
        self.assertAlmostEqual(response["cost"]["usd"], 0.03)  # the hour-old USD 5 step is not this call's

    def test_the_budget_stops_a_turn_through_the_agents_store(self):
        code, took, response, _ = run_adapter("store_budget", {"A2DLC_BUDGET_USD": "0.05", "A2DLC_TIMEOUT_S": "60"})
        self.assertEqual(code, 1)
        self.assertLess(took, 30)
        self.assertIn("reached the budget of USD 0.05", response["reason"])
        self.assertGreaterEqual(response["cost"]["usd"], 0.05)

    def test_acp_without_an_agent_is_refused(self):
        code, _, response, _ = run_adapter("ok", {"A2DLC_ACP_AGENT": ""})
        self.assertEqual(code, 1)
        self.assertIn("A2DLC_LLM=acp needs A2DLC_ACP_AGENT", response["reason"])

    def test_acp_agent_gets_the_proxy_route_when_the_proxy_holds_the_key(self):
        url = "http://proxy:8080/r/openrouter/api/v1/chat/completions"
        code, _, _, tmp = run_adapter("ok", {"A2DLC_EGRESS_CREDENTIAL_PROXY": "1", "A2DLC_OPENROUTER_URL": url})
        self.assertEqual(code, 0)
        base, key = json.loads((tmp / "argv.json.provider").read_text(encoding="utf-8"))
        self.assertEqual(base, "http://proxy:8080/r/openrouter/api/v1")
        self.assertTrue(key)  # a placeholder: the agent refuses to call without one
        _, _, _, tmp = run_adapter("ok")
        self.assertEqual(json.loads((tmp / "argv.json.provider").read_text(encoding="utf-8"))[0], None)

    def test_gemini_gets_the_auth_type_of_a_key_when_the_proxy_holds_it(self):
        probe = ("import json, os; path = os.path.join(os.environ.get('GEMINI_CLI_HOME') or os.environ['HOME'], '.gemini', 'settings.json'); "
                 "json.dump([os.path.exists(path) and open(path).read(), os.environ.get('GEMINI_API_KEY')], open(os.environ['PROBE'], 'w'))")

        def gemini_gets(settings: str | None = None, **env: str) -> list:
            with tempfile.TemporaryDirectory() as d:
                if settings is not None:
                    Path(d, ".gemini").mkdir()
                    Path(d, ".gemini", "settings.json").write_text(settings, encoding="utf-8")
                run_adapter("ok", {"A2DLC_LLM": "gemini", "A2DLC_LLM_CMD": shlex.join([Path(sys.executable).as_posix(), "-c", probe]),
                                   "PROBE": str(Path(d, "probe.json")), "HOME": d, **env})
                return json.loads(Path(d, "probe.json").read_text(encoding="utf-8"))

        proxied = {"A2DLC_EGRESS_CREDENTIAL_PROXY": "1", "GOOGLE_GEMINI_BASE_URL": "http://proxy:8080/r/gemini"}
        with tempfile.TemporaryDirectory() as session:
            for env in (proxied, {**proxied, "A2DLC_SESSION": session}):
                settings, key = gemini_gets(**env)
                self.assertEqual(json.loads(settings), {"security": {"auth": {"selectedType": "gemini-api-key"}}})
                self.assertTrue(key)  # a placeholder: gemini-cli refuses to start without one
        self.assertEqual(gemini_gets(GOOGLE_GEMINI_BASE_URL="http://gateway:3000"), [False, None])  # no proxy
        self.assertEqual(gemini_gets(A2DLC_EGRESS_CREDENTIAL_PROXY="1"), [False, None])  # another provider's key
        kept, _ = gemini_gets('{"ui": {"theme": "x"}}', **proxied)
        self.assertEqual(json.loads(kept), {"ui": {"theme": "x"}, "security": {"auth": {"selectedType": "gemini-api-key"}}})
        for own in ('{"security": {"auth": {"selectedType": "vertex-ai"}}}', '{} // a comment'):
            self.assertEqual(gemini_gets(own, **proxied)[0], own)

    def test_acp_uses_persistent_session_when_session_dir_present(self):
        with tempfile.TemporaryDirectory() as sdir:
            stale = Path(sdir) / "acp" / "home" / ".acpx" / "queues" / "dead.lock"
            stale.parent.mkdir(parents=True)
            stale.write_text("{}", encoding="utf-8")
            code, _, _, tmp = run_adapter("ok", {"A2DLC_SESSION": sdir})
            self.assertEqual(code, 0)
            argv = json.loads((tmp / "argv.json").read_text(encoding="utf-8"))
            self.assertIn("prompt", argv)
            self.assertIn("--session", argv)
            self.assertNotIn("exec", argv)
            self.assertTrue(list((Path(sdir) / "acp").glob("*.state")))
            # acpx refuses `prompt --session` for a session that was never created
            ensure = json.loads((tmp / "argv.json.ensure").read_text(encoding="utf-8"))
            self.assertEqual(ensure[-4:-1], ["sessions", "ensure", "--name"])
            self.assertEqual(ensure[-1], argv[argv.index("--session") + 1])
            self.assertIn("--agent", ensure)
            # the agent's HOME is under the session folder, so its records outlive the container
            self.assertEqual(Path((tmp / "argv.json.home").read_text(encoding="utf-8")), Path(sdir) / "acp" / "home")
            self.assertFalse(stale.exists())  # a lock left by the round before would stop acpx


if __name__ == "__main__":
    unittest.main()
