package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
	"github.com/falsable/a2dlc/internal/engine"
)

// suiteRepo is gatesRepo with a covering test, committed, and a change of the source that keeps every test green.
func suiteRepo(t *testing.T) (App, *fakeTests, string) {
	t.Helper()
	a, _, tf, dir := gatesRepo(t)
	write(t, dir, "tests/b.t", "t_b uses:old\ncovers src/lib/f.ts:1-2\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "covering test")
	return a, tf, dir
}

// The candidate of one check is the base of the next one when its tree was committed as it was: the next check does not run
// the suite on the base again, and says the base came from the cache.
func TestSuiteCacheServesThePreviousCandidateAsTheNextBase(t *testing.T) {
	a, tf, dir := suiteRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 2\nIMPL old\n")
	v, err := a.Check(context.Background(), "")
	if err != nil || v.Verdict != contract.PASS {
		t.Fatalf("%v %s %+v", err, v.Verdict, v.TestGates)
	}
	if g := v.TestGates.Baseline; g.Status != contract.GateRan || g.Cached || g.CandidateCached {
		t.Fatalf("first check: %+v", g)
	}
	first := len(tf.runs)
	git(t, dir, "add", "src", "tests") // not .a2dlc: the gate outputs are outside the tree a check judges
	git(t, dir, "commit", "-qm", "step 1")
	write(t, dir, "src/lib/f.ts", "export const f = 3\nIMPL old\n")
	v, err = a.Check(context.Background(), "")
	if err != nil || v.Verdict != contract.PASS {
		t.Fatalf("%v %s %+v", err, v.Verdict, v.TestGates)
	}
	if g := v.TestGates.Baseline; !g.Cached || g.CandidateCached {
		t.Fatalf("second check: the base must come from the cache and the new candidate must run: %+v", g)
	}
	if got := len(tf.runs) - first; got != 1 {
		t.Fatalf("the second check ran the suite %d times, want 1 (the candidate only): %v", got, tf.runs)
	}
}

// A check of a tree that an earlier check already answered runs nothing for the baseline and judges the same coverage: the
// cached candidate run gives its report again.
func TestSuiteCacheGivesTheCoverageOfACachedCandidate(t *testing.T) {
	a, tf, dir := suiteRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 2\nIMPL old\n")
	v1, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	n := len(tf.runs)
	v2, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if g := v2.TestGates.Baseline; !g.Cached || !g.CandidateCached {
		t.Fatalf("second check of the same tree: %+v", g)
	}
	if len(tf.runs) != n {
		t.Fatalf("the baseline ran again on a tree it had answered: %v", tf.runs[n:])
	}
	if v1.Coverage == nil || len(v1.Coverage.Files) == 0 {
		t.Fatalf("the first check left no coverage to compare: %+v", v1.Coverage)
	}
	if !reflect.DeepEqual(v1.Coverage, v2.Coverage) || v1.Verdict != v2.Verdict {
		t.Fatalf("a cached candidate changed the verdict:\n%s %+v\n%s %+v", v1.Verdict, v1.Coverage, v2.Verdict, v2.Coverage)
	}
}

// Two worktrees of one repository share the cache, because it is keyed by the repository's common git directory.
func TestSuiteCacheIsSharedByTheWorktreesOfARepository(t *testing.T) {
	a, tf, dir := suiteRepo(t)
	t.Setenv("A2DLC_CACHE_DIR", "") // the default location, keyed by repository
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("LocalAppData", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	write(t, dir, "src/lib/f.ts", "export const f = 2\nIMPL old\n")
	if _, err := a.Check(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir() + "/wt"
	git(t, dir, "worktree", "add", "-q", "--detach", wt)
	b := a
	b.Repo.Dir = wt
	if a.cacheDir() == "" || a.cacheDir() != b.cacheDir() {
		t.Fatalf("the worktrees have different caches: %q %q", a.cacheDir(), b.cacheDir())
	}
	_ = tf
}

// A cached run that nobody reproduced counts as one of the two Stage -1 runs: one run settles it, and the answer is then
// marked reproduced so that the next Stage -1 runs nothing.
func TestSetBaselineUsesAnUnreproducedCachedRunAsTheFirstOfTwo(t *testing.T) {
	a, tf, dir := suiteRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 2\nIMPL old\n")
	if _, err := a.Check(context.Background(), ""); err != nil { // leaves the candidate's run in the cache, unreproduced
		t.Fatal(err)
	}
	git(t, dir, "add", "src", "tests")
	git(t, dir, "commit", "-qm", "step 1")
	n := len(tf.runs)
	out, err := a.SetBaseline(context.Background(), "HEAD")
	if err != nil || !out.Stable || out.Reason != "" {
		t.Fatalf("%v %+v", err, out)
	}
	if got := len(tf.runs) - n; got != 1 || !out.Cached || out.Reruns != 2 {
		t.Fatalf("one run was due, got %d (cached %v, reruns %d)", got, out.Cached, out.Reruns)
	}
	n = len(tf.runs)
	out, err = a.SetBaseline(context.Background(), "HEAD")
	if err != nil || !out.Stable || len(tf.runs) != n || !out.Cached || out.Reruns != 1 {
		t.Fatalf("a reproduced cached run must cost nothing: %v %+v, %d runs", err, out, len(tf.runs)-n)
	}
}

// With tests.tier0_command "baseline" (RFC-0004), Tier 0's run on a candidate is the baseline gate's run on it: the check of
// that candidate takes it from the cache, also when baseline_command uses the selection. Without the field it runs again.
func TestTier0BaselineRunServesTheCheckOfTheSameCandidate(t *testing.T) {
	for _, c := range []struct {
		name, baseline string
		cached         bool
	}{
		{"whole suite", `"baseline","tier0_command":"baseline"`, true},
		{"selection", `"baseline $A2DLC_CHANGED","tier0_command":"baseline"`, true},
		{"default", `"baseline"`, false},
	} {
		a, tf, dir := suiteRepo(t)
		// the fake's "nop" runs $A2DLC_TESTS only, and Tier 0's default leaves it empty: a command that runs the whole suite
		cfg := strings.Replace(gatesConfig, `"command":"nop"`, `"command":"all"`, 1)
		write(t, dir, ".a2dlc/config.json", strings.Replace(cfg, `"baseline_command":"baseline"`, `"baseline_command":`+c.baseline, 1))
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-qm", "config", "--allow-empty") // the default leaves the config as it was
		cand := candidateOf(t, a, map[string]string{"src/lib/f.ts": "export const f = 2\nIMPL old\n"})
		if _, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, withTests); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		n := len(tf.runs)
		v, err := a.CheckWith(context.Background(), "HEAD", CheckOptions{CandidateTree: cand})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if g := v.TestGates.Baseline; g.Status != contract.GateRan || g.CandidateCached != c.cached {
			t.Fatalf("%s: candidate cached %v, want %v: %+v (check ran %v)", c.name, g.CandidateCached, c.cached, g, tf.runs[n:])
		}
	}
}

// Without a digest the run cannot be keyed, and without baseline_command there is nothing to run instead: the first runs
// baseline_command uncached, the second runs tests.command as before.
func TestTier0BaselineFallsBack(t *testing.T) {
	for _, c := range []struct{ tests, want string }{
		{`"command":"run-all","baseline_command":"base-all","tier0_command":"baseline"`, "base-all"},
		{`"command":"run-all","tier0_command":"baseline"`, "run-all"},
	} {
		a, st := testsRepo(t, junitRun(0, "test/a.test.ts first"))
		write(t, a.Repo.Dir, ".a2dlc/config.json", strings.Replace(testsOnlyConfig, `"command":"run-all"`, c.tests, 1))
		git(t, a.Repo.Dir, "add", "-A")
		git(t, a.Repo.Dir, "commit", "-qm", "config")
		cand := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
		if r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, withTests); err != nil || !r.Reviewed {
			t.Fatalf("%s: %v %+v", c.want, err, r)
		}
		if len(st.cmds) != 1 || st.cmds[0] != c.want {
			t.Fatalf("ran %v, want %s", st.cmds, c.want)
		}
	}
}

// Any other value is refused when the config is read, as rung is: a misspelt "baseline" does not fall back to the default.
func TestTier0CommandRefusesAnUnknownValue(t *testing.T) {
	a, _ := testsRepo(t)
	write(t, a.Repo.Dir, ".a2dlc/config.json", strings.Replace(testsOnlyConfig, `"command":"run-all"`, `"command":"run-all","tier0_command":"Baseline"`, 1))
	git(t, a.Repo.Dir, "add", "-A")
	git(t, a.Repo.Dir, "commit", "-qm", "config")
	cand := candidateOf(t, a, map[string]string{"src/server.ts": "export const s = 2\n"})
	if _, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, withTests); err == nil || !strings.Contains(err.Error(), "tests.tier0_command") {
		t.Fatalf("want the config refused, got %v", err)
	}
}

