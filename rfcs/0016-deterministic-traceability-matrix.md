# RFC 0016: Deterministic intent-to-oracle traceability matrix

- **Status:** Draft
- **Author:** Aldemar Hernández, falsable
- **Amends:** RFC-0001 §5 (Stages 1.5, 4, 6) and `a2dlc journal`; adds `contracts/traceability.schema.json`
- **Changes `schema_version`:** no

## Problem

AI-DLC v2 (`awslabs/aidlc-workflows`) enforces a stage-gate traceability matrix linking requirements to deliverables, whereas A2-DLC currently produces disconnected per-stage artifacts:

- `intent.json` declares `acceptance[]`, `invariants[]`, and `slas[]`.
- `lint.json` checks contract clause coverage against `S*` functions.
- `verdict.json` records executed `targets[]`, `tests[]`, and `checks[]` bound to `tree_hash`.
- `a2dlc journal` renders human-readable HTML from repo files, without a machine-validated schema proving which acceptance criteria were actually verified and which changed symbols belong to no declared requirement.

Without a schema-validated traceability artifact, two silent failure modes remain open during compliance audits (ISO 42001 / EU AI Act cited in `README.md`) and scope-creep checks:
1. **Orphan requirements:** an `acceptance` criterion or `invariant` in `intent.json` has zero backing oracles/tests in the final verdict.
2. **Orphan changed symbols:** a builder modifies functions that fall outside `forbidden_paths` (and inside `allowed_paths`) yet trace to no requirement of the slice.

## Proposal

1. **Contract (`contracts/traceability.schema.json`).**
   `a2dlc run` (and `a2dlc check --intent <file>`) emits `.a2dlc/run/<slice>/traceability.json` (kept outside `tree_hash`, alongside `verdict.json` and `ledger.json`, so generating the matrix does not invalidate the receipt). Every requirement (`ACC-n`, `INV-n`, `SLA-n` indexed deterministically from `intent.json`) is mapped to concrete evidence entries (`engine_target`, `nop_test`, `saboteur_test`, `z3_clause`, `lemma`, `probe`, `check`, `signed_waiver`) with their recorded `verdict`.
2. **Strict schema invariant (no LLM self-attestation).**
   The schema forbids `"status": "verified"` or `"status": "waived"` with an empty `evidence` array (`minItems: 1`). Every status claim must cite at least one machine-produced oracle output or human-signed waiver from the run.
3. **Deterministic derivation links (no LLM grader).**
   The core builds `traceability.json` deterministically from existing artifacts:
   - `intent.json` (`acceptance`, `invariants`, `slas`) → `requirements[]`.
   - `contract.json` (`S*` function clauses, probes, lemmas), `z3.json` (SMT results), `verdict.json` (`targets[]`, `tests[]`, `checks[]`), `waivers.json` + `approvals.json`, and `@a2dlc:slice_id` / requirement tag annotations (`ACC-n`, `INV-n`, `SLA-n`) on candidate tests/symbols → `evidence[]` and `changed_symbols[]`.
   - Any changed symbol from `verdict.targets[]` or engine diff targets with zero linked `requirement_ids` is marked `"orphan": true`.
4. **Advisory vs. Blocking enforcement (`config.traceability.mode`).**
   - Default `advisory`: writes `traceability.json`, exposes summary counts in `a2dlc journal` and `a2dlc_format_report`, and leaves existing `PASS` verdicts unchanged so repos without requirement annotations can adopt incrementally.
   - Opt-in `blocking` (read from the base commit's config): any `requirements_unverified > 0` or `orphan_symbols > 0` prevents `PASS` and emits escalation `traceability_gap` (`resolve_with: ["accept_finding"]` or add tests/split slice).

## Compatibility

Strictly additive. Repositories not using `traceability` continue to pass with `schema_version: 1`. Because `.a2dlc/run/` is already in `gitx.Excluded`, storing `traceability.json` under `.a2dlc/run/<slice>/` never alters `tree_hash` or breaks `check_rfc.py`.

## Alternatives

- **Ask an LLM reviewer role to generate `traceability.json`.** Rejected because letting an LLM assert which tests satisfy which requirements reintroduces the Circular Trap (`README.md`). Traceability must be computed deterministically from artifacts produced by isolated roles and mathematical/test oracles.
- **Embed the full matrix inside `verdict.json`.** Rejected to keep `verdict.json` lean for `pre-push` and `a2dlc check` when no `intent.json` exists.

## Verification

- Contract tests: `traceability__verified.json` and `traceability__with-orphan.json` pass `contracts/tests/validate.py`; `traceability__verified-without-evidence.json` and `traceability__bad-tree-hash.json` fail validation.
- Unit tests (when implemented in Go):
  - `TestTraceabilityRequiresEvidenceForVerifiedStatus`: an acceptance item with no linked passing test/Z3/probe stays `unverified`, never `verified`.
  - `TestTraceabilityFlagsOrphanChangedSymbol`: modifying a symbol unlinked to any `ACC-*`/`INV-*`/`SLA-*` sets `orphan: true` and increments `summary.orphan_symbols`.
  - `TestTraceabilityBlockingModeEscalatesGap`: under `blocking` mode, `requirements_unverified > 0` blocks `PASS` with `traceability_gap`.
