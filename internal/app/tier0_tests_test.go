package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falsable/a2dlc/internal/contract"
	"github.com/falsable/a2dlc/internal/engine"
)

// scriptedTests answers each RunTests with the next run of its script and records what it was asked.
type scriptedTests struct {
	script   []engine.TestRun
	errs     []error
	envs     []map[string]string
	cmds     []string
	started  chan struct{} // closed when the first run starts
	delay    time.Duration // each run takes at least this long
	finished int           // runs that returned
}

func (s *scriptedTests) RunTests(ctx context.Context, _ contract.TestsConfig, command string, env map[string]string, _ string) (engine.TestRun, error) {
	if s.started != nil {
		close(s.started)
		s.started = nil
	}
	defer func() { s.finished++ }()
	i := len(s.cmds)
	s.cmds, s.envs = append(s.cmds, command), append(s.envs, env)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return engine.TestRun{}, ctx.Err()
	}
	if i < len(s.errs) && s.errs[i] != nil {
		return engine.TestRun{}, s.errs[i]
	}
	return s.script[i], nil
}

// junitRun is a run whose JUnit has the given testcases: "file name" passes, "file name:message" fails with it.
func junitRun(exit int, cases ...string) engine.TestRun {
	var x strings.Builder
	x.WriteString("<testsuites><testsuite>")
	for _, c := range cases {
		id, msg, failed := strings.Cut(c, ":")
		file, name, _ := strings.Cut(id, " ")
		if failed {
			fmt.Fprintf(&x, `<testcase classname="%s" name="%s"><failure message="%s"/></testcase>`, file, name, msg)
		} else {
			fmt.Fprintf(&x, `<testcase classname="%s" name="%s"/>`, file, name)
		}
	}
	x.WriteString("</testsuite></testsuites>")
	return engine.TestRun{Exit: exit, JUnit: []byte(x.String())}
}

const testsOnlyConfig = `{"schema_version":1,"engines":[],"tests":{"image":"fake","paths":["test/**"],"command":"run-all"}}`

// testsRepo is a repo with no engine and config.tests only, like a repo that declares only its tests: nothing reviews a changed file but
// the tests.
func testsRepo(t *testing.T, script ...engine.TestRun) (App, *scriptedTests) {
	t.Helper()
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", testsOnlyConfig)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "tests only")
	st := &scriptedTests{script: script}
	a.Tests = st
	return a, st
}

var withTests = Tier0Extra{Tests: true}

// With no engine, the declared tests are the Tier 0 of the changed files: green and readable is a review (the file stays
// listed as one no engine covered), and the command ran once over the whole suite with the changed files in $A2DLC_CHANGED.
func TestTier0RunsTheTestsOfAFileNoEngineCovers(t *testing.T) {
	a, st := testsRepo(t, junitRun(0, "test/a.test.ts first", "test/a.test.ts second"))
	c := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	r, unreviewed, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || !r.OK || !r.Reviewed || len(r.Findings) != 0 {
		t.Fatalf("%v %+v", err, r)
	}
	if strings.Join(unreviewed, ",") != "src/server.ts" {
		t.Errorf("the file no engine covered must stay listed: %v", unreviewed)
	}
	if len(st.cmds) != 1 || st.cmds[0] != "run-all" || st.envs[0]["A2DLC_CHANGED"] != "src/server.ts" || st.envs[0]["A2DLC_TESTS"] != "" {
		t.Errorf("runs %v envs %v", st.cmds, st.envs)
	}
}

// A red testcase is a finding of kind test for the builder, and the next round can be green: one feedback round.
func TestTier0TurnsAFailedTestcaseIntoFeedbackAndLaterAccepts(t *testing.T) {
	a, _ := testsRepo(t,
		junitRun(1, "test/a.test.ts ok one", "test/a.test.ts stats of an unknown slug:expected 500 to be 404"),
		junitRun(0, "test/a.test.ts ok one", "test/a.test.ts stats of an unknown slug"))
	c := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	r, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || r.OK || !r.Reviewed || len(r.Findings) != 1 {
		t.Fatalf("%v %+v", err, r)
	}
	f := r.Findings[0]
	if f.Kind != contract.Tier0Test || f.File != "test/a.test.ts" || f.Line != nil || !strings.Contains(f.Message, "stats of an unknown slug") || !strings.Contains(f.Message, "expected 500 to be 404") {
		t.Errorf("%+v", f)
	}
	if r, _, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests); err != nil || !r.OK || !r.Reviewed || len(r.Findings) != 0 {
		t.Fatalf("round 2: %v %+v", err, r)
	}
}

