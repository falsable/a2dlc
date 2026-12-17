# RFC 0017: Statistical evaluation oracle for AI code and closed-loop Entropos routing

- **Status:** Draft
- **Author:** Aldemar Hernández, falsable
- **Amends:** RFC-0001 §5 (Checks, Stage 1, Stage 4) and `docs/CLAIMS.md` (§Entropos); adds `contracts/eval-response.schema.json`
- **Changes `schema_version`:** no

## Problem

1. **Deterministic oracles do not cover stochastic AI pipelines.**
   Symbolic execution (`CrossHair`), property testing (`fast-check`), and exact `old(x) == new(x)` assertions cannot grade non-deterministic LLM/RAG components (retrieval ranking, citation faithfulness, prompt/routing changes, latency/cost bounds). As a result, repositories like `agencia-ia` (e.g., its retrieval harness `agencia-ia-e0o`) run statistical evaluations outside `a2dlc`, leaving stochastic changes `out_of_scope` or unjudged at the gate.
2. **Entropos routing loop remains open (`docs/CLAIMS.md:54-56`).**
   `docs/CLAIMS.md` documents two blockers before `Entropos` can count toward Gate `P3`:
   - (a) The A2-DLC adapter does not yet require the `x-entropos-routed-model` response header to enforce the `α ≢ β` family rule on the **resolved** model rather than the declared label.
   - (b) A2-DLC does not yet post the role's `PASS` / `FAIL` verdict back to Entropos `/api/feedback` so Thompson routing closes on verified execution signal.

## Proposal

### Part A — Statistical Evaluation Oracle (`contracts/eval-response.schema.json`)

1. **Contract and non-regression semantics.**
   Introduce `contracts/eval-response.schema.json` for statistical evaluation runners invoked over frozen datasets (`/base:ro` vs. `/cand:ro`, fixed `seed`, zero network in offline/replay mode or declared fixture harness):
   - Every run is pinned to `dataset_sha256` from the **base commit**. If the candidate diff modifies the evaluation dataset in the same change without a signed waiver, the gate returns `INCONCLUSIVE` (preventing an agent from weakening its own eval benchmark).
   - Rate metrics (`recall@k`, `citation_precision`, pass rate) report `ci95` computed via **Wilson 95% confidence interval**; continuous metrics (`p95_latency_ms`, `cost_usd_mean`) report fixed-seed bootstrap 95% CI.
   - A metric is `FAIL` if `candidate` violates `min_floor` or regresses beyond `max_regression` vs. `base`. If `cases_n` is below the configured minimum sample floor, the metric and overall verdict are `INCONCLUSIVE`.
   - Schema invariant: `verdict: "PASS"` is invalid whenever any entry in `metrics[]` is not `"PASS"`.
2. **Hermetic isolation.**
   Like `config.checks`, an eval check can only lower a verdict (`PASS` -> `FAIL` / `INCONCLUSIVE`), never override a failing deterministic gate.

### Part B — Closed-Loop Entropos Routing (`docs/CLAIMS.md` §Entropos)

1. **Enforce `α ≢ β` on `x-entropos-routed-model`.**
   When `A2DLC_LLM=entropos` (or via `egress-proxy` route), the role adapter (`internal/run`) and proxy must require the `x-entropos-routed-model` response header (or fail closed as `tooling` / `invalid_response` if absent when `entropos` is selected). Resolve `resolved_family` from the header and enforce `checkFamilies` (`internal/run/machine.go`) on `resolved_family` for dual Specifiers (`α`, `β`) and orthogonal `N=2` Builders (`builder_primary`, `builder_orthogonal`). Record `resolved_model` and `resolved_family` in `ledger.json`.
2. **Post `PASS` / `FAIL` feedback to `/api/feedback`.**
   After Stage 4 judges a role's output (or Stage 1/1.5 accepts/rejects spec output), `a2dlc run` posts `{run_id, slice_id, role, resolved_model, outcome: "PASS" | "FAIL"}` to Entropos `/api/feedback` when configured, logging the delivery status (or non-blocking warning if unreachable) in `ledger.json`. `INCONCLUSIVE` tooling errors are never reported as `FAIL` model quality feedback.

## Compatibility

Strictly additive. `eval-response.schema.json` does not alter existing `check-response.schema.json` or `verdict.schema.json`, and `schema_version` remains `1`. Non-Entropos LLM backends (`claude`, `gemini`, `acp`, `openrouter`) are unaffected when `A2DLC_LLM != entropos`.

## Alternatives

- **Reuse `check-response.schema.json` directly for evals.** Rejected because `check-response.schema.json` only carries file/line findings (`<file>::L<line>`) and lacks `dataset_sha256`, `seed`, `cases_n`, `ci95`, and `base` vs. `candidate` regression fields needed for statistical non-regression auditing.
- **Trust the model label declared in `roles.json` for Entropos.** Rejected per `docs/CLAIMS.md:54-56` because Entropos dynamically routes across families; only the `x-entropos-routed-model` header proves family separation between `α` and `β`.

## Verification

- Contract tests: `eval-response__pass.json` and `eval-response__fail-regression.json` pass `contracts/tests/validate.py`; `eval-response__pass-with-failing-metric.json` and `eval-response__unpinned-dataset.json` fail validation.
- Unit / integration tests (when implemented):
  - `TestEvalDatasetModifiedInSameDiffIsInconclusive`: changing the pinned dataset file in candidate forces `INCONCLUSIVE` instead of `PASS`.
  - `TestEntroposEnforcesResolvedFamilyDiversity`: mocked Entropos returning identical resolved model families for `specifier_alpha` and `specifier_beta` fails `checkFamilies` even when declared labels differ.
  - `TestEntroposFeedbackPostsPassFailAndSkipsInconclusiveTooling`: verifies `/api/feedback` receives `PASS`/`FAIL` and ignores `INCONCLUSIVE` tooling failures, recorded in `ledger.json`.
