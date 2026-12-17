# RFC 0014: Close the modified-tests NOP bypass and wire the Go engine in install

- **Status:** Draft
- **Author:** Aldemar Hernández, falsable
- **Amends:** RFC-0001 §4.4, §5 Stage 4 (the NOP/Oracle gate) and `a2dlc install`
- **Changes `schema_version`:** no

## Problem

Inspecting `internal/app/gates.go`, `internal/app/testlisting.go`, `internal/app/install.go`, `engines/ts/stub.ts`, and `docs/COVERAGE_AND_BENCHMARKS.md` shows four concrete gaps between what the NOP/Oracle gate intends and what executes today, plus one installation gap for Go:

1. **Modified existing tests under `tests/**` are silently dropped before `modified_tests` is collected (`internal/app/gates.go:902-952`).**
   `judgeNOP` (`internal/app/gates.go:553-554`) already marks a modified existing test that passes on the stubbed base as `INCONCLUSIVE`, and `engines/py/engine.py:1028` and `engines/go/stub.go:43-49` already emit `modified_tests`. However, `stubs()` calls `ask(engines, oldTests, true)` (`internal/app/gates.go:952`), and `ask` partitions `changed` using `verdict.Assign(engines, changed)` (`internal/verdict/verdict.go:163`). `verdict.Assign` matches files against each engine's `e.Paths` (`src/**/*.py`, `src/**/*.ts`, written by `internal/app/install.go:87-105`), which exclude test directories. Modified test files under `tests/**` therefore match no engine and are never passed to `stub`, leaving `in.modified` empty (contrast with `listBase` in `internal/app/testlisting.go:46-98`, which sends `inBase` files directly without `e.Paths` filtering).
2. **`changedBodies()` hardcodes Python dotted-module matching (`internal/app/testlisting.go:143-197`).**
   `moduleOf()` strips `.py` and replaces `/` with `.`, and `changedBodies()` checks `c.Classname == m` or `strings.HasPrefix(c.Classname, m+".")`. Go (`engines/go/stub.go:46` emits `<pkg>/<file>_test.go::<TestFunc>`, whereas Go JUnit reports the package import path in `classname`) and TypeScript/Vitest (`file::suite > test` / `file::test`) do not follow Python dotted modules, so `changed[id]` stays false even when an engine populates `modified_tests`.
3. **TypeScript and PHP engines do not emit `modified_tests` (`engines/ts/stub.ts`, `engines/php`).**
   Only Python and Go populate `modified_tests` in `engine-stub-response.schema.json`. In TypeScript and PHP repositories, an agent that deletes an assertion inside an existing test is treated as an untouched old test and ignored by `judgeNOP` (`internal/app/gates.go:533`).
4. **Silent omission when no engine inspects `modified_tests`, and stale documentation.**
   When an existing test file changes in a repo with no engine able to report `modified_tests` for its language, the receipt records no note stating that modified test bodies were uninspected. Separately, `docs/COVERAGE_AND_BENCHMARKS.md:1020` still states that "NOP judges new test ids only", which contradicts `internal/app/gates.go:553-554`.
5. **`a2dlc install` omits Go (`internal/app/install.go:24-28,76-115,158-272`).**
   Although `engines/go` (`a2dlc-engine-go:0.1`) exists, `initialConfig()` only detects TypeScript, Python, and PHP, and `detectRunner()` / `testsStub()` do not detect `go.mod` / `go test`, forcing manual config edits on Go repositories.

## Proposal

1. **Dispatch `oldTests` without source-glob filtering (`internal/app/gates.go`).**
   In `stubs()`, when `modifiedOnly == true`, send `oldTests` to every configured engine (and `tests.stub_engine`, if present) without filtering through `verdict.Assign`'s source-only `e.Paths` (mirroring `listBase` in `internal/app/testlisting.go:46-98`). Each engine filters `req.ChangedFiles` to its own language test files (`isGoTestFile`, `.py`, `.ts`/`.tsx`/`.js`/`.jsx`, `.php`).
2. **Language-agnostic testcase matching in `changedBodies()` (`internal/app/testlisting.go`).**
   Replace the `.py`-only `moduleOf` dependency in `changedBodies()` with per-runner/file matching:
   - When `c.File != ""` matches `file` (e.g., Vitest, pytest with file attributes, PHPUnit), match `file::c.Name` (stripping parametrize `[...]` suffixes) as well as `file::Class.Name` / `file::suite > name`.
   - When `c.File == ""` (e.g., Go `gotestsum` JUnit where `classname` is the Go package import path and `name` is `TestFunc` or `TestFunc/subtest`), match `file::TestFunc` across the changed `*_test.go` files in that package directory (stripping subtest `/...` suffixes from `c.Name`).
