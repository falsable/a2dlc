#!/usr/bin/env python3
"""Format `.a2dlc/verdict.json` as an idempotent GitHub PR comment."""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path
from typing import Any

MARKER = "<!-- a2dlc-check -->"


def _fence_for(text: str) -> str:
    """Return a backtick fence longer than any backtick run in `text`."""
    runs = re.findall(r"`+", text)
    width = max((len(r) for r in runs), default=0) + 1
    return "`" * max(3, width)


def _code_block(text: str, lang: str = "") -> str:
    """Wrap `text` in a collision-safe fenced Markdown code block."""
    fence = _fence_for(text)
    body = text.rstrip("\n")
    return f"{fence}{lang}\n{body}\n{fence}"


def _format_counterexample(ce: dict[str, Any]) -> str:
    """Render `args`, `old`, and `new` fields of a counterexample."""
    lines = [
        f"args: {ce.get('args', '')}",
        f"old:  {ce.get('old', '')}",
        f"new:  {ce.get('new', '')}",
    ]
    return _code_block("\n".join(lines), "text")


def _format_error_comment(
    path: str, reason: str, exit_status: int | None
) -> str:
    """Format a diagnostic comment when verdict.json cannot be read/parsed."""
    status_part = (
        f" (exit status `{exit_status}`)" if exit_status is not None else ""
    )
    lines = [
        MARKER,
        f"**a2dlc check: UNAVAILABLE**{status_part}",
        "",
        f"Could not read `{path}`: {reason}",
    ]
    return "\n".join(lines) + "\n"


def _format_pass_summary(
    data: dict[str, Any], exit_status: int | None
) -> str:
    """Format a clean single-line summary for a PASS verdict."""
    targets = data.get("targets") if isinstance(data.get("targets"), list) else []
    tests = data.get("tests") if isinstance(data.get("tests"), list) else []
    notes = sum(
        1 for t in targets if isinstance(t, dict) and t.get("note")
    )
    details = [
        f"{len(targets)} target(s)",
        f"{len(tests)} test(s) checked",
        "no pending waivers",
    ]
    if notes:
        details.append(f"{notes} note(s)")
    if exit_status is not None:
        details.append(f"exit status {exit_status}")
    summary = ", ".join(details)
    return f"{MARKER}\n**a2dlc check: PASS** — {summary}.\n"


def _collect_waiver_targets(
    non_pass_targets: list[dict[str, Any]],
    non_pass_tests: list[dict[str, Any]],
    checks_with_issues: list[dict[str, Any]],
    pending_waivers: list[str],
    all_tests: list[dict[str, Any]],
) -> list[tuple[str, str]]:
    """Collect unique `(target, suggested_decision)` pairs for the waiver recipe."""
    seen: set[str] = set()
    items: list[tuple[str, str]] = []
    test_decisions: dict[str, str] = {
        str(t.get("target", "")): (
            "quarantine_flaky" if t.get("flaky") else "characterization_test"
        )
        for t in all_tests
        if isinstance(t, dict) and t.get("target")
    }

    def add(target: str, decision: str) -> None:
        if target and target not in seen:
            seen.add(target)
            items.append((target, decision))

    for t in non_pass_targets:
        if t.get("note"):
            continue
        add(str(t.get("target", "")), "enforce_new_behavior")

    for t in non_pass_tests:
        target_id = str(t.get("target", ""))
        add(target_id, test_decisions.get(target_id, "characterization_test"))

    for c in checks_with_issues:
        findings = c.get("findings")
        if isinstance(findings, list):
            for f in findings:
                if isinstance(f, dict):
                    add(str(f.get("target", "")), "accept_finding")

    for target in pending_waivers:
        add(str(target), test_decisions.get(str(target), "enforce_new_behavior"))

    return items


