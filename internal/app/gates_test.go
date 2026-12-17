package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falsable/a2dlc/internal/contract"
	"github.com/falsable/a2dlc/internal/engine"
	"github.com/falsable/a2dlc/internal/junit"
)

// withoutImpl removes the lines that are markers for the tests (IMPL <symbol>, LINES a-b), not behavior of f.
func withoutImpl(b []byte) []byte {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(l, "IMPL ") && !strings.HasPrefix(l, "LINES ") {
			out = append(out, l)
		}
	}
	return []byte(strings.Join(out, "\n"))
}

// Stub of the fake engine: each IMPL the candidate adds goes to the base as STUB.
func (m *fakeEngine) Stub(_ context.Context, e contract.EngineConfig, req contract.Request, baseDir, candDir string) (contract.StubResponse, map[string][]byte, error) {
	if msg, ok := m.stubErr[e.Image]; ok {
		return contract.StubResponse{}, nil, errors.New(msg)
	}
	r := contract.StubResponse{SchemaVersion: 1, Stubbed: []contract.StubFile{}, Unstubbed: []string{}, ModifiedTests: m.modified}
	files := map[string][]byte{}
	for _, f := range req.ChangedFiles {
		old, _ := os.ReadFile(filepath.Join(baseDir, f))
		newContent, _ := os.ReadFile(filepath.Join(candDir, f))
		var symbols []string
		text := string(old)
		for _, l := range strings.Split(string(newContent), "\n") {
			if s, ok := strings.CutPrefix(l, "IMPL "); ok && !strings.Contains(string(old), l) {
				symbols = append(symbols, s)
				text += "\nSTUB " + s
			}
		}
		if len(symbols) > 0 {
			r.Stubbed = append(r.Stubbed, contract.StubFile{File: f, Symbols: symbols})
			files[f] = []byte(text)
		}
	}
	return r, files, nil
}

// Signatures of the fake engine: each "IMPL <symbol>" of the candidate is a public signature, on the line where it is.
func (m *fakeEngine) Signatures(_ context.Context, _ contract.EngineConfig, req contract.Request, _, candDir string) (contract.SignaturesResponse, error) {
	r := contract.SignaturesResponse{SchemaVersion: 1, Files: []contract.SignatureFile{}}
	for _, f := range req.ChangedFiles {
		newContent, _ := os.ReadFile(filepath.Join(candDir, f))
		sigFile := contract.SignatureFile{File: f, Symbols: []contract.Signature{}}
		for i, l := range strings.Split(string(newContent), "\n") {
			if s, ok := strings.CutPrefix(l, "IMPL "); ok {
				sigFile.Symbols = append(sigFile.Symbols, contract.Signature{Name: s, Signature: "def " + s + "()", Lines: []int{i + 1, i + 1}})
			}
		}
		r.Files = append(r.Files, sigFile)
	}
	return r, nil
}

// Mutate of the fake engine (block 5): one mutant per changed line, which replaces that line with "MUT <n>", up to
// max_mutants; what does not fit goes to not_generated.
func (m *fakeEngine) Mutate(_ context.Context, _ contract.EngineConfig, req contract.Request, _, candDir string) (contract.MutateResponse, map[string][]byte, error) {
	var b contract.MutateBudget
	if err := json.Unmarshal(req.Budget, &b); err != nil {
		return contract.MutateResponse{}, nil, err
	}
	r := contract.MutateResponse{SchemaVersion: 1, Mutants: []contract.Mutant{}, NotGenerated: []contract.FileReason{}, Pruned: []contract.PrunedMutant{}}
	files := map[string][]byte{}
	for _, f := range req.ChangedFiles {
		newContent, _ := os.ReadFile(filepath.Join(candDir, f))
		for _, l := range b.ChangedLines[f] {
			if len(r.Mutants) == b.MaxMutants {
				r.NotGenerated = append(r.NotGenerated, contract.FileReason{File: f, Reason: fmt.Sprintf("max_mutants=%d", b.MaxMutants)})
				break
			}
			lines := strings.Split(string(newContent), "\n")
			lines[l-1] = fmt.Sprintf("MUT %d", l)
			id := fmt.Sprintf("m%03d", len(r.Mutants)+1)
			r.Mutants = append(r.Mutants, contract.Mutant{ID: id, File: f, Line: l, Operator: contract.OpConstant, Description: "numeric constant changed: +1"})
			files[id] = []byte(strings.Join(lines, "\n"))
		}
	}
	return r, files, nil
}

// fakeTests runs the .t files of tests/: one "name state" line per testcase. The state "uses:<symbol>" passes if some
// src file has "IMPL <symbol>", fails with NotImplementedError if it has "STUB <symbol>", and otherwise fails with
// ImportError. "nop" runs the files of $A2DLC_TESTS; "baseline", all of them. A .t with KILL leaves no JUnit. A line
// "covers <file>:<a>-<b>" leaves LCOV coverage with those lines executed (and lines 1-99 as statements). A line
// "imports <symbol>" is the module's import: without "IMPL" or "STUB" of that symbol in src the whole file does not
// collect (no testcase in the JUnit), like a module ImportError in pytest. The state "loads:<path>" passes if the tree
// has that file and otherwise fails with a vitest-style message naming it ("Failed to load url <path>"); "asserts:<path>"
// passes the same way and otherwise fails with a bare AssertionError. A line "requires <module>" is a module that imports
// <module>, a package nobody installed: on every tree the file does not collect, and the error says so in its body, as
// pytest does (its message attribute is only "collection failure"). The state "needs-exec:<name>" fails on every tree
// with the FileNotFoundError of a subprocess that cannot find <name>.
type fakeTests struct {
	mu       sync.Mutex // the candidate and the NOP run are concurrent
	runs     []string
	selected []string      // A2DLC_TESTS of each run, in the order they started
	stages   []string      // A2DLC_STAGE of each run
	module   bool          // classname is the module of the file, as pytest writes it, instead of "c"
	noFile   bool          // no file attribute and the file as classname, as vitest writes it
	delay    time.Duration // each run takes at least this long
	inflight int
	peak     int            // most runs in flight at once
	byCmd    map[string]int // runs in flight by command
	mixed    bool           // a baseline run and a NOP run were in flight at once
	// nopAwaitsBaseline makes a NOP run wait, up to this long, until a baseline run is in flight: the overlap no longer
	// depends on which goroutine the scheduler runs first, and a baseline that needs NOP's slot shows up as a timeout
	nopAwaitsBaseline time.Duration
	awaitTimeouts     int // NOP runs whose wait ran out: no baseline run started while they held their slot
}

// fakeTestsDigest is the digest the fake tests image resolves to; the baseline gate keys its cache by it.
const fakeTestsDigest = "sha256:00000000000000000000000000000000000000000000000000000000000000f1"

// ImageDigest makes the fake image a pushed one.
func (f *fakeTests) ImageDigest(context.Context, string) (string, error) { return fakeTestsDigest, nil }