// A run that cannot be read is a tool error: not a review, and not feedback. It never counts as green.
func TestTier0TestsWithoutReadableJUnitAreAToolError(t *testing.T) {
	cases := map[string]scriptedTests{
		"no JUnit":                {script: []engine.TestRun{{Exit: 0, Log: "vitest ran"}}},
		"red without a testcase":  {script: []engine.TestRun{junitRun(1, "test/a.test.ts fine")}},
		"JUnit without testcases": {script: []engine.TestRun{junitRun(0)}},
		"the run itself failed":   {script: []engine.TestRun{{}}, errs: []error{fmt.Errorf("the tests exceeded timeout_s=300")}},
	}
	for name, st := range cases {
		a, _ := testsRepo(t)
		a.Tests = &st
		c := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
		r, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
		if err == nil || !strings.Contains(err.Error(), "config.tests") {
			t.Errorf("%s: want a tool error, got %v", name, err)
		}
		if r.Reviewed || len(r.Findings) != 0 {
			t.Errorf("%s: a run nobody could read is neither review nor feedback: %+v", name, r)
		}
	}
	// config.tests without a runner in the binary
	a, _ := testsRepo(t)
	a.Tests = nil
	c := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	if _, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests); err == nil || !strings.Contains(err.Error(), "no test runner") {
		t.Errorf("without a runner: %v", err)
	}
}

// The tests run once per Tier 0 over every changed file, the ones an engine covers included (their changed lines no test
// executes are a coverage finding, tier0_coverage_test.go); the engine's findings and the tests' add up.
func TestTier0RunsTheTestsOnceOverEngineCoveredFilesToo(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{"schema_version":1,"engines":[{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}],
 "tests":{"image":"fake","paths":["tests/**"],"command":"run-all"}}`)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "engine and tests")
	st := &scriptedTests{script: []engine.TestRun{junitRun(0, "tests/a.t fine")}}
	a.Tests = st
	c := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\n"})
	r, unreviewed, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || !r.OK || !r.Reviewed || len(unreviewed) != 0 || len(st.cmds) != 1 || st.envs[0]["A2DLC_CHANGED"] != "src/lib/f.ts" {
		t.Fatalf("%v %+v %v ran %v %v", err, r, unreviewed, st.cmds, st.envs)
	}
	st.cmds, st.envs = nil, nil
	// a file the engine does not cover brings the tests in; with an engine finding the round goes back with it alone
	// (RFC-0012): the tests' red would come again on the next round's tree
	st.script = []engine.TestRun{junitRun(1, "tests/a.t broke:boom")}
	c = candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\nBROKEN\n", "README.md": "bye\n"})
	r, unreviewed, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || r.OK || len(r.Findings) != 1 || r.Findings[0].Kind != contract.Tier0Compile || strings.Join(unreviewed, ",") != "README.md" {
		t.Fatalf("%v %+v %v", err, r, unreviewed)
	}
	// with the engine green, the tests' red is the feedback
	st.script, st.cmds, st.envs = []engine.TestRun{junitRun(1, "tests/a.t broke:boom")}, nil, nil
	c = candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 3\n", "README.md": "bye\n"})
	if r, _, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests); err != nil || r.OK || len(r.Findings) != 1 || r.Findings[0].Kind != contract.Tier0Test {
		t.Fatalf("%v %+v", err, r)
	}
	// an engine that does not do tier0 leaves its files to the tests too
	st.script = []engine.TestRun{junitRun(0, "tests/a.t fine")}
	st.cmds, st.envs = nil, nil
	c = candidateOf(t, a, map[string]string{"src/lib/f.ts": "NO_TIER0\n", "src/lib/g.ts": "export const g = 1\n"})
	r, _, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || !r.OK || len(st.cmds) != 1 || st.envs[0]["A2DLC_CHANGED"] != "src/lib/f.ts src/lib/g.ts" {
		t.Fatalf("%v %+v ran %v %v", err, r, st.cmds, st.envs)
	}
}

// waitingEngine reviews only after the tests started (or 2 s went by), and says whether they had.
type waitingEngine struct {
	*fakeEngine
	testsStarted chan struct{}
	overlapped   bool
	err          error
}

func (w *waitingEngine) Tier0(ctx context.Context, e contract.EngineConfig, req contract.Request, baseDir, candDir string) (contract.Tier0Response, error) {
	select {
	case <-w.testsStarted:
		w.overlapped = true
	case <-time.After(2 * time.Second):
	}
	if w.err != nil {
		return contract.Tier0Response{}, w.err
	}
	return w.fakeEngine.Tier0(ctx, e, req, baseDir, candDir)
}

// The tests run while the engines review: neither waits for the other, and the findings keep their order (the engines'
// first). An engine's error is still the answer, and Tier0 returns only once the tests have stopped.
func TestTier0RunsTheTestsWhileTheEnginesReview(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{"schema_version":1,"engines":[{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}],
 "tests":{"image":"fake","paths":["tests/**"],"command":"run-all"}}`)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "engine and tests")
	c := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\nBROKEN\n"})
	started := make(chan struct{})
	st := &scriptedTests{script: []engine.TestRun{junitRun(1, "tests/a.t broke:boom")}, started: started}
	we := &waitingEngine{fakeEngine: &fakeEngine{}, testsStarted: started}
	a.Tests, a.Runner = st, we
	r, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || r.OK || !r.Reviewed || len(r.Findings) != 1 || r.Findings[0].Kind != contract.Tier0Compile {
		t.Fatalf("%v %+v", err, r)
	}
	if !we.overlapped {
		t.Fatal("the engine reviewed before the tests started: they ran one after the other")
	}
	started = make(chan struct{})
	st = &scriptedTests{script: []engine.TestRun{junitRun(0, "tests/a.t fine")}, started: started, delay: 200 * time.Millisecond}
	a.Tests, a.Runner = st, &waitingEngine{fakeEngine: &fakeEngine{}, testsStarted: started, err: fmt.Errorf("engine down")}
	if _, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests); err == nil || !strings.Contains(err.Error(), "engine down") {
		t.Fatalf("the engine's error must be the answer: %v", err)
	}
	if st.finished != len(st.cmds) || len(st.cmds) != 1 {
		t.Fatalf("Tier0 returned with the tests still running: %d started, %d finished", len(st.cmds), st.finished)
	}
}