// A consumer that commits another roles file before the next step (the factory writes one per lane) keeps the cached run of
// the previous candidate: the roles file is not in the key. Any other file is.
func TestSetBaselineIgnoresACommittedRolesFile(t *testing.T) {
	a, tf, dir := suiteRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 2\nIMPL old\n")
	if _, err := a.Check(context.Background(), ""); err != nil { // leaves the candidate's run in the cache, unreproduced
		t.Fatal(err)
	}
	git(t, dir, "add", "src", "tests")
	git(t, dir, "commit", "-qm", "step 1")
	write(t, dir, ".a2dlc/roles.json", `{"schema_version":1,"roles":{}}`)
	git(t, dir, "add", ".a2dlc/roles.json")
	git(t, dir, "commit", "-qm", "roles for step 2")
	n := len(tf.runs)
	out, err := a.SetBaseline(context.Background(), "HEAD")
	if err != nil || !out.Stable || out.Reason != "" {
		t.Fatalf("%v %+v", err, out)
	}
	if got := len(tf.runs) - n; got != 1 || !out.Cached {
		t.Fatalf("the candidate's cached run was due as the first of two, got %d runs (cached %v)", got, out.Cached)
	}
	write(t, dir, "README.md", "x\n")
	git(t, dir, "add", "README.md")
	git(t, dir, "commit", "-qm", "another file")
	n = len(tf.runs)
	out, err = a.SetBaseline(context.Background(), "HEAD")
	if err != nil || !out.Stable {
		t.Fatalf("%v %+v", err, out)
	}
	if got := len(tf.runs) - n; got != 2 || out.Cached {
		t.Fatalf("a change outside the roles file must miss the cache, got %d runs (cached %v)", got, out.Cached)
	}
}

