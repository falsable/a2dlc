# RFC 0015: Adaptive autonomy contraction from execution evidence

- **Status:** Draft
- **Author:** Aldemar Hernández, falsable
- **Amends:** RFC-0001 §5 Stage 2 (Router), RFC-0007 Part B (Pre-authorizations), `a2dlc_intent_from_signal`; adds `contracts/autonomy-policy.schema.json`
- **Changes `schema_version`:** no

## Problem

In A2-DLC today, scrutiny and delegation levels are **static** until a human edits configuration files:

- `.a2dlc/config.json` fixes `critical_code`, `protected_paths`, and `rung` statically.
- Stage 2 (`internal/run/machine.go`, `contracts/route.schema.json`) chooses `N=1` vs. `N=2` solely from the declared `intent.criticality`, `criticality_tags`, `critical_paths`, and `S*` complexity metrics.
- `.a2dlc/authorizations.json` (`internal/app/authorizations.go`, RFC-0007 Part B) keeps pre-authorized changes active until their `expires_at` timestamp, even if recent slices or production alerts (`a2dlc_intent_from_signal`) exposed regressions in the same module.

By contrast, ASDLC / AI-SDLC systems enforce **progressive autonomy with automatic contraction**: when drift, consecutive failures, or production incidents occur, the controller tightens gates immediately and restores baseline autonomy only after a verified cooldown of clean runs. A2-DLC already records all the raw evidence (`ledger.json`, `.a2dlc/reports/findings.jsonl`, `.a2dlc/run/*/escalations.json`), but nothing folds that execution history back into `authorize` and Stage 2 routing.

## Proposal

1. **Declarative policy contract (`contracts/autonomy-policy.schema.json`).**
   Repositories opt in by committing `.a2dlc/autonomy.json` validated against `contracts/autonomy-policy.schema.json`. The core always reads `.a2dlc/autonomy.json` from the **base commit**, never from the candidate diff, so an agent cannot relax its own contraction thresholds.
2. **Deterministic contraction evaluation (fail-closed).**
   Before Stage 2 routing (`a2dlc run`) and before `authorize` (`internal/app/authorizations.go`), the core evaluates each enabled rule whose `scope_globs` intersect the changed paths or targets against the trailing `default_window_slices` runs in `.a2dlc/run/*/ledger.json` and `.a2dlc/reports/findings.jsonl` (plus any active signal origin):
   - A rule **contracts** when either `trigger.signal_alert` is `true` and an active slice originated from `a2dlc_intent_from_signal` touching `scope_globs`, **or** the last `trigger.max_consecutive_escalations` consecutive slices touching `scope_globs` recorded an escalation matching `trigger.escalation_kinds` (or any escalation when omitted).
   - If the ledger or findings log is unreadable or tampered (`verify-run` fails), evaluation **fails closed** into contracted mode for all matching rules and surfaces a `tooling` finding.
3. **Permitted contraction actions (`contract_actions`).**
   Only tightening actions are allowed:
   - `suspend_authorizations`: `authorize()` refuses any `.a2dlc/authorizations.json` entry whose target matches `scope_globs`, reverting those targets to requiring explicit human `a2dlc approve` signatures (`refused[t] = "autonomy contracted: authorizations suspended"`).
   - `force_n2`: Stage 2 Router sets `track: "N=2"` and appends `"autonomy_contraction:<rule.id>"` to `route.reasons`.
   - `force_mutation`: Stage 5 overrides `config.rung: "gates"` / `"critical_code"` and runs diff-scoped mutation over `scope_globs`.
   - `raise_criticality_one_step`: Stage 2 Router raises `criticality_effective` by one level (capped at `critical`).
4. **Cooldown and non-self-promotion invariant (`promotion_mode`).**
   - Contraction remains active until `cooldown_clean_slices` consecutive slices touching `scope_globs` finish with `PASS`, zero waivers, and zero signal alerts.
   - `restore_only` only restores the repository's configured baseline after cooldown.
   - `propose_outside_tree` may write an advisory proposal outside the repository tree (similar to `a2dlc propose --out`), **never** editing `.a2dlc/config.json`, **never** weakening `critical_code` or `protected_paths`, and **never** signing `.a2dlc/authorizations.json`.

## Compatibility

Strictly additive. Repositories without `.a2dlc/autonomy.json` behave identically to today, and `schema_version` stays `1`. Existing `route.json` and `verdict.json` consumers continue to accept outputs because contraction acts through existing fields (`route.reasons`, `route.track`, `verdict.authorization.refused`).

## Alternatives

- **Modify `.a2dlc/config.json` automatically during `a2dlc run`.** Rejected because `config.json` is versioned in Git; letting an autonomous run rewrite its own gate config violates the trust boundary (`AGENTS.md`, `SECURITY.md`).
- **Store contraction state only in an external SaaS control plane.** Rejected because `a2dlc` must evaluate deterministically offline inside local repos and `--network none` CI runners from versioned policy + local hash-chained ledgers.

## Verification

- Contract tests: `autonomy-policy__default.json` and `autonomy-policy__strict-billing.json` pass `contracts/tests/validate.py`; `autonomy-policy__zero-cooldown.json` and `autonomy-policy__unknown-action.json` fail validation.
- Unit tests (when implemented in Go):
  - `TestAutonomyContractionSuspendsAuthorizationsAfterEscalations`: `k` consecutive escalations matching `scope_globs` cause `authorize()` to refuse an otherwise valid pre-authorization.
  - `TestAutonomyContractionForcesN2OnSignalIntent`: `a2dlc_intent_from_signal` triggers `force_n2` in Stage 2 `route.json` with reason `"autonomy_contraction:<id>"`.
  - `TestAutonomyRestoresOnlyAfterCleanCooldown`: a slice with a waiver does not decrement the cooldown counter; `cooldown_clean_slices` clean `PASS` runs restore baseline routing.
  - `TestCandidateCannotDisableAutonomyPolicy`: weakening `.a2dlc/autonomy.json` in the candidate tree is ignored because the base commit's policy governs the run.