3. **Emit `modified_tests` in TypeScript (`engines/ts/stub.ts`) and PHP (`engines/php`).**
   In `engines/ts/stub.ts`, compare normalized AST bodies (ignoring whitespace and comments) of `test(...)` and `it(...)` declarations between `/base` and `/cand` for changed test files and emit `<file>::<name>` (or `<file>::<describe> > <name>`) in `modified_tests`. Apply the equivalent method-body AST diff for PHPUnit `*Test.php` methods in `engines/php`.
4. **No silent omission; legitimate test refactors and waivers.**
   - If an existing test file changed and no engine reported `modified_tests` support for it, record a verdict note (`modified_tests_uninspected`) on the `nop_oracle` gate instead of silently assuming the bodies are unchanged.
   - When `changed[id]` is true and the test still passes on the stubbed base (`INCONCLUSIVE`), a human can review and sign a `characterization_test` waiver for a legitimate test refactor, or Stage 5 mutation testing (where enabled) verifies that the modified test still kills mutants on changed lines.
   - Update `docs/COVERAGE_AND_BENCHMARKS.md:1020` once implemented so it accurately describes `modified_tests` behavior.
5. **Auto-detect Go in `a2dlc install` (`internal/app/install.go`).**
   - Add `engineGoImage = "a2dlc-engine-go:0.1"` alongside `enginePyImage`, `engineTSImage`, and `enginePHPImage`.
   - In `initialConfig()`, when `go.mod` or `*.go` source files exist, configure the `go` engine (`paths: ["**/*.go"]`, excluding `*_test.go` or scoping `internal/**` / `cmd/**` when present).
   - In `detectRunner()` / `testsStub()`, detect `go.mod` + `*_test.go` as `"go test"` and generate a JUnit + coverage stub (`gotestsum --junitfile "$A2DLC_JUNIT" -- -coverprofile=...` over changed packages from `$A2DLC_CHANGED` / `$A2DLC_TESTS`), keeping `baseline_command` scoped to touched packages or full module as appropriate.

## Compatibility

No existing schema fields change and `schema_version` remains `1`. Repositories that already configure `config.engines` and `config.tests` continue to work; the only observable change on existing repos is that modified existing tests under `tests/**` whose bodies change and still pass on the base will now properly produce `INCONCLUSIVE` instead of being silently skipped. `a2dlc install` only writes `.a2dlc/config.json` when missing, so existing configs are untouched.

## Alternatives

- **Require `config.engines[].paths` to include `tests/**`.** Rejected because `config.engines[].paths` defines which source files undergo differential execution (`old(x) ≠ new(x)`); including `tests/**` there would run differential execution on test helpers and break `out_of_scope_paths` / `partition` assumptions.
- **Run Stage 5 mutation on every `a2dlc check` turn.** Rejected as the default for Lite mode because mutation testing is 1–3 minutes per run, whereas AST body diffing in `stub` runs in milliseconds alongside existing stub generation.

## Verification

- `TestStubsDispatchesOldTestsOutsideSourcePaths` (`internal/app/gates_test.go`): modifies a test under `tests/` while `engines[0].Paths` is `["src/**/*.py"]` and verifies `stubs()` passes that test file to `Stub` with `modifiedOnly`.
- `TestChangedBodiesMatchesGoAndTSJUnit` (`internal/app/gates_test.go` / `testlisting_test.go`): verifies JUnit cases from `gotestsum` (`classname: "github.com/.../pkg"`, `name: "TestFoo/sub"`) and Vitest (`file: "tests/a.test.ts"`) match `modified_tests` entries and yield `INCONCLUSIVE` when passing on the stubbed base.
- `TestTSStubEmitsModifiedTests` (`engines/ts/test_*.ts`): removing an assertion inside an existing `it(...)` block emits its identifier in `modified_tests`, and `judgeNOP` refuses to `PASS`.
- `TestInstallDetectsGoEngineAndRunner` (`internal/app/install_test.go`): running `Install` on a temp repo with `go.mod` and `foo_test.go` configures `go` in `.a2dlc/config.json` and returns a `"go test"` `TestsHint`.

## Implementation status (working tree)

Implemented in the working tree: items 1 (`stubs()` in `internal/app/gates.go`), 2 (`changedBodies()` / `baseFileOf()` in `internal/app/testlisting.go`), 3 (TypeScript `modifiedTestsOf` in `engines/ts/stub.ts`), and 5 (Go engine and `go test` detection in `internal/app/install.go`). Remaining for follow-up: PHP `modified_tests` emission and the `modified_tests_uninspected` receipt note on `verdict.schema.json`.