func (f *fakeTests) RunTests(_ context.Context, _ contract.TestsConfig, command string, env map[string]string, tree string) (engine.TestRun, error) {
	for end := time.Now().Add(f.nopAwaitsBaseline); command == "nop" && f.nopAwaitsBaseline > 0; time.Sleep(5 * time.Millisecond) {
		f.mu.Lock()
		running, out := f.byCmd["baseline"] > 0, time.Now().After(end)
		if out && !running {
			f.awaitTimeouts++
		}
		f.mu.Unlock()
		if running || out {
			break
		}
	}
	f.mu.Lock()
	f.runs = append(f.runs, command)
	f.selected = append(f.selected, env["A2DLC_TESTS"])
	f.stages = append(f.stages, env[EnvStage])
	f.inflight++
	f.peak = max(f.peak, f.inflight)
	if f.byCmd == nil {
		f.byCmd = map[string]int{}
	}
	f.byCmd[command]++
	f.mixed = f.mixed || f.byCmd["baseline"] > 0 && f.byCmd["nop"] > 0
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.byCmd[command]--
		f.mu.Unlock()
	}()
	time.Sleep(f.delay)
	var files []string
	if command == "nop" {
		files = strings.Fields(env["A2DLC_TESTS"])
	} else {
		m, _ := filepath.Glob(filepath.Join(tree, "tests", "*.t"))
		for _, x := range m {
			files = append(files, "tests/"+filepath.Base(x))
		}
	}
	covers := map[string]map[int]bool{}
	src := ""
	filepath.WalkDir(filepath.Join(tree, "src"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			src += string(b) + "\n"
		}
		return nil
	})
	var x strings.Builder
	x.WriteString("<testsuites><testsuite>")
	exit := 0
	for _, a := range files {
		b, err := os.ReadFile(filepath.Join(tree, filepath.FromSlash(a)))
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		collects, body := true, ""
		for _, l := range lines {
			if s, ok := strings.CutPrefix(l, "requires "); ok {
				collects, exit, body = false, 1, "ModuleNotFoundError: No module named '"+s+"'"
			}
			if s, ok := strings.CutPrefix(l, "imports "); ok && !strings.Contains(src, "IMPL "+s) && !strings.Contains(src, "STUB "+s) {
				collects, exit = false, 1
			}
		}
		if !collects {
			// like pytest: a <testcase> without a test name, with <error>, for the module that does not import
			fmt.Fprintf(&x, `<testcase classname="" name="%s" file="%s"><error message="collection failure">%s</error></testcase>`, strings.TrimSuffix(a, ".t"), a, body)
			continue
		}
		for _, l := range lines {
			fields := strings.Fields(l)
			if len(fields) == 1 && fields[0] == "KILL" {
				return engine.TestRun{Exit: 3, Log: "dead process"}, nil
			}
			if len(fields) == 2 && fields[0] == "imports" {
				continue
			}
			if len(fields) == 2 && fields[0] == "covers" {
				var file string
				var d, h int
				if i := strings.LastIndex(fields[1], ":"); i > 0 {
					file = fields[1][:i]
					fmt.Sscanf(fields[1][i+1:], "%d-%d", &d, &h)
				}
				if covers[file] == nil {
					covers[file] = map[int]bool{}
				}
				for n := d; n <= h; n++ {
					covers[file][n] = true
				}
				continue
			}
			if len(fields) != 2 {
				continue
			}
			state := fields[1]
			if s, ok := strings.CutPrefix(state, "uses:"); ok {
				switch {
				case strings.Contains(src, "IMPL "+s):
					state = "passed"
				case strings.Contains(src, "STUB "+s):
					state = "failed:NotImplementedError"
				default:
					state = "failed:ImportError: cannot import name " + s
				}
			}
			if p, ok := strings.CutPrefix(state, "loads:"); ok {
				// like vitest: a missing module is reported as a failed testcase under the test's own id, in the runner's words
				if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(p))); err != nil {
					state = "failed:Failed to load url " + p + " (resolved id: " + p + "). Does the file exist?"
				} else {
					state = "passed"
				}
			}
			if n, ok := strings.CutPrefix(state, "needs-exec:"); ok {
				state = "failed:FileNotFoundError: [Errno 2] No such file or directory: '" + n + "'"
			}
			if p, ok := strings.CutPrefix(state, "asserts-names:"); ok {
				// an assertion that says which file is missing, as agencia-ia's contract tests do (bead a2dlc-9ks)
				if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(p))); err != nil {
					state = "failed:AssertionError: the contract " + p[strings.LastIndex(p, "/")+1:] + " does not exist in /work/contracts"
				} else {
					state = "passed"
				}
			}
			if p, ok := strings.CutPrefix(state, "asserts:"); ok {
				// the same dependency on a file, but the failure is an assertion that names no file
				if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(p))); err != nil {
					state = "failed:AssertionError"
				} else {
					state = "passed"
				}
			}
			class := "c"
			if f.module {
				class = moduleOf(a)
			}
			if f.noFile {
				fmt.Fprintf(&x, `<testcase classname="%s" name="%s">`, a, fields[0])
			} else {
				fmt.Fprintf(&x, `<testcase classname="%s" name="%s" file="%s">`, class, fields[0], a)
			}
			if m, ok := strings.CutPrefix(state, "failed"); ok {
				exit = 1
				fmt.Fprintf(&x, `<failure message="%s"/>`, strings.TrimPrefix(m, ":"))
			}
			x.WriteString("</testcase>")
		}
	}
	x.WriteString("</testsuite></testsuites>")
	r := engine.TestRun{JUnit: []byte(x.String()), Exit: exit}
	if len(covers) > 0 {
		var cov strings.Builder
		for file, lines := range covers {
			fmt.Fprintf(&cov, "SF:/work/%s\n", file)
			for n := 1; n < 100; n++ {
				h := 0
				if lines[n] {
					h = 1
				}
				fmt.Fprintf(&cov, "DA:%d,%d\n", n, h)
			}
			cov.WriteString("end_of_record\n")
		}
		r.Coverage = []byte(cov.String())
	}
	return r, nil
}

func testCase(id, status, msg string) junit.Case {
	p := strings.SplitN(id, "::", 2)
	return junit.Case{File: p[0], Classname: "c", Name: p[1], Status: status, Message: msg}
}

func mapOf(cs ...junit.Case) map[string]junit.Case {
	m := map[string]junit.Case{}
	for _, c := range cs {
		m[c.ID()] = c
	}
	return m
}

func TestJudgeNOP(t *testing.T) {
	invalid, _ := classifier([]string{"ImportError"}, []string{"External.Internal.added"}, nil)
	candidate := mapOf(testCase("t.py::old", "passed", ""), testCase("t.py::valid", "passed", ""), testCase("t.py::characterizes", "passed", ""),
		testCase("t.py::import", "passed", ""), testCase("t.py::nostub", "passed", ""), testCase("t.py::absent", "passed", ""),
		testCase("t.py::red", "failed", "assert 1 == 2"), testCase("t.py::skipped", "skipped", ""))
	own := mapOf(testCase("t.py::old", "passed", ""))
	nop := mapOf(testCase("t.py::old", "passed", ""), testCase("t.py::valid", "failed", "NotImplementedError"),
		testCase("t.py::characterizes", "passed", ""), testCase("t.py::import", "failed", "ImportError: x"),
		testCase("t.py::nostub", "failed", "AttributeError: 'Internal' object has no attribute 'added'"),
		testCase("t.py::red", "failed", "assert"))
	want := map[string]string{"valid": "PASS", "characterizes": "PASS", "import": "INCONCLUSIVE", "nostub": "INCONCLUSIVE",
		"absent": "INCONCLUSIVE", "red": "FAIL"}
	for _, intent := range []bool{false, true} {
		got := map[string]contract.TestResult{}
		for _, r := range judgeNOP(candidate, own, nil, nop, intent, false, false, invalid, nil) {
			got[strings.TrimPrefix(r.Target, "t.py::c::")] = r
		}
		if _, ok := got["old"]; ok {
			t.Error("a test that already existed on the base was judged as new")
		}
		if _, ok := got["skipped"]; ok {
			t.Error("a test skipped on the candidate was judged")
		}
		for n, v := range want {
			if n == "characterizes" && intent {
				v = "FAIL"
			}
			if got[n].Verdict != v {
				t.Errorf("intent=%v %s: %+v, want %s", intent, n, got[n], v)
			}
		}
		if got["characterizes"].Characterization == intent {
			t.Errorf("intent=%v: characterization=%v", intent, got["characterizes"].Characterization)
		}
	}
}