// Stage -1's runs get A2DLC_STAGE=-1 and no other run does (RFC-0013). A command that reads it is keyed apart, so a check's
// run of the same tree does not stand in for one of Stage -1's two; a command that does not read it keeps the shared key.
func TestStageMinusOneRunsAreNamedAndKeyedApart(t *testing.T) {
	a, tf, dir := suiteRepo(t)
	write(t, dir, ".a2dlc/config.json", strings.Replace(gatesConfig, `"baseline_command":"baseline"`, `"baseline_command":"baseline $A2DLC_STAGE"`, 1))
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "config")
	write(t, dir, "src/lib/f.ts", "export const f = 2\nIMPL old\n")
	if _, err := a.Check(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	for i, s := range tf.stages {
		if s != "" {
			t.Fatalf("a check's run %d (%s) got %s=%q", i, tf.runs[i], EnvStage, s)
		}
	}
	git(t, dir, "add", "src")
	git(t, dir, "commit", "-qm", "step 1")
	n := len(tf.runs)
	out, err := a.SetBaseline(context.Background(), "HEAD")
	if err != nil || !out.Stable || out.Cached || out.Reruns != 2 {
		t.Fatalf("the check's run of this tree must not count for Stage -1: %v %+v", err, out)
	}
	if got := tf.stages[n:]; len(got) != 2 || got[0] != "-1" || got[1] != "-1" {
		t.Fatalf("Stage -1's runs got %s %v", EnvStage, got)
	}
}

type recordedTestCall struct {
	command   string
	tests     string
	changed   string
	stage     string
	candidate bool
}

// selectionAwareTests wraps fakeTests so real shell commands reading $A2DLC_TESTS/$A2DLC_CHANGED/$A2DLC_STAGE
// route to fakeTests ("nop" for targeted test commands, "baseline" for suite selection commands) while recording
// every uncached container invocation.
type selectionAwareTests struct {
	*fakeTests
	testCmd     string
	baselineCmd string
	mu          sync.Mutex
	calls       []recordedTestCall
}