def _format_non_pass(
    data: dict[str, Any], exit_status: int | None
) -> str:
    """Format FAIL, INCONCLUSIVE, or pending-waiver verdicts in Markdown."""
    verdict = str(data.get("verdict") or "UNKNOWN")
    targets = data.get("targets") if isinstance(data.get("targets"), list) else []
    tests = data.get("tests") if isinstance(data.get("tests"), list) else []
    pending_raw = data.get("pending_waivers")
    pending_waivers = (
        [str(x) for x in pending_raw]
        if isinstance(pending_raw, list)
        else []
    )
    engine_errors = (
        data.get("engine_errors")
        if isinstance(data.get("engine_errors"), list)
        else []
    )
    checks = data.get("checks") if isinstance(data.get("checks"), list) else []
    diff_budget = (
        data.get("diff_budget")
        if isinstance(data.get("diff_budget"), dict)
        else {}
    )
    cut_targets = (
        diff_budget.get("cut")
        if isinstance(diff_budget.get("cut"), list)
        else []
    )
    coverage = (
        data.get("coverage") if isinstance(data.get("coverage"), dict) else {}
    )

    non_pass_targets = [
        t for t in targets if isinstance(t, dict) and t.get("verdict") != "PASS"
    ]
    non_pass_tests = [
        t for t in tests if isinstance(t, dict) and t.get("verdict") != "PASS"
    ]
    checks_with_issues = [
        c
        for c in checks
        if isinstance(c, dict)
        and (
            c.get("status") in ("error", "timeout")
            or bool(c.get("findings"))
            or (c.get("status") == "ran" and c.get("pass") is False)
        )
    ]

    heading_suffix = " (pending waivers)" if verdict == "PASS" and pending_waivers else ""
    lines: list[str] = [
        MARKER,
        f"## a2dlc check: {verdict}{heading_suffix}",
        "",
    ]

    meta_parts = [f"Verdict: **{verdict}**"]
    if exit_status is not None:
        meta_parts.append(f"exit status: `{exit_status}`")
    base_ref = data.get("base_ref")
    if isinstance(base_ref, str) and base_ref:
        meta_parts.append(f"base: `{base_ref[:12]}`")
    version = data.get("a2dlc_version")
    if isinstance(version, str) and version:
        meta_parts.append(f"a2dlc: `{version}`")
    lines.append(" · ".join(meta_parts))

    if non_pass_targets:
        lines.extend(["", "### Non-PASS Targets", ""])
        for t in non_pass_targets:
            target_id = str(t.get("target", "<unknown>"))
            t_verdict = str(t.get("verdict", "UNKNOWN"))
            badges: list[str] = []
            if t.get("waived"):
                badges.append("waived")
            if t.get("note"):
                badges.append(f"note: `{t['note']}`")
            badge_str = f" ({', '.join(badges)})" if badges else ""
            lines.append(f"- `{target_id}` — **{t_verdict}**{badge_str}")

            reason = t.get("reason")
            ce = t.get("counterexample")
            if isinstance(reason, str) and reason:
                lines.append(f"  - Reason: {reason}")
            elif isinstance(ce, dict):
                lines.append(
                    "  - Reason: behavior divergence (counterexample found)"
                )
            else:
                lines.append("  - Reason: not specified")

            if isinstance(ce, dict):
                lines.append("  - Counterexample:")
                lines.append(_format_counterexample(ce))

    if non_pass_tests:
        lines.extend(["", "### Non-PASS Tests", ""])
        for t in non_pass_tests:
            target_id = str(t.get("target", "<unknown>"))
            gate = str(t.get("gate", "unknown"))
            t_verdict = str(t.get("verdict", "UNKNOWN"))
            base = str(t.get("base", "unknown"))
            candidate = str(t.get("candidate", "unknown"))
            waived_str = " (waived)" if t.get("waived") else ""
            lines.append(
                f"- `{target_id}` (gate: `{gate}`) — **{t_verdict}**{waived_str}"
            )
            lines.append(
                f"  - `base`: `{base}`, `candidate`: `{candidate}`"
            )
            reason = t.get("reason")
            if isinstance(reason, str) and reason:
                lines.append(f"  - Reason: {reason}")
            msg = t.get("message")
            if isinstance(msg, str) and msg:
                lines.append("  - Message:")
                lines.append(_code_block(msg, "text"))

    if engine_errors:
        lines.extend(["", "### Engine Errors", ""])
        for err in engine_errors:
            if not isinstance(err, dict):
                continue
            lang = str(err.get("language", "unknown"))
            files = err.get("files") if isinstance(err.get("files"), list) else []
            files_str = ", ".join(f"`{f}`" for f in files) or "<none>"
            msg = str(err.get("error", "unknown error"))
            lines.append(f"- `{lang}` ({files_str}): {msg}")

    if cut_targets:
        lines.extend(["", "### Diff Budget Cut", ""])
        for item in cut_targets:
            if not isinstance(item, dict):
                continue
            lines.append(
                f"- `{item.get('target', '<unknown>')}`: {item.get('reason', '')}"
            )

    if checks_with_issues:
        lines.extend(["", "### Checks", ""])
        for c in checks_with_issues:
            cid = str(c.get("id", "<unknown>"))
            sev = str(c.get("severity", "unknown"))
            status = str(c.get("status", "unknown"))
            reason = c.get("reason")
            suffix = f" — {reason}" if isinstance(reason, str) and reason else ""
            lines.append(f"- `{cid}` ({sev}, `{status}`){suffix}")
            findings = c.get("findings")
            if isinstance(findings, list):
                for f in findings:
                    if not isinstance(f, dict):
                        continue
                    waived_note = " (waived)" if f.get("waived") else ""
                    lines.append(
                        f"  - `{f.get('target', '<unknown>')}`: {f.get('message', '')}{waived_note}"
                    )

    cov_files = coverage.get("files") if isinstance(coverage.get("files"), list) else []
    uncovered_entries = [
        f
        for f in cov_files
        if isinstance(f, dict) and isinstance(f.get("uncovered"), list) and f["uncovered"]
    ]
    if uncovered_entries or coverage.get("status") == "unavailable":
        lines.extend(["", "### Coverage", ""])
        if coverage.get("status") == "unavailable":
            reason = coverage.get("reason") or "coverage report unavailable"
            lines.append(f"- Status: `unavailable` — {reason}")
        for f in uncovered_entries:
            nums = ", ".join(str(n) for n in f["uncovered"])
            lines.append(f"- `{f.get('file', '<unknown>')}`: uncovered lines `{nums}`")

    if pending_waivers:
        lines.extend(["", "### Pending Waivers", ""])
        for target_id in pending_waivers:
            lines.append(f"- `{target_id}` (awaiting human signature)")

    waiver_targets = _collect_waiver_targets(
        non_pass_targets, non_pass_tests, checks_with_issues, pending_waivers, tests
    )
    if not waiver_targets:
        waiver_targets = [("<file>::<symbol>", "enforce_new_behavior")]

    waivers_doc = {
        "schema_version": 1,
        "waivers": [
            {
                "target": target_id,
                "decision": decision,
                "reason": "<explain why this change is intentional>",
            }
            for target_id, decision in waiver_targets
        ],
    }
    approve_cmds = [
        f'a2dlc approve "{target_id}" --key ~/.ssh/id_ed25519'
        for target_id, _ in waiver_targets
    ]
    approve_cmds.append("# or sign all pending waivers at once:")
    approve_cmds.append("a2dlc approve --pending --key ~/.ssh/id_ed25519")

    lines.extend(
        [
            "",
            "### How to waive / approve",
            "",
            "If the change is intentional, declare the waiver in `.a2dlc/waivers.json` (if not already present):",
            "",
            _code_block(json.dumps(waivers_doc, indent=2), "json"),
            "",
            "Then have a human maintainer sign the waiver (agents must not hold signing keys):",
            "",
            _code_block("\n".join(approve_cmds), "sh"),
        ]
    )

    return "\n".join(lines) + "\n"