// TestJudgeNOPGuard covers RFC-0003: with tests.nop_base_passing guard, a base-passing new test is a guard only next to a
// proving test of the same file, only when the change declares intent, and never when the testcase names no file.
func TestJudgeNOPGuard(t *testing.T) {
	invalid, _ := classifier([]string{"ImportError"}, nil, nil)
	noFile := junit.Case{Name: "nofile", Status: "passed"}
	candidate := mapOf(testCase("a.py::proves", "passed", ""), testCase("a.py::guards", "passed", ""),
		testCase("b.py::alone", "passed", ""), testCase("c.py::import", "passed", ""), testCase("c.py::rides", "passed", ""), noFile)
	nop := mapOf(testCase("a.py::proves", "failed", "NotImplementedError"), testCase("a.py::guards", "passed", ""),
		testCase("b.py::alone", "passed", ""), testCase("c.py::import", "failed", "ImportError: x"), testCase("c.py::rides", "passed", ""),
		junit.Case{Name: "nofile", Status: "passed"})
	cases := []struct {
		intent, guard bool
		want          map[string]string
	}{
		{true, true, map[string]string{"a.py::c::proves": "PASS", "a.py::c::guards": "PASS guard", "b.py::c::alone": "FAIL",
			"c.py::c::import": "INCONCLUSIVE", "c.py::c::rides": "FAIL", "junit::nofile": "FAIL"}},
		{true, false, map[string]string{"a.py::c::guards": "FAIL", "b.py::c::alone": "FAIL"}},
		{false, true, map[string]string{"a.py::c::guards": "PASS characterization", "b.py::c::alone": "PASS characterization"}},
	}
	for _, tc := range cases {
		got := map[string]string{}
		for _, r := range judgeNOP(candidate, map[string]junit.Case{}, nil, nop, tc.intent, tc.guard, false, invalid, nil) {
			v := r.Verdict
			if r.Guard {
				v += " guard"
			}
			if r.Characterization {
				v += " characterization"
			}
			got[r.Target] = v
		}
		for id, want := range tc.want {
			if got[id] != want {
				t.Errorf("intent=%v guard=%v %s: %q, want %q", tc.intent, tc.guard, id, got[id], want)
			}
		}
	}
}

// The tests-only config of RFC-0002 declares no engine: no stub, and no language to take invalid_base_failures from.
const nopTestsOnlyConfig = `{"schema_version":1,"engines":[],"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline"}}`

func testsOnlyRepo(t *testing.T, config string) (App, string) {
	t.Helper()
	a, _, _, dir := gatesRepo(t)
	write(t, dir, ".a2dlc/config.json", config)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "tests-only config")
	return a, dir
}