func (s *selectionAwareTests) RunTests(ctx context.Context, cfg contract.TestsConfig, command string, env map[string]string, tree string) (engine.TestRun, error) {
	isCandidate := false
	if b, err := os.ReadFile(filepath.Join(tree, "tests/n.t")); err == nil && len(b) > 0 {
		if sb, err := os.ReadFile(filepath.Join(tree, "src/lib/f.ts")); err == nil && strings.Contains(string(sb), "IMPL added") {
			isCandidate = true
		}
	}
	s.mu.Lock()
	s.calls = append(s.calls, recordedTestCall{
		command:   command,
		tests:     env["A2DLC_TESTS"],
		changed:   env["A2DLC_CHANGED"],
		stage:     env[EnvStage],
		candidate: isCandidate,
	})
	s.mu.Unlock()
	routed := command
	switch command {
	case s.testCmd:
		routed = "nop"
	case s.baselineCmd:
		routed = "baseline"
	}
	return s.fakeTests.RunTests(ctx, cfg, routed, env, tree)
}

func (s *selectionAwareTests) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

// TestTier0ChangedTestsAndStage4GateNOPShareCandidateCache reproduces a lane with tests.tier0_command "changed_tests"
// plus a publisher check on a stripped second worktree:
//   - Stage 4 gateNOP candidate (tests.command) reuses Tier 0's cached candidate run;
//   - Stage 4 gateBaseline candidate misses Tier 0's cache by design (baseline_command vs tests.command);
//   - Stage 4 gateBaseline base misses Stage -1's cache by design (A2DLC_STAGE=-1 and different $A2DLC_CHANGED/$A2DLC_TESTS);
//   - Publisher's check in another worktree shares the same cacheDir and hits cache for both gateBaseline runs and
//     gateNOP candidate even after stripping orchestrator setup and replay files.
func TestTier0ChangedTestsAndStage4GateNOPShareCandidateCache(t *testing.T) {
	t.Setenv("A2DLC_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("LocalAppData", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	const (
		realTestCmd = `if [ "$A2DLC_STAGE" = 5 ]; then python -m pytest -q -x -p no:cacheprovider --junitxml="$A2DLC_JUNIT" $A2DLC_TESTS; else python -m coverage run --source=app,agora,agora_sdk,orchestrator,mcp,runner -m pytest -q -p no:cacheprovider --junitxml="$A2DLC_JUNIT" $A2DLC_TESTS; rc=$?; python -m coverage xml -q -o "$A2DLC_COVERAGE"; exit $rc; fi`
		realBaseCmd = `[ "$A2DLC_STAGE" = -1 ] && A2DLC_TESTS=; sel=$(python scripts/select_tests.py --list --changed "$(echo $A2DLC_CHANGED | tr ' ' ',')" | awk '/^  /{print $2}'); python -m coverage run --source=app,agora,agora_sdk,orchestrator,mcp,runner -m pytest -q -p no:cacheprovider --junitxml="$A2DLC_JUNIT" $sel $A2DLC_TESTS; rc=$?; python -m coverage xml -q -o "$A2DLC_COVERAGE"; exit $rc`
	)

	a, _, dir := newRepo(t)
	runner := &selectionAwareTests{
		fakeTests:   &fakeTests{},
		testCmd:     realTestCmd,
		baselineCmd: realBaseCmd,
	}
	a.Tests = runner

	cfg := contract.Config{
		SchemaVersion: 1,
		Engines:       []contract.EngineConfig{{Language: "typescript", Image: "fake", Paths: []string{"src/lib/**"}}},
		Tests: &contract.TestsConfig{
			Image:               "fake",
			Paths:               []string{"tests/**"},
			Command:             realTestCmd,
			BaselineCommand:     realBaseCmd,
			Tier0Command:        contract.Tier0CommandChangedTests,
			InvalidBaseFailures: []string{"ImportError"},
		},
	}
	b, err := encode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, ".a2dlc/config.json", string(b))
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\n")
	write(t, dir, "tests/a.t", "old uses:old\nprevious failed\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "plain base")
	plainBase := git(t, dir, "rev-parse", "HEAD")

	// Setup commit (factory setup + replay files) on top of plain base.
	for _, f := range suiteIgnoredPaths {
		write(t, dir, f, "setup\n")
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "lane setup")
	laneBase := git(t, dir, "rev-parse", "HEAD")

	// Stage -1: two runs of baseline_command with A2DLC_STAGE=-1.
	stOut, err := a.SetBaseline(context.Background(), "HEAD")
	if err != nil || !stOut.Stable || stOut.Reruns != 2 {
		t.Fatalf("Stage -1: err=%v out=%+v", err, stOut)
	}

	// Builder candidate on top of laneBase: modifies src/lib/f.ts and adds tests/n.t (keeps setup/replay files).
	cand := candidateOf(t, a, map[string]string{
		"src/lib/f.ts": "export const f = 1\nIMPL old\nIMPL added\n",
		"tests/n.t":    "test_added uses:added\ncovers src/lib/f.ts:1-3\n",
	})

	// Stage 3 Tier 0 with changed_tests: runs tests.command once on candidate with A2DLC_TESTS=tests/n.t.
	runner.reset()
	t0, _, err := a.Tier0With(context.Background(), laneBase, cand, nil, withTests)
	if err != nil || !t0.OK || !t0.Reviewed {
		t.Fatalf("Tier 0: err=%v r=%+v", err, t0)
	}
	if len(runner.calls) != 1 || runner.calls[0].command != realTestCmd || runner.calls[0].tests != "tests/n.t" {
		t.Fatalf("Tier 0 calls=%+v, want single tests.command over tests/n.t", runner.calls)
	}

	// Stage 4: gateNOP candidate MUST hit Tier 0's cached tests.command run; gateBaseline base & candidate miss by design.
	runner.reset()
	v4, err := a.CheckWith(context.Background(), laneBase, CheckOptions{CandidateTree: cand})
	if err != nil || v4.Verdict != contract.PASS {
		t.Fatalf("Stage 4: err=%v v=%s gates=%+v cov=%+v", err, v4.Verdict, v4.TestGates, v4.Coverage)
	}
	if g := v4.TestGates.Baseline; g.Cached || g.CandidateCached {
		t.Fatalf("Stage 4 baseline must miss Stage -1 (different A2DLC_STAGE/selection) and Tier 0 (different command), got %+v", g)
	}
	if !v4.TestGates.NOPOracle.CandidateCached {
		t.Fatalf("Stage 4 nop_oracle must report CandidateCached=true when hitting Tier 0 cache: %+v", v4.TestGates.NOPOracle)
	}
	if v4.Coverage == nil || len(v4.Coverage.Files) == 0 {
		t.Fatalf("Stage 4 lost coverage on cached gateNOP candidate: %+v", v4.Coverage)
	}
	for _, c := range runner.calls {
		if c.command == realTestCmd && c.candidate {
			t.Fatalf("Stage 4 gateNOP re-ran tests.command on candidate instead of hitting Tier 0 cache: %+v", runner.calls)
		}
	}

	// Publisher: second worktree of the same repository checking candidate stripped of setup/replay files on plainBase.
	wt := filepath.Join(t.TempDir(), "publish")
	git(t, dir, "worktree", "add", "-q", "--detach", wt, plainBase)
	pub := a
	pub.Repo.Dir = wt
	if a.cacheDir() == "" || a.cacheDir() != pub.cacheDir() {
		t.Fatalf("publisher worktree uses different cacheDir: lane=%q pub=%q", a.cacheDir(), pub.cacheDir())
	}
	write(t, wt, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, wt, "tests/n.t", "test_added uses:added\ncovers src/lib/f.ts:1-3\n")
	git(t, wt, "add", "src", "tests")
	git(t, wt, "commit", "-qm", "stripped publish commit")

	runner.reset()
	vPub, err := pub.Check(context.Background(), plainBase)
	if err != nil || vPub.Verdict != contract.PASS {
		t.Fatalf("Publisher check: err=%v v=%s gates=%+v cov=%+v", err, vPub.Verdict, vPub.TestGates, vPub.Coverage)
	}
	if g := vPub.TestGates.Baseline; !g.Cached || !g.CandidateCached {
		t.Fatalf("Publisher gateBaseline missed cache across stripped setup/replay files: %+v", g)
	}
	if !vPub.TestGates.NOPOracle.CandidateCached {
		t.Fatalf("Publisher nop_oracle must report CandidateCached=true: %+v", vPub.TestGates.NOPOracle)
	}
	if !reflect.DeepEqual(v4.Coverage, vPub.Coverage) {
		t.Fatalf("Publisher coverage mismatch: stage4=%+v pub=%+v", v4.Coverage, vPub.Coverage)
	}
	for _, c := range runner.calls {
		if c.command == realTestCmd && c.candidate {
			t.Fatalf("Publisher gateNOP re-ran tests.command on candidate instead of hitting cache: %+v", runner.calls)
		}
	}
}