def format_verdict_file(
    verdict_path: str | Path, exit_status: int | None = None
) -> str:
    """Read `verdict_path` and return formatted Markdown PR comment."""
    path_str = str(verdict_path)
    try:
        raw = Path(verdict_path).read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError) as exc:
        return _format_error_comment(path_str, str(exc), exit_status)

    try:
        data = json.loads(raw)
    except json.JSONDecodeError as exc:
        return _format_error_comment(
            path_str, f"invalid JSON ({exc})", exit_status
        )

    if not isinstance(data, dict):
        return _format_error_comment(
            path_str,
            f"expected JSON object, got {type(data).__name__}",
            exit_status,
        )

    verdict = data.get("verdict")
    pending = data.get("pending_waivers")
    has_pending = isinstance(pending, list) and len(pending) > 0
    if verdict == "PASS" and not has_pending:
        return _format_pass_summary(data, exit_status)

    return _format_non_pass(data, exit_status)


def _parse_exit_status(value: str | None) -> int | None:
    if value is None or value == "":
        return None
    try:
        return int(value)
    except ValueError:
        return None


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Format .a2dlc/verdict.json into a GitHub PR comment."
    )
    parser.add_argument("verdict_path", help="Path to .a2dlc/verdict.json")
    parser.add_argument(
        "--exit-status",
        default=None,
        help="Optional exit status returned by `a2dlc check`",
    )
    args = parser.parse_args(argv)
    output = format_verdict_file(
        args.verdict_path, _parse_exit_status(args.exit_status)
    )
    sys.stdout.write(output)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