// A runner may report a failed import as a failed testcase under the test's own id. With no engine nothing says which
// failures are invalid, so a test that fails on the base only because the module the candidate adds is not there would
// be a valid failure and PASS (bead a2dlc-pef). The message names the file: that is the failure of the collection, not of
// the test.
func TestNOPImportFailureNamingAFileTheCandidateAddsIsInvalidWithoutAnEngine(t *testing.T) {
	a, dir := testsOnlyRepo(t, nopTestsOnlyConfig)
	write(t, dir, "src/lib/rateLimiter.ts", "export const limit = 10\n")
	write(t, dir, "tests/n.t", "test_limit loads:src/lib/rateLimiter.ts\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := testsOf(v)["test_limit"]
	if got.Verdict != contract.INCONCLUSIVE || got.Base != contract.TestFailed || !strings.Contains(got.Reason, "import") {
		t.Fatalf("%+v", got)
	}
}

// The lock of the one above: an assertion that fails on the base for a message that names no file stays a valid failure.
func TestNOPAssertionFailureStaysAValidFailureWithoutAnEngine(t *testing.T) {
	a, dir := testsOnlyRepo(t, nopTestsOnlyConfig)
	write(t, dir, "src/lib/rateLimiter.ts", "export const limit = 10\n")
	write(t, dir, "tests/n.t", "test_limit asserts:src/lib/rateLimiter.ts\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if got := testsOf(v)["test_limit"]; got.Verdict != contract.PASS || got.Base != contract.TestFailed {
		t.Fatalf("%+v", got)
	}
}

// Bead a2dlc-9ks. A change that adds a data file (a schema, a fixture) and a test that asserts it exists: on the base the
// assertion names the file, and that is the test proving the change, not a collection error. An import of a module the
// candidate adds, in the same repo, stays invalid.
func TestNOPAssertionNamingADataFileTheCandidateAddsIsAValidFailure(t *testing.T) {
	a, dir := testsOnlyRepo(t, nopTestsOnlyConfig)
	write(t, dir, "contracts/governed-tool.schema.json", "{}\n")
	write(t, dir, "src/lib/rateLimiter.ts", "export const limit = 10\n")
	write(t, dir, "tests/n.t", "test_contract asserts-names:contracts/governed-tool.schema.json\ntest_limit loads:src/lib/rateLimiter.ts\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := testsOf(v)
	if c := got["test_contract"]; c.Verdict != contract.PASS || c.Base != contract.TestFailed {
		t.Fatalf("%+v", c)
	}
	if l := got["test_limit"]; l.Verdict != contract.INCONCLUSIVE || !strings.Contains(l.Reason, "import") {
		t.Fatalf("%+v", l)
	}
}

// A data file is never the target of an import, so its stem names nothing the runner failed to load. The code files an
// import resolves to keep counting, in every language the pef cases cover (a Python and a TypeScript module).
func TestAddedWithoutStubSkipsDataFiles(t *testing.T) {
	none := func(string) bool { return false }
	all := func(string) bool { return true }
	got := addedWithoutStub([]string{"contracts/governed-tool.schema.json", "tests/fixtures/data.YAML", "docs/notes.md", "src/lib/slug.ts", "pkg/store.py", "Makefile"},
		nil, none, all)
	if strings.Join(got, ",") != "src/lib/slug.ts,pkg/store.py,Makefile" {
		t.Fatal(got)
	}
}

// pef with the runners' own words: an import error of an added Python module and of an added TypeScript module, each
// reported as a failure under the test id, with engines: [] (nothing stubs the module).
func TestClassifierStillNamesAddedPythonAndTypeScriptModulesNotDataFiles(t *testing.T) {
	added := addedWithoutStub([]string{"app/rate_limiter.py", "src/slugify.ts", "contracts/governed-tool.schema.json"},
		nil, func(string) bool { return false }, func(string) bool { return true })
	invalid, err := classifier(nil, nil, added)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		msg  string
		want bool
	}{
		{"ModuleNotFoundError: No module named 'app.rate_limiter'", true},
		{"Error: Failed to resolve import \"../src/slugify\" from \"test/slugify.test.ts\". Does the file exist?", true},
		{"AssertionError: El contrato governed-tool.schema.json no existe en /work/contracts", false},
	} {
		if got := invalid(c.msg); got != c.want {
			t.Errorf("%q: invalid=%v, want %v", c.msg, got, c.want)
		}
	}
}

// A file the candidate adds is named by its stem, whatever the language writes around it, and a stem is a whole word.
func TestClassifierNamesTheFilesTheCandidateAdds(t *testing.T) {
	invalid, err := classifier(nil, nil, []string{"src/lib/rate_limiter.py", "src/lib/RateLimiter.ts", "src/a.ts", "src/added.ts"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		msg  string
		want bool
	}{
		{"Failed to load url ../src/lib/RateLimiter.ts (resolved id: ../src/lib/RateLimiter.ts)", true},
		// measured with vitest 2026-10-31 (a2dlc-factory-node-cov:0.1): the <failure> of a test file whose import is missing
		{"Failed to load url ../src/added (resolved id: ../src/added) in /w/test/a.test.ts. Does the file exist?", true},
		{"ModuleNotFoundError: No module named 'lib.rate_limiter'", true},
		{"Cannot find module '../ratelimiter'", true},
		{"AssertionError: expected 500 to be 404", false},
		{"expected a to equal b", false},
		{"RateLimiterError: boom", false},
	} {
		if got := invalid(c.msg); got != c.want {
			t.Errorf("%q: invalid=%v, want %v", c.msg, got, c.want)
		}
	}
}

// Only a file that is new, that the candidate still has and that no engine stubbed can be the cause of an import error
// nobody can classify: a stubbed file fails inside the stub, and a modified one exists on the base.
func TestAddedWithoutStubKeepsOnlyNewUnstubbedFiles(t *testing.T) {
	onBase := map[string]bool{"src/old.ts": true}
	inCandidate := func(f string) bool { return f != "src/gone.ts" }
	got := addedWithoutStub([]string{"src/old.ts", "src/new.ts", "src/stubbed.ts", "src/gone.ts"},
		map[string][]byte{"src/stubbed.ts": nil}, func(f string) bool { return onBase[f] }, inCandidate)
	if strings.Join(got, ",") != "src/new.ts" {
		t.Fatal(got)
	}
}

// Bead a2dlc-35w. The same tests-only repo, with an engine that is asked for stubs only (config.tests.stub_engine).
const stubEngineConfig = `{"schema_version":1,"engines":[],"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline",` +
	`"stub_engine":{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}}}`

// A new test of a module the candidate adds fails on the base inside the stub, so it is judged: PASS, one stub, and the
// base failure is the stub's (NotImplementedError of the fake), not a missing import.
func TestNOPJudgesATestOfANewModuleThroughTheStubEngine(t *testing.T) {
	a, dir := testsOnlyRepo(t, stubEngineConfig)
	write(t, dir, "src/lib/limiter.ts", "IMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := testsOf(v)["test_added"]
	if got.Verdict != contract.PASS || got.Base != contract.TestFailed || !strings.Contains(got.Message, "NotImplementedError") {
		t.Fatalf("%+v", got)
	}
	if g := v.TestGates.NOPOracle; g.Status != contract.GateRan || len(g.Stubs) != 1 {
		t.Fatalf("%+v", g)
	}
}

// The lock of the one above (rule: what nobody could run is not a pass): the same candidate in a repo that names no stub
// engine has no stub, and the import failure stays INCONCLUSIVE.
func TestNOPWithoutAStubEngineStaysInconclusiveForANewModule(t *testing.T) {
	a, dir := testsOnlyRepo(t, nopTestsOnlyConfig)
	write(t, dir, "src/lib/limiter.ts", "IMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := testsOf(v)["test_added"]
	if got.Verdict != contract.INCONCLUSIVE || len(v.TestGates.NOPOracle.Stubs) != 0 {
		t.Fatalf("%+v %+v", got, v.TestGates.NOPOracle)
	}
}

// The stub engine is no engine of config.engines: it never reviews. The fake counts its differential runs (Run), and the
// stub operation is not one of them.
func TestStubEngineIsAskedForStubsOnly(t *testing.T) {
	a, dir := testsOnlyRepo(t, stubEngineConfig)
	m := a.Runner.(*fakeEngine)
	write(t, dir, "src/lib/limiter.ts", "IMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if m.calls != 0 || len(v.Targets) != 0 {
		t.Fatalf("the stub engine reviewed: %d runs, targets %+v", m.calls, v.Targets)
	}
	if len(v.TestGates.NOPOracle.Stubs) != 1 {
		t.Fatalf("it gave no stub: %+v", v.TestGates.NOPOracle)
	}
}

// A reviewing engine that does not do stub (a black-box engine) claims the source first, so verdict.Assign never gives it
// to the stub engine. The core offers it to the stub engine after the refusal, and the new test is judged.
func TestStubEngineGetsTheSourcesAReviewingEngineGaveNoStubsFor(t *testing.T) {
	a, dir := testsOnlyRepo(t, `{"schema_version":1,"engines":[{"language":"typescript","image":"bb","paths":["src/lib/**"],"budget":{}}],`+
		`"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline",`+
		`"stub_engine":{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}}}`)
	a.Runner.(*fakeEngine).stubErr = map[string]string{"bb": "stub is not performed by the black-box engine"}
	write(t, dir, "src/lib/limiter.ts", "IMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := testsOf(v)["test_added"]
	if got.Verdict != contract.PASS || got.Base != contract.TestFailed || !strings.Contains(got.Message, "NotImplementedError") {
		t.Fatalf("%+v", got)
	}
	if g := v.TestGates.NOPOracle; len(g.Stubs) != 1 || strings.Contains(g.Reason, "no stubs from") {
		t.Fatalf("%+v", g)
	}
}

func TestNewRedsDoNotCountPrevious(t *testing.T) {
	base := mapOf(testCase("t.py::previous", "failed", ""), testCase("t.py::breaks", "passed", ""))
	candidate := mapOf(testCase("t.py::previous", "failed", ""), testCase("t.py::breaks", "failed", ""), testCase("t.py::fresh", "error", ""),
		testCase("t.py::judged", "failed", ""))
	got := newReds(base, candidate, map[string]bool{"t.py::c::judged": true})
	if strings.Join(got, ",") != "t.py::c::breaks,t.py::c::fresh" {
		t.Fatal(got)
	}
}

// Flaky only if it is intermittent on the base; a stable green on the base and an intermittent red on the candidate
// blocks.
func TestJudgeReds(t *testing.T) {
	id := "t.py::c::x"
	runs := func(s ...string) []map[string]junit.Case {
		var out []map[string]junit.Case
		for _, e := range s {
			out = append(out, mapOf(testCase("t.py::x", e, "")))
		}
		return out
	}
	base, candidate := mapOf(testCase("t.py::x", "passed", "")), mapOf(testCase("t.py::x", "failed", "m"))
	cases := []struct {
		baseRuns, candRuns []map[string]junit.Case
		want               string
		flaky              bool
	}{
		{runs("failed", "passed", "passed"), runs("failed", "failed", "failed"), "PASS", true},
		{runs("passed", "passed", "passed"), runs("passed", "failed", "passed"), "FAIL", false},
		{runs("passed", "passed", "passed"), runs("failed", "failed", "failed"), "FAIL", false},
	}
	for i, c := range cases {
		r := judgeReds([]string{id}, base, candidate, c.baseRuns, c.candRuns)
		if len(r) != 1 || r[0].Verdict != c.want || r[0].Flaky != c.flaky || len(r[0].Reruns.Base) != 3 {
			t.Errorf("case %d: %+v", i, r)
		}
	}
}

func TestReadable(t *testing.T) {
	if (run{junit: false}).readable() == nil {
		t.Error("without JUnit passed")
	}
	if (run{junit: true, exit: 1, cases: mapOf(testCase("t.py::a", "passed", ""))}).readable() == nil {
		t.Error("red without identifiable failed tests passed")
	}
	if err := (run{junit: true, exit: 1, cases: mapOf(testCase("t.py::a", "failed", ""))}).readable(); err != nil {
		t.Error(err)
	}
}

const gatesConfig = `{"schema_version":1,"engines":[{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}],
 "tests":{"image":"fake","paths":["tests/**"],"command":"nop","baseline_command":"baseline","invalid_base_failures":["ImportError"]}}`

func gatesRepo(t *testing.T) (App, *fakeEngine, *fakeTests, string) {
	t.Helper()
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	a, m, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", gatesConfig)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\n")
	write(t, dir, "tests/a.t", "old uses:old\nprevious failed\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "base with tests")
	tf := &fakeTests{}
	a.Tests = tf
	return a, m, tf, dir
}

func testsOf(v contract.Verdict) map[string]contract.TestResult {
	m := map[string]contract.TestResult{}
	for _, t := range v.Tests {
		m[t.Target[strings.LastIndex(t.Target, "::")+2:]] = t
	}
	return m
}

func TestCheckFeatureWithTestPasses(t *testing.T) {
	a, _, _, dir := gatesRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	ts := testsOf(v)
	if v.Verdict != contract.PASS || ts["test_added"].Verdict != contract.PASS || ts["test_added"].Base != contract.TestFailed {
		t.Fatalf("%s %+v %+v", v.Verdict, v.TestGates, v.Tests)
	}
	if v.TestGates.NOPOracle.Status != contract.GateRan || len(v.TestGates.NOPOracle.Stubs) != 1 || v.TestGates.Baseline.Status != contract.GateRan {
		t.Fatalf("%+v", v.TestGates)
	}
	if _, ok := ts["previous"]; ok {
		t.Fatal("a red from before on the base was judged")
	}
	// verdict.timings: the check times itself (candidate and base with stubs at least, the stub operation, and a total)
	if v.Timings == nil || v.Timings.TotalMs <= 0 {
		t.Fatalf("timings: %+v", v.Timings)
	}
	names := map[string]bool{}
	for _, r := range v.Timings.TestRuns {
		names[r.Name] = true
	}
	if !names["candidate"] || !names["base_with_stubs"] {
		t.Fatalf("test runs not timed: %+v", v.Timings.TestRuns)
	}
	var ops []string
	for _, o := range v.Timings.EngineOps {
		ops = append(ops, o.Name)
	}
	if !strings.Contains(strings.Join(ops, ","), "stub") || v.Timings.StubsMs <= 0 {
		t.Fatalf("stub operation not timed: %+v", v.Timings)
	}
}

// A test that passes with stubs does not prove the change: FAIL and escalation; with a characterization_test waiver
// without a signature, check passes and verify stops.
func TestCheckTestWithoutTeethAndItsWaiver(t *testing.T) {
	a, _, _, dir := gatesRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, dir, "tests/n.t", "test_any passed\n")
	v, _ := a.Check(context.Background(), "")
	if v.Verdict != contract.FAIL || testsOf(v)["test_any"].Reason == "" {
		t.Fatalf("%s %+v", v.Verdict, v.Tests)
	}
	var esc contract.Escalations
	if err := a.read("", pathEscalations, &esc); err != nil || len(esc.Items) != 1 || esc.Items[0].Kind != "test_without_teeth" {
		t.Fatalf("%v %+v", err, esc)
	}
	target := testsOf(v)["test_any"].Target
	write(t, dir, ".a2dlc/waivers.json", `{"schema_version":1,"waivers":[{"target":"`+target+`","decision":"characterization_test","reason":"r"}]}`)
	v, _ = a.Check(context.Background(), "")
	if v.Verdict != contract.PASS || len(v.PendingWaivers) != 1 || !testsOf(v)["test_any"].Waived {
		t.Fatalf("%s %v %+v", v.Verdict, v.PendingWaivers, v.Tests)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "c")
	probs, _ := a.Verify("HEAD")
	if !strings.Contains(strings.Join(probs, "|"), "waiver for "+target) {
		t.Fatal(probs)
	}
	// a waiver of another class does not cover the test
	write(t, dir, ".a2dlc/waivers.json", `{"schema_version":1,"waivers":[{"target":"`+target+`","decision":"quarantine_flaky","reason":"r"}]}`)
	if v, _ = a.Check(context.Background(), "HEAD~1"); v.Verdict != contract.FAIL {
		t.Fatal("quarantine_flaky covered a NOP FAIL")
	}
}

// A regression of an existing test blocks after its re-runs, and tests do not reach the engine.
func TestCheckRegressionBlocks(t *testing.T) {
	a, m, tf, dir := gatesRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 1\n")
	v, _ := a.Check(context.Background(), "")
	r := testsOf(v)["old"]
	if v.Verdict != contract.FAIL || r.Gate != contract.GateBaseline || r.Reruns == nil || len(r.Reruns.Base) != 3 {
		t.Fatalf("%s %+v", v.Verdict, v.Tests)
	}
	if m.calls != 1 || v.TestGates.NOPOracle.Status != contract.GateNotApplicable {
		t.Fatalf("engine %d, gates %+v", m.calls, v.TestGates)
	}
	// 1 base + 1 candidate + 3×2 re-runs; the second time the base comes from the cache
	if len(tf.runs) != 8 {
		t.Fatal(tf.runs)
	}
	v, _ = a.Check(context.Background(), "")
	// the second time the candidate comes from the cache too: only the 3×2 re-runs of the new red remain
	if !v.TestGates.Baseline.Cached || !v.TestGates.Baseline.CandidateCached || len(tf.runs) != 14 {
		t.Fatalf("%+v %d", v.TestGates.Baseline, len(tf.runs))
	}
}

// A baseline cache planted in the tree, with the exact key and the regression set as red previous, is not read: the
// cache lives outside the repo.
func TestPlantedCacheInTreeIsIgnored(t *testing.T) {
	a, _, _, dir := gatesRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 1\n")
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	cfg, _ := a.config()
	tree, err := a.Repo.TreeID(base)
	if err != nil {
		t.Fatal(err)
	}
	key := suiteKey(tree, gateInput{cfg: *cfg.Tests}, "baseline", fakeTestsDigest)
	fake := `{"exit":1,"junit":"<testsuite><testcase classname=\"c\" name=\"old\" file=\"tests/a.t\"><failure message=\"m\"/></testcase></testsuite>"}`
	for _, d := range []string{filepath.Join(dir, ".a2dlc", "cache"), filepath.Join(dir, ".a2dlc")} {
		write(t, d, "suite-"+key+".json", fake)
	}
	v, _ := a.Check(context.Background(), "")
	if v.Verdict != contract.FAIL || v.TestGates.Baseline.Cached {
		t.Fatalf("the planted cache washed the regression: %s %+v", v.Verdict, v.TestGates.Baseline)
	}
}

// A flaky test with its signed quarantine is covered and is not escalated again; a quarantine over a stable regression
// warns that the core saw no intermittency.
func TestQuarantineOfFlaky(t *testing.T) {
	v := contract.Verdict{Verdict: contract.PASS, PendingWaivers: []string{}, TestGates: &contract.TestGates{},
		Tests: []contract.TestResult{
			{Target: "t.py::c::flaky", Gate: contract.GateBaseline, Verdict: contract.PASS, Flaky: true},
			{Target: "t.py::c::stable", Gate: contract.GateBaseline, Verdict: contract.FAIL, Reason: "r"}}}
	w := map[string]contract.Waiver{
		"t.py::c::flaky":  {Target: "t.py::c::flaky", Decision: contract.QuarantineFlaky},
		"t.py::c::stable": {Target: "t.py::c::stable", Decision: contract.QuarantineFlaky}}
	addTests(&v, w, map[string]bool{"t.py::c::flaky": true})
	if !v.Tests[0].Waived || !v.Tests[1].Waived || v.Verdict != contract.PASS || strings.Join(v.PendingWaivers, ",") != "t.py::c::stable" {
		t.Fatalf("%+v %v", v.Tests, v.PendingWaivers)
	}
	esc := escalations(v)
	if len(esc) != 1 || esc[0].Kind != "signature_pending" || !strings.Contains(esc[0].Summary, "saw no intermittency") {
		t.Fatalf("%+v", esc)
	}
}

func TestCheckTestsDoNotReachEngineAndDeadRunIsInconclusive(t *testing.T) {
	a, m, _, dir := gatesRepo(t)
	write(t, dir, "tests/conftest.t", "KILL\n")
	v, _ := a.Check(context.Background(), "")
	if v.Verdict != contract.INCONCLUSIVE || v.TestGates.NOPOracle.Status != contract.GateError || m.calls != 0 {
		t.Fatalf("%s %+v engine=%d", v.Verdict, v.TestGates, m.calls)
	}
	for _, o := range v.OutOfScope {
		if strings.HasPrefix(o.File, "tests/") {
			t.Fatalf("a test was left out of scope of the engines: %+v", o)
		}
	}
}

func TestEscalationsWithStableID(t *testing.T) {
	v := contract.Verdict{Targets: []contract.VerdictTarget{{TargetResult: contract.TargetResult{Target: "a.ts::f", Verdict: contract.FAIL,
		Counterexample: &contract.Counterexample{Args: "1", Old: "1", New: "2"}}}}, PendingWaivers: []string{}}
	e1, e2 := escalations(v), escalations(v)
	if len(e1) != 1 || e1[0].ID != e2[0].ID || e1[0].Kind != "behavior_divergence" || !strings.HasPrefix(e1[0].ID, "esc-") {
		t.Fatal(e1)
	}
	ids := []string{escalation("tooling", "a::b", "", contract.Evidence{}).ID, escalation("flaky_test", "a::b", "", contract.Evidence{}).ID}
	sort.Strings(ids)
	if ids[0] == ids[1] {
		t.Fatal("two kinds of the same target with the same id")
	}
}

// A feature or a bugfix declares the behavior change by its change_kind, so a new test that passes on the base is a FAIL
// without any stub. A refactor declares none and keeps the characterization path.
func TestDeclaresBehaviorByChangeKind(t *testing.T) {
	for kind, want := range map[string]bool{"feature": true, "bugfix": true, "refactor": false, "": false} {
		if got := declaresBehavior(gateInput{changeKind: kind}); got != want {
			t.Fatalf("change_kind %q: %v", kind, got)
		}
	}
	if !declaresBehavior(gateInput{intent: true}) || !declaresBehavior(gateInput{symbols: []string{"src/lib/f.ts::g"}}) {
		t.Fatal("an enforce_new_behavior waiver and a stub still declare the behavior change")
	}
}

// End to end through gateNOP: the candidate adds a test that passes on the base. A feature makes it a FAIL; a refactor
// reads it as a characterization test and passes it.
func TestGateNOPJudgesAPassingNewTestByChangeKind(t *testing.T) {
	a, _, _, dir := gatesRepo(t)
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	write(t, dir, "tests/new.t", "newcase uses:old\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "candidate test")
	head := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	cfg, _ := a.config()
	for kind, want := range map[string]string{"feature": contract.FAIL, "refactor": contract.PASS} {
		_, res := a.gateNOP(context.Background(), gateInput{cfg: *cfg.Tests, baseSha: base, tree: head, tests: []string{"tests/new.t"}, changeKind: kind})
		if len(res) != 1 || res[0].Verdict != want {
			t.Fatalf("change_kind %s: %+v", kind, res)
		}
	}
}

// agencia-ia-3fgy: the builder put a new fixture in a conftest.py that tests.paths does not match. The stubbed base kept
// its old conftest.py, so the new tests errored there for the missing fixture instead of meeting the stub.
func TestGateNOPTakesTestSupportOutsideTestsPathsFromTheCandidate(t *testing.T) {
	a, _, _, dir := gatesRepo(t)
	base := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	write(t, dir, "conftest.py", "fixture\n")
	write(t, dir, "tests/new.t", "newcase loads:conftest.py\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "candidate test and fixture")
	head := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))
	cfg, _ := a.config()
	_, res := a.gateNOP(context.Background(), gateInput{cfg: *cfg.Tests, baseSha: base, tree: head, tests: []string{"tests/new.t"},
		sources: []string{"conftest.py"}, changeKind: "refactor"})
	if len(res) != 1 || res[0].Verdict != contract.PASS {
		t.Fatalf("the stubbed base ran without the candidate's conftest.py: %+v", res)
	}
}

// The suite cache key carries the image digest: a moved tag is another environment.
func TestCacheKeyCarriesTheImageDigest(t *testing.T) {
	in := gateInput{cfg: contract.TestsConfig{Image: "tests:1"}}
	a, b, none := suiteKey("t", in, "base", "sha256:a"), suiteKey("t", in, "base", "sha256:b"), suiteKey("t", in, "base", "")
	if a == b || a == none || b == none {
		t.Fatalf("digests do not separate the keys: %s %s %s", a, b, none)
	}
}

// A result recorded under other limits does not stand for a run under these.
func TestCacheKeyCarriesTheLimits(t *testing.T) {
	seen := map[string]contract.TestsConfig{}
	for _, cfg := range []contract.TestsConfig{{Image: "i"}, {Image: "i", TimeoutS: 60}, {Image: "i", Memory: "1g"}, {Image: "i", CPUs: 1}, {Image: "i", CPUs: 1.5}} {
		key := suiteKey("t", gateInput{cfg: cfg}, "base", "d")
		if other, ok := seen[key]; ok {
			t.Fatalf("%+v and %+v share a key", cfg, other)
		}
		seen[key] = cfg
	}
}

// The key names the content of the tree, not a commit, and the selection only when the command reads it: a baseline that
// runs the whole suite is the same run whichever files changed, and one that names $A2DLC_TESTS is not.
func TestSuiteKeyFollowsTheTreeAndOnlyTheSelectionTheCommandNames(t *testing.T) {
	one := gateInput{cfg: contract.TestsConfig{Image: "i"}, baseSha: "c1", tests: []string{"tests/a.t"}, sources: []string{"src/a.ts"}}
	two := gateInput{cfg: contract.TestsConfig{Image: "i"}, baseSha: "c2", tests: []string{"tests/b.t"}, sources: []string{"src/b.ts"}}
	if suiteKey("t", one, "vitest run", "d") != suiteKey("t", two, "vitest run", "d") {
		t.Fatal("a whole-suite command keyed by the files that changed: the previous step's candidate run could not serve as the next base")
	}
	if suiteKey("t", one, "vitest run", "d") == suiteKey("u", one, "vitest run", "d") {
		t.Fatal("another tree has the same key")
	}
	for _, cmd := range []string{"vitest run $A2DLC_TESTS", "run ${A2DLC_CHANGED}"} {
		if suiteKey("t", one, cmd, "d") == suiteKey("t", two, cmd, "d") {
			t.Fatalf("%q reads the selection and two selections share a key", cmd)
		}
	}
}

// Two runs of the baseline that disagree are named by their first differing test; equal runs agree.
func TestUnreproducibleNamesTheFirstDifference(t *testing.T) {
	first := mapOf(testCase("tests/a.t::one", "passed", ""), testCase("tests/a.t::two", "passed", ""))
	same := mapOf(testCase("tests/a.t::one", "passed", ""), testCase("tests/a.t::two", "passed", ""))
	if got := unreproducible(first, same); got != "" {
		t.Fatalf("equal runs reported as different: %s", got)
	}
	flipped := mapOf(testCase("tests/a.t::one", "passed", ""), testCase("tests/a.t::two", "failed", ""))
	if got := unreproducible(first, flipped); !strings.Contains(got, "::two was passed on one run and failed") {
		t.Fatalf("status change not named: %q", got)
	}
	missing := mapOf(testCase("tests/a.t::one", "passed", ""))
	if got := unreproducible(first, missing); !strings.Contains(got, "::two was passed on one run and missing") {
		t.Fatalf("missing test not named: %q", got)
	}
}

// Bead a2dlc-cgl. A new test that could not run because of the environment says nothing about the change: the verdict is
// INCONCLUSIVE and the reason names the missing piece, so the user can fix the image. A failure the change causes stays FAIL.
const envConfig = `{"schema_version":1,"engines":[],"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline"}}`

func envCheck(t *testing.T, files map[string]string) (contract.Verdict, map[string]contract.TestResult) {
	t.Helper()
	a, dir := testsOnlyRepo(t, envConfig)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	for f, c := range files {
		write(t, dir, f, c)
	}
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	return v, testsOf(v)
}

// click 22177f8: a file under tests.paths that imports a package the test image lacks. It errors on both sides with
// "collection failure"; the module is in the body of the error.
func TestNOPFileThatImportsAMissingThirdPartyModuleIsInconclusiveNamingIt(t *testing.T) {
	v, got := envCheck(t, map[string]string{"tests/typing_path.t": "requires typing_extensions\n"})
	r := got["tests/typing_path"]
	if r.Verdict != contract.INCONCLUSIVE || r.Base != contract.TestError || r.Candidate != contract.TestError ||
		!strings.Contains(r.Reason, "typing_extensions") || !strings.Contains(r.Reason, "environment") {
		t.Fatalf("%+v", r)
	}
	if v.Verdict != contract.INCONCLUSIVE {
		t.Fatalf("verdict %s, want INCONCLUSIVE", v.Verdict)
	}
}

// agencia-ia 767a5cb: the render tests call the node executable, absent from the test image.
func TestNOPTestThatNeedsAMissingExecutableIsInconclusiveNamingIt(t *testing.T) {
	v, got := envCheck(t, map[string]string{"tests/render.t": "test_render needs-exec:node\n"})
	r := got["test_render"]
	if r.Verdict != contract.INCONCLUSIVE || r.Base != contract.TestFailed || r.Candidate != contract.TestFailed ||
		!strings.Contains(r.Reason, "node") || !strings.Contains(r.Reason, "environment") {
		t.Fatalf("%+v", r)
	}
	if v.Verdict != contract.INCONCLUSIVE {
		t.Fatalf("verdict %s, want INCONCLUSIVE", v.Verdict)
	}
}

// The control: what the change was supposed to provide and does not is the change's failure, not the environment's.
func TestNOPFailuresTheChangeCausesStayFail(t *testing.T) {
	_, got := envCheck(t, map[string]string{
		"tests/sym.t":    "test_symbol uses:missing\n",              // a symbol of the repo the candidate lacks
		"tests/sub.t":    "requires lib.newmodule\n",                // a new module inside a package of the repo
		"tests/top.t":    "requires f\n",                            // the top-level name is a file of the repo
		"tests/data.t":   "test_data needs-exec:fixture.json\n",     // a data file, not an executable
		"tests/assert.t": "test_assert asserts:src/lib/absent.ts\n", // a plain assertion
	})
	for _, id := range []string{"test_symbol", "tests/sub", "tests/top", "test_data"} {
		if r := got[id]; r.Verdict != contract.FAIL {
			t.Errorf("%s: %+v, want FAIL", id, r)
		}
	}
}

// An existing test whose body the engine reports as changed is judged like a new one: red on the candidate is FAIL, a valid
// failure on the base is PASS (the edit strengthened it), and a pass on the base is INCONCLUSIVE (bead a2dlc-8ug). One the
// engine did not report stays out.
func TestJudgeNOPChangedExistingTest(t *testing.T) {
	invalid, _ := classifier(nil, nil, nil)
	candidate := mapOf(testCase("t.py::weak", "passed", ""), testCase("t.py::strong", "passed", ""), testCase("t.py::broken", "failed", "assert"),
		testCase("t.py::same", "passed", ""))
	own := mapOf(testCase("t.py::weak", "passed", ""), testCase("t.py::strong", "passed", ""), testCase("t.py::broken", "failed", "assert"),
		testCase("t.py::same", "passed", ""))
	nop := mapOf(testCase("t.py::weak", "passed", ""), testCase("t.py::strong", "failed", "AssertionError"), testCase("t.py::broken", "failed", "assert"),
		testCase("t.py::same", "passed", ""))
	changed := map[string]bool{testCase("t.py::weak", "", "").ID(): true, testCase("t.py::strong", "", "").ID(): true, testCase("t.py::broken", "", "").ID(): true}
	got := map[string]contract.TestResult{}
	for _, intent := range []bool{false, true} {
		for _, r := range judgeNOP(candidate, own, changed, nop, intent, false, false, invalid, nil) {
			got[strings.TrimPrefix(r.Target, "t.py::c::")] = r
		}
		for n, v := range map[string]string{"weak": "INCONCLUSIVE", "strong": "PASS", "broken": "FAIL"} {
			if got[n].Verdict != v {
				t.Errorf("intent=%v %s: %+v, want %s", intent, n, got[n], v)
			}
		}
		if _, ok := got["same"]; ok {
			t.Errorf("intent=%v: an existing test the engine did not report was judged", intent)
		}
	}
}

func TestChangedBodiesNamesTestsLikeTheEngineDoes(t *testing.T) {
	mk := func(file, class, name string) junit.Case {
		return junit.Case{File: file, Classname: class, Name: name, Status: "passed"}
	}
	own := mapOf(mk("tests/t.py", "tests.t", "test_a[1]"), mk("tests/t.py", "tests.t.TestB", "test_m"), mk("tests/t.py", "tests.t", "test_c"),
		mk("tests/t.py", "elsewhere", "test_d"))
	got := changedBodies(own, []string{"tests/t.py"}, []string{"tests/t.py::test_a", "tests/t.py::TestB.test_m", "tests/t.py::test_d"})
	if len(got) != 2 || !got[mk("tests/t.py", "tests.t", "test_a[1]").ID()] || !got[mk("tests/t.py", "tests.t.TestB", "test_m").ID()] {
		t.Fatalf("%v", got)
	}
}

func TestChangedBodiesMatchesGoAndTSJUnit(t *testing.T) {
	mk := func(file, class, name string) junit.Case {
		return junit.Case{File: file, Classname: class, Name: name, Status: "passed"}
	}
	goSub := mk("", "github.com/falsable/demo/internal/pkg", "TestCalc/neg")
	goOtherPkg := mk("", "github.com/falsable/demo/internal/other", "TestCalc")
	goUntouched := mk("", "github.com/falsable/demo/internal/pkg", "TestKeep")
	tsCase := mk("", "tests/calc.test.ts", "calc > adds")
	phpCase := mk("tests/CalcTest.php", `App\Tests\CalcTest`, "testAdds")

	own := mapOf(goSub, goOtherPkg, goUntouched, tsCase, phpCase)
	got := changedBodies(own,
		[]string{"internal/pkg/calc_test.go", "tests/calc.test.ts", "tests/CalcTest.php"},
		[]string{
			"internal/pkg/calc_test.go::TestCalc",
			"tests/calc.test.ts::calc > adds",
			"tests/CalcTest.php::CalcTest::testAdds",
		})
	if !got[goSub.ID()] || got[goOtherPkg.ID()] || got[goUntouched.ID()] || !got[tsCase.ID()] || !got[phpCase.ID()] {
		t.Fatalf("unexpected match set: %v", got)
	}
}

type stubFilesRecorder struct {
	*fakeEngine
	seen [][]string
}

func (s *stubFilesRecorder) Stub(ctx context.Context, e contract.EngineConfig, req contract.Request, baseDir, candDir string) (contract.StubResponse, map[string][]byte, error) {
	s.mu.Lock()
	s.seen = append(s.seen, append([]string(nil), req.ChangedFiles...))
	s.mu.Unlock()
	return s.fakeEngine.Stub(ctx, e, req, baseDir, candDir)
}

// RFC-0014: modified existing tests under tests/** must be dispatched to Stub even when engine.paths covers only src/**.
func TestStubsDispatchesOldTestsOutsideSourcePaths(t *testing.T) {
	const cfg = `{"schema_version":1,"engines":[{"language":"python","image":"fake","paths":["src/**/*.py"],"budget":{}}],` +
		`"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline"}}`
	a, dir := testsOnlyRepo(t, cfg)
	rec := &stubFilesRecorder{fakeEngine: &fakeEngine{modified: []string{"tests/a.t::old"}}}
	a.Runner = rec
	a.Tests.(*fakeTests).module = true
	write(t, dir, "tests/a.t", "old passed\nprevious failed\n")
	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got, judged := testsOf(v)["old"]
	if !judged || got.Verdict != contract.INCONCLUSIVE || v.Verdict == contract.PASS {
		t.Fatalf("expected INCONCLUSIVE on weakened existing test, got v=%s test=%+v", v.Verdict, got)
	}
	sawOldTest := false
	for _, batch := range rec.seen {
		for _, f := range batch {
			if f == "tests/a.t" {
				sawOldTest = true
			}
		}
	}
	if !sawOldTest {
		t.Fatalf("Stub never received tests/a.t when engine.paths excluded tests/**: %v", rec.seen)
	}
}

const modifiedTestsConfig = `{"schema_version":1,"engines":[],"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline",` +
	`"stub_engine":{"language":"typescript","image":"fake","paths":["src/lib/**","tests/**"],"budget":{}}}}`

// The case of the bead: a change that touches no source and drops what an existing test checked. The test still passes on the
// candidate and on the base, so before the engine's modified_tests was read nothing judged it and the check said PASS.
func TestCheckWeakenedExistingTestIsNotPass(t *testing.T) {
	for _, reported := range []bool{false, true} {
		a, dir := testsOnlyRepo(t, modifiedTestsConfig)
		a.Tests.(*fakeTests).module = true
		if reported {
			a.Runner.(*fakeEngine).modified = []string{"tests/a.t::old"}
		}
		write(t, dir, "tests/a.t", "old passed\nprevious failed\n")
		v, err := a.Check(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		got, judged := testsOf(v)["old"]
		if !reported {
			if judged {
				t.Fatalf("an existing test nobody reported was judged: %+v", got)
			}
			continue
		}
		if !judged || got.Verdict != contract.INCONCLUSIVE || !strings.Contains(got.Reason, "changed") || v.Verdict == contract.PASS {
			t.Fatalf("%s %+v", v.Verdict, got)
		}
	}
}

// TestJudgeNOPMissingOnBase covers RFC-0010: with tests.nop_base_missing pass, a new test absent on the base and green on
// the candidate is PASS with absent_on_base, an invalid failure on the base (the file loaded and failed on an import or a
// missing member) is PASS with invalid_on_base, and red on the candidate is still FAIL. With the default both are INCONCLUSIVE.
func TestJudgeNOPMissingOnBase(t *testing.T) {
	invalid, _ := classifier([]string{"ImportError"}, nil, nil)
	candidate := mapOf(testCase("a.py::absent", "passed", ""), testCase("a.py::red", "failed", "AssertionError"), testCase("a.py::import", "passed", ""))
	nop := mapOf(testCase("a.py::import", "failed", "ImportError: x"))
	for _, tc := range []struct {
		pass bool
		want map[string]string
	}{
		{true, map[string]string{"a.py::c::absent": "PASS absent", "a.py::c::red": "FAIL", "a.py::c::import": "PASS invalid"}},
		{false, map[string]string{"a.py::c::absent": "INCONCLUSIVE", "a.py::c::red": "FAIL", "a.py::c::import": "INCONCLUSIVE"}},
	} {
		got := map[string]string{}
		for _, r := range judgeNOP(candidate, map[string]junit.Case{}, nil, nop, true, false, tc.pass, invalid, nil) {
			v := r.Verdict
			if r.AbsentOnBase {
				v += " absent"
			}
			if r.InvalidOnBase {
				v += " invalid"
			}
			got[r.Target] = v
		}
		for id, want := range tc.want {
			if got[id] != want {
				t.Errorf("pass=%v %s: %q, want %q (all %v)", tc.pass, id, got[id], want, got)
			}
		}
	}
}

type baselineNewTestsRunner struct {
	*fakeTests
	sawNewOnBase bool
}

func (b *baselineNewTestsRunner) RunTests(ctx context.Context, cfg contract.TestsConfig, command string, env map[string]string, tree string) (engine.TestRun, error) {
	if strings.HasPrefix(command, "baseline") {
		for _, f := range strings.Fields(env["A2DLC_TESTS"]) {
			if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(f))); err != nil {
				b.mu.Lock()
				b.sawNewOnBase = true
				b.mu.Unlock()
				// Like pytest exit 4 on a missing path argument: abort with 0 testcases.
				return engine.TestRun{Exit: 4, JUnit: []byte("<testsuites><testsuite/></testsuites>")}, nil
			}
		}
	}
	return b.fakeTests.RunTests(ctx, cfg, command, env, tree)
}

// TestBaselineOmitsNewTestFilesOnBase verifies that gateBaseline omits newly added test files from $A2DLC_TESTS when
// running baseline_command on the base commit, so a command like `pytest $sel $A2DLC_TESTS` does not abort on base
// and turn preexisting base reds into missing->failed regressions.
func TestBaselineOmitsNewTestFilesOnBase(t *testing.T) {
	const cfg = `{"schema_version":1,"engines":[{"language":"typescript","image":"fake","paths":["src/lib/**"],"budget":{}}],"tests":{"image":"fake","paths":["tests/**"],"source_paths":["src/**"],"command":"nop","baseline_command":"baseline $A2DLC_TESTS","invalid_base_failures":["ImportError"]}}`
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	a, _, dir := newRepo(t)
	runner := &baselineNewTestsRunner{fakeTests: &fakeTests{}}
	a.Runner, a.Tests = &fakeEngine{}, runner
	write(t, dir, ".a2dlc/config.json", cfg)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\n")
	write(t, dir, "tests/preexisting.t", "pre_red failed:AssertionError\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "base")

	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, dir, "tests/new.t", "new_proves uses:added\n")

	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if runner.sawNewOnBase {
		t.Fatal("gateBaseline passed tests/new.t in $A2DLC_TESTS on the base commit")
	}
	if v.Verdict != contract.PASS {
		t.Fatalf("verdict %s, want PASS; tests=%+v", v.Verdict, v.Tests)
	}
	if _, flagged := testsOf(v)["pre_red"]; flagged {
		t.Fatalf("preexisting red test was falsely flagged: %+v", testsOf(v)["pre_red"])
	}
}

type baselineOverlapRunner struct {
	*fakeTests
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *baselineOverlapRunner) RunTests(ctx context.Context, cfg contract.TestsConfig, command string, env map[string]string, tree string) (engine.TestRun, error) {
	if command == "baseline" {
		r.entered <- struct{}{}
		select {
		case <-r.release:
		case <-time.After(3 * time.Second):
			return engine.TestRun{}, errors.New("gateBaseline base and candidate did not overlap concurrently")
		case <-ctx.Done():
			return engine.TestRun{}, ctx.Err()
		}
	}
	return r.fakeTests.RunTests(ctx, cfg, command, env, tree)
}

// TestGateBaselineOverlapsBaseAndCandidateAfterNOP verifies that gateBaseline runs its base and candidate suite runs
// concurrently once a slot is available, while staying within maxTestRuns.
func TestGateBaselineOverlapsBaseAndCandidateAfterNOP(t *testing.T) {
	a, _, tf, dir := gatesRepo(t)
	br := &baselineOverlapRunner{
		fakeTests: tf,
		entered:   make(chan struct{}, 2),
		release:   make(chan struct{}),
	}
	a.Tests = br
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")

	go func() {
		<-br.entered
		<-br.entered
		br.once.Do(func() { close(br.release) })
	}()

	v, err := a.Check(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if v.Verdict != contract.PASS {
		t.Fatalf("verdict %s, want PASS; gates=%+v", v.Verdict, v.TestGates)
	}
	if tf.peak > maxTestRuns {
		t.Fatalf("peak test runs %d exceeded maxTestRuns %d", tf.peak, maxTestRuns)
	}
}

// TestSuiteTreeIgnoresOrchestratorSetupFiles verifies that suiteTree strips all orchestrator setup files
// (roles.json, factory-guard.py, factory-guard-files.json, project-map.md, factory-replay.py, factory-replay.json) so a
// commit with or without setup files shares the same suite() cache entry.
func TestSuiteTreeIgnoresOrchestratorSetupFiles(t *testing.T) {
	t.Setenv("A2DLC_CACHE_DIR", t.TempDir())
	a, _, tf, dir := gatesRepo(t)
	write(t, dir, "src/lib/f.ts", "export const f = 1\nIMPL old\nIMPL added\n")
	write(t, dir, "tests/n.t", "test_added uses:added\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "plain")
	plainSHA := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))

	// named here, not read from suiteIgnoredPaths: a file that drops out of that list has to turn this test red
	for _, f := range []string{".a2dlc/roles.json", ".a2dlc/factory-guard.py", ".a2dlc/factory-guard-files.json",
		".a2dlc/project-map.md", ".a2dlc/factory-replay.py", ".a2dlc/factory-replay.json"} {
		write(t, dir, f, "setup\n")
	}
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "with setup files")
	setupSHA := strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))

	tPlain, err := a.suiteTree(plainSHA)
	if err != nil {
		t.Fatal(err)
	}
	tSetup, err := a.suiteTree(setupSHA)
	if err != nil {
		t.Fatal(err)
	}
	if tPlain != tSetup {
		t.Fatalf("suiteTree differs across setup files: plain=%s setup=%s", tPlain, tSetup)
	}

	in := gateInput{
		cfg:     contract.TestsConfig{Image: "fake"},
		baseSha: plainSHA,
		tree:    setupSHA,
		tests:   []string{"tests/n.t"},
		sources: []string{"src/lib/f.ts"},
	}
	if _, hit, err := a.suite(context.Background(), in, "baseline", setupSHA, "", nil); err != nil || hit {
		t.Fatalf("first suite run: hit=%v err=%v", hit, err)
	}
	before := len(tf.runs)
	if _, hit, err := a.suite(context.Background(), in, "baseline", plainSHA, "", nil); err != nil || !hit {
		t.Fatalf("second suite run on stripped tree: hit=%v err=%v", hit, err)
	}
	if len(tf.runs) != before {
		t.Fatalf("stripped tree re-ran test runner (%d -> %d)", before, len(tf.runs))
	}
}