// The timings a caller asks for record the engines' tier0, the export of the trees and the test run (Stage 3 logs them).
func TestTier0RecordsItsTimings(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{"schema_version":1,"engines":[{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}],
 "tests":{"image":"fake","paths":["tests/**"],"command":"run-all"}}`)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "engine and tests")
	a.Tests = &scriptedTests{script: []engine.TestRun{junitRun(0, "tests/a.t fine")}}
	c := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\n"})
	ctx, timings := WithTimings(context.Background())
	if _, _, err := a.Tier0With(ctx, "HEAD", c, nil, withTests); err != nil {
		t.Fatal(err)
	}
	if tm := timings(); len(tm.EngineOps) != 1 || tm.EngineOps[0].Name != "tier0" || len(tm.TestRuns) != 1 || tm.SyncMs == 0 || tm.TotalMs == 0 {
		t.Fatalf("%+v", tm)
	}
}

// Without the flag, Tier0 is the engines only: the review of a working tree that no builder wrote does not run the suite.
func TestTier0WithoutTheTestsFlagRunsNoTests(t *testing.T) {
	a, st := testsRepo(t)
	c := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	r, unreviewed, err := a.Tier0(context.Background(), "HEAD", c, nil)
	if err != nil || !r.OK || r.Reviewed || len(st.cmds) != 0 || strings.Join(unreviewed, ",") != "src/server.ts" {
		t.Fatalf("%v %+v %v ran %v", err, r, unreviewed, st.cmds)
	}
	// and a repo without config.tests behaves as before even with the flag
	a, _, _ = newRepo(t)
	a.Tests = &scriptedTests{}
	c = candidateOf(t, a, map[string]string{"README.md": "bye\n"})
	if r, _, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests); err != nil || !r.OK || r.Reviewed {
		t.Fatalf("%v %+v", err, r)
	}
}

// The feedback the builder pays for is bounded: past maxTestFindings the rest is one line.
func TestTier0BoundsTheFailedTestcasesItReports(t *testing.T) {
	var cases []string
	for i := 0; i < maxTestFindings+5; i++ {
		cases = append(cases, fmt.Sprintf("test/a.test.ts case%03d:bad", i))
	}
	a, _ := testsRepo(t, junitRun(1, cases...))
	c := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	r, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || r.OK || len(r.Findings) != maxTestFindings+1 || !strings.Contains(r.Findings[maxTestFindings].Message, "5 more testcases failed") {
		t.Fatalf("%v %d findings", err, len(r.Findings))
	}
}

// A feature intent that changes source files without adding or updating a test matching config.tests.paths is a Tier 0
// finding so the builder proves new behavior before leaving Stage 3; refactors or candidates with a changed test pass.
func TestTier0FeatureIntentRequiresChangedTest(t *testing.T) {
	a, _ := testsRepo(t, junitRun(0, "test/a.test.ts ok"), junitRun(0, "test/a.test.ts ok"), junitRun(0, "test/a.test.ts ok"))
	candNoTest := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})

	r, _, err := a.Tier0With(context.Background(), "HEAD", candNoTest, nil, Tier0Extra{Tests: true, ChangeKind: "feature"})
	if err != nil || r.OK || !r.Reviewed || len(r.Findings) != 1 || r.Findings[0].Kind != contract.Tier0Test || r.Findings[0].File != "src/server.ts" {
		t.Fatalf("feature without test: err=%v %+v", err, r)
	}

	rRef, _, err := a.Tier0With(context.Background(), "HEAD", candNoTest, nil, Tier0Extra{Tests: true, ChangeKind: "refactor"})
	if err != nil || !rRef.OK || len(rRef.Findings) != 0 {
		t.Fatalf("refactor without test: err=%v %+v", err, rRef)
	}

	candWithTest := candidateOf(t, a, map[string]string{
		"src/server.ts":        "export const s = 2\n",
		"test/feature.test.ts": "test('s', () => {})\n",
	})
	rFeat, _, err := a.Tier0With(context.Background(), "HEAD", candWithTest, nil, Tier0Extra{Tests: true, ChangeKind: "feature"})
	if err != nil || !rFeat.OK || len(rFeat.Findings) != 0 {
		t.Fatalf("feature with changed test: err=%v %+v", err, rFeat)
	}
}

// With tier0_command "baseline" and no baseline_command, Tier 0 falls back to tests.command through the suite cache
// whenever the test image carries a digest, so a second Tier 0 call on the same candidate tree is served from cache.
func TestTier0BaselineWithoutBaselineCommandCachesCandidate(t *testing.T) {
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	a, tf, dir := suiteRepo(t)
	cfg := strings.Replace(gatesConfig, `"command":"nop","baseline_command":"baseline"`, `"command":"run-all","tier0_command":"baseline"`, 1)
	write(t, dir, ".a2dlc/config.json", cfg)
	write(t, dir, "tests/a.t", "old uses:old\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "tier0 baseline without baseline_command")

	cand := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\nIMPL old\n"})
	if r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, withTests); err != nil || !r.OK || !r.Reviewed {
		t.Fatalf("first tier0: err=%v %+v", err, r)
	}
	runsAfterFirst := len(tf.runs)
	if runsAfterFirst == 0 || tf.runs[runsAfterFirst-1] != "run-all" {
		t.Fatalf("expected run-all via suite cache, got %+v", tf.runs)
	}
	if r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, withTests); err != nil || !r.OK || !r.Reviewed {
		t.Fatalf("second tier0: err=%v %+v", err, r)
	}
	if len(tf.runs) != runsAfterFirst {
		t.Fatalf("expected cached candidate suite run on second call, got %d total runs (was %d)", len(tf.runs), runsAfterFirst)
	}
}

type digestScriptedTests struct {
	*scriptedTests
}

func (*digestScriptedTests) ImageDigest(context.Context, string) (string, error) {
	return fakeTestsDigest, nil
}

// treeTests answers by the tree it runs on: the candidate's src/lib/f.ts says f = 2. With together set, a run waits for
// that many to be in flight; alone says one gave up waiting.
type treeTests struct {
	mu              sync.Mutex
	candidate, base engine.TestRun
	together, runs  int
	alone           bool
}

func (f *treeTests) ImageDigest(context.Context, string) (string, error) { return "sha256:x", nil }

func (f *treeTests) RunTests(_ context.Context, _ contract.TestsConfig, _ string, _ map[string]string, tree string) (engine.TestRun, error) {
	f.mu.Lock()
	f.runs++
	f.mu.Unlock()
	for t0 := time.Now(); ; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		ok := f.runs >= f.together
		f.alone = f.alone || !ok && time.Since(t0) > 5*time.Second
		alone := f.alone
		f.mu.Unlock()
		if ok || alone {
			break
		}
	}
	if b, _ := os.ReadFile(filepath.Join(tree, "src/lib/f.ts")); strings.Contains(string(b), "f = 2") {
		return f.candidate, nil
	}
	return f.base, nil
}

// With tier0_command "baseline" and a configured baseline_command, red testcases in unchanged test files that already
// fail on baseSha are filtered out of Tier 0 findings, while regressions (green on base, red on candidate) and
// failing changed/new tests are still returned to the builder.
func TestTier0IgnoresPreexistingBaseReds(t *testing.T) {
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	a, _, dir := suiteRepo(t)
	cfg := strings.Replace(gatesConfig, `"command":"nop","baseline_command":"baseline"`, `"command":"run-all","baseline_command":"baseline","tier0_command":"baseline"`, 1)
	write(t, dir, ".a2dlc/config.json", cfg)
	write(t, dir, "tests/pre.py", "def test_pre(): pass\n")
	write(t, dir, "tests/reg.py", "def test_reg(): pass\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "preexisting and regression baseline")

	// 1. Only an unchanged preexisting base red fails on candidate -> filtered out (OK=true).
	st := &treeTests{candidate: junitRun(1, "tests.pre test_pre:missing git"), base: junitRun(1, "tests.pre test_pre:missing git"), together: 2}
	a.Tests = st
	candPreOnly := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\nIMPL old\n"})
	r, _, err := a.Tier0With(context.Background(), "HEAD", candPreOnly, nil, withTests)
	if err != nil || !r.OK || !r.Reviewed || len(r.Findings) != 0 {
		t.Fatalf("preexisting-only red: err=%v r=%+v", err, r)
	}
	if st.runs != 2 || st.alone {
		t.Fatalf("the base's run waited for the candidate's: %d runs", st.runs)
	}
	if r, _, err = a.Tier0With(context.Background(), "HEAD", candPreOnly, nil, withTests); err != nil || !r.OK || st.runs != 2 {
		t.Fatalf("both runs come from the cache afterwards: err=%v r=%+v runs=%d", err, r, st.runs)
	}

	// 2. Same preexisting red PLUS a real regression (passes on base) PLUS a new failing test -> only regression + new fail kept.
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	st2 := &treeTests{candidate: junitRun(1, "tests.pre test_pre:missing git", "tests.reg test_reg:broke", "tests.new test_new:fail new"),
		base: junitRun(1, "tests.pre test_pre:missing git", "tests.reg test_reg")}
	a.Tests = st2
	candMixed := candidateOf(t, a, map[string]string{
		"src/lib/f.ts": "export const f = 2\nIMPL old\n",
		"tests/new.py": "def test_new(): assert False\n",
	})
	r2, _, err := a.Tier0With(context.Background(), "HEAD", candMixed, nil, withTests)
	if err != nil || r2.OK || !r2.Reviewed || len(r2.Findings) != 2 {
		t.Fatalf("mixed reds: err=%v r=%+v", err, r2)
	}
	msgs := r2.Findings[0].Message + " | " + r2.Findings[1].Message
	if strings.Contains(msgs, "test_pre") || !strings.Contains(msgs, "test_reg") || !strings.Contains(msgs, "test_new") {
		t.Fatalf("unexpected filtered findings: %+v", r2.Findings)
	}
}

// RFC-0012: a round the engines or the checks flag goes back to the builder without waiting for the test run, which is
// cancelled; with no engine the checks run first and the tests do not start.
func TestTier0CheapFindingsDoNotWaitForTheTests(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{"schema_version":1,"engines":[{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}],
 "tests":{"image":"fake","paths":["tests/**"],"command":"run-all"}}`)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "engine and tests")
	st := &scriptedTests{script: []engine.TestRun{junitRun(0, "tests/a.t fine")}, delay: 30 * time.Second}
	a.Tests = st
	c := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\nBROKEN\n"})
	t0 := time.Now()
	r, _, err := a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || r.OK || len(r.Findings) != 1 || r.Findings[0].Kind != contract.Tier0Compile {
		t.Fatalf("%v %+v", err, r)
	}
	if d := time.Since(t0); d > 10*time.Second {
		t.Fatalf("the round waited %v for the tests after an engine finding", d)
	}
	if st.finished != len(st.cmds) {
		t.Fatalf("Tier0 returned with the tests still running: %d started, %d finished", len(st.cmds), st.finished)
	}

	a, _, dir = newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{"schema_version":1,"engines":[],"tests":{"image":"fake","paths":["test/**"],"command":"run-all"},
 "checks":[{"id":"lint","image":"lint:1","command":"lint","severity":"blocking","fire_on":["stage:3"]}]}`)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "tests and a check")
	st = &scriptedTests{script: []engine.TestRun{junitRun(0, "test/a.t fine")}}
	a.Tests = st
	a.Checks = &fakeChecks{resp: map[string]contract.CheckResponse{"lint": response("lint", false, "src/server.ts::L1")}}
	c = candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	r, _, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests)
	if err != nil || r.OK || len(r.Findings) != 1 || r.Findings[0].Kind != contract.Tier0Check || len(st.cmds) != 0 {
		t.Fatalf("%v %+v, test runs %v", err, r, st.cmds)
	}
	// a clean check lets the tests run
	a.Checks = &fakeChecks{resp: map[string]contract.CheckResponse{"lint": response("lint", true)}}
	if r, _, err = a.Tier0With(context.Background(), "HEAD", c, nil, withTests); err != nil || !r.OK || len(st.cmds) != 1 {
		t.Fatalf("%v %+v, test runs %v", err, r, st.cmds)
	}
}

// TestTier0ChangedTestsRunsOnlyChangedTestsAndFallsBackWhenNone verifies tests.tier0_command "changed_tests":
// when test files changed, Tier 0 runs tests.command only over those changed test files; when only source files
// changed, it falls back to baseline_command (with preexisting base reds filtered).
func TestTier0ChangedTestsRunsOnlyChangedTestsAndFallsBackWhenNone(t *testing.T) {
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	a, _, dir := suiteRepo(t)
	cfg := strings.Replace(gatesConfig, `"command":"nop","baseline_command":"baseline"`, `"command":"run-changed","baseline_command":"baseline","tier0_command":"changed_tests"`, 1)
	write(t, dir, ".a2dlc/config.json", cfg)
	write(t, dir, "tests/pre.py", "def test_pre(): pass\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "changed_tests setup")

	// 1. New test file present: Tier 0 runs command (not baseline) with only tests/new.py in A2DLC_TESTS.
	st1 := &digestScriptedTests{scriptedTests: &scriptedTests{script: []engine.TestRun{
		junitRun(0, "tests.new test_ok"),
	}}}
	a.Tests = st1
	candWithTest := candidateOf(t, a, map[string]string{
		"src/lib/f.ts": "export const f = 2\nIMPL old\n",
		"tests/new.py": "def test_ok(): pass\n",
	})
	r1, _, err := a.Tier0With(context.Background(), "HEAD", candWithTest, nil, withTests)
	if err != nil || !r1.OK || !r1.Reviewed {
		t.Fatalf("with changed test: err=%v r=%+v", err, r1)
	}
	if len(st1.cmds) != 1 || st1.cmds[0] != "run-changed" || st1.envs[0]["A2DLC_TESTS"] != "tests/new.py" {
		t.Fatalf("expected run-changed with A2DLC_TESTS=tests/new.py, got cmds=%v envs=%v", st1.cmds, st1.envs)
	}

	// 2. Source-only change (no test file changed): falls back to baseline and still filters preexisting base reds.
	st2 := &treeTests{candidate: junitRun(1, "tests.pre test_pre:preexisting"), base: junitRun(1, "tests.pre test_pre:preexisting")}
	a.Tests = st2
	candSourceOnly := candidateOf(t, a, map[string]string{
		"src/lib/f.ts": "export const f = 2\nIMPL old\n",
	})
	r2, _, err := a.Tier0With(context.Background(), "HEAD", candSourceOnly, nil, withTests)
	if err != nil || !r2.OK || !r2.Reviewed || len(r2.Findings) != 0 {
		t.Fatalf("source-only fallback: err=%v r=%+v", err, r2)
	}
	if st2.runs != 2 {
		t.Fatalf("expected baseline fallback + base filter run, got %d runs", st2.runs)
	}
}