// TestSuiteKeySeparatesTestsAndChangedEnvVars verifies that suiteKey hashes $A2DLC_TESTS and $A2DLC_CHANGED
// independently: a command reading only $A2DLC_TESTS (such as tests.command) must share cache keys across callers
// that pass different $A2DLC_CHANGED values (e.g., Tier 0 passing all changed files vs gateNOP passing sources only).
func TestSuiteKeySeparatesTestsAndChangedEnvVars(t *testing.T) {
	a := gateInput{cfg: contract.TestsConfig{Image: "i"}, tests: []string{"tests/a.t"}, sources: []string{"src/a.ts"}}
	sameTestsDiffSrc := gateInput{cfg: contract.TestsConfig{Image: "i"}, tests: []string{"tests/a.t"}, sources: []string{"src/a.ts", "tests/a.t"}}
	diffTestsSameSrc := gateInput{cfg: contract.TestsConfig{Image: "i"}, tests: []string{"tests/b.t"}, sources: []string{"src/a.ts"}}

	onlyTestsCmd := "pytest $A2DLC_TESTS"
	if suiteKey("t", a, onlyTestsCmd, "d") != suiteKey("t", sameTestsDiffSrc, onlyTestsCmd, "d") {
		t.Fatal("command reading only A2DLC_TESTS had its cache split by A2DLC_CHANGED")
	}
	if suiteKey("t", a, onlyTestsCmd, "d") == suiteKey("t", diffTestsSameSrc, onlyTestsCmd, "d") {
		t.Fatal("command reading A2DLC_TESTS shared a key across different A2DLC_TESTS")
	}

	onlyChangedCmd := "select $A2DLC_CHANGED"
	if suiteKey("t", a, onlyChangedCmd, "d") != suiteKey("t", diffTestsSameSrc, onlyChangedCmd, "d") {
		t.Fatal("command reading only A2DLC_CHANGED had its cache split by A2DLC_TESTS")
	}
	if suiteKey("t", a, onlyChangedCmd, "d") == suiteKey("t", sameTestsDiffSrc, onlyChangedCmd, "d") {
		t.Fatal("command reading A2DLC_CHANGED shared a key across different A2DLC_CHANGED")
	}
}

// TestGateNOPOverlayDoesNotUseCandidateCache ensures gateNOP never serves an unoverlaid cached candidate result when
// --tests-overlay supplies overlaid test files.
func TestGateNOPOverlayDoesNotUseCandidateCache(t *testing.T) {
	a, _, tf, dir := gatesRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	v1, err := a.Check(context.Background(), "")
	if err != nil || v1.Verdict != contract.PASS || v1.TestGates.NOPOracle.CandidateCached {
		t.Fatalf("plain check: err=%v v=%s nop=%+v", err, v1.Verdict, v1.TestGates.NOPOracle)
	}

	overlayDir := t.TempDir()
	write(t, overlayDir, "tests/o.t", "test_overlaid uses:added\n")
	before := len(tf.runs)
	v2, err := a.CheckWith(context.Background(), "", CheckOptions{TestsOverlay: overlayDir})
	if err != nil || v2.Verdict != contract.PASS || v2.TestGates.NOPOracle.CandidateCached {
		t.Fatalf("overlay check: err=%v v=%s gates=%+v tests=%+v cov=%+v", err, v2.Verdict, v2.TestGates, v2.Tests, v2.Coverage)
	}
	if _, ok := testsOf(v2)["test_overlaid"]; !ok {
		t.Fatalf("overlaid testcase missing from verdict (served stale cache?): %+v", v2.Tests)
	}
	if len(tf.runs) == before {
		t.Fatalf("overlaid gateNOP did not run test runner")
	}
}
