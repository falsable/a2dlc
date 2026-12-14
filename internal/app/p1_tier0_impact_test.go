package app

import (
	"context"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
)

func TestTier0SelectsAffectedTestsFromImpactMapAndFallsBackSafely(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{
		"schema_version":1,
		"engines":[],
		"tests":{"image":"tests:1","paths":["tests/**"],"command":"nop"}
	}`)
	write(t, dir, ".tests-impact.json", `{"src/a.py":["tests/a.t"],"src/b.py":["tests/b.t"]}`)
	write(t, dir, "src/a.py", "IMPL a\n")
	write(t, dir, "src/b.py", "IMPL b\n")
	write(t, dir, "src/unmapped.py", "IMPL c\n")
	write(t, dir, "tests/a.t", "ta uses:a\n")
	write(t, dir, "tests/b.t", "tb uses:b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")

	candMapped := candidateOf(t, a, map[string]string{"src/a.py": "IMPL a\n# changed\n"})
	ft := &fakeTests{}
	a.Tests = ft
	r, _, err := a.Tier0With(context.Background(), "HEAD", candMapped, nil, Tier0Extra{Tests: true})
	if err != nil || !r.Reviewed {
		t.Fatalf("Tier0With mapped failed: r=%+v err=%v", r, err)
	}
	if len(ft.selected) != 1 || ft.selected[0] != "tests/a.t" {
		t.Fatalf("expected A2DLC_TESTS=tests/a.t, got selected=%+v runs=%+v", ft.selected, ft.runs)
	}

	// Changing an unmapped source falls back cleanly to empty A2DLC_TESTS (full suite selection signal).
	candUnmapped := candidateOf(t, a, map[string]string{"src/unmapped.py": "IMPL c\n# changed\n"})
	cfg, _ := a.Config()
	baseSha, _ := a.Repo.ResolveCommit("HEAD")
	candTree, _ := a.Repo.CommitTree(candUnmapped)
	if sel := a.selectTier0Tests(context.Background(), cfg, baseSha, candTree, []string{"src/unmapped.py"}, func() error { return nil }, nil, nil); sel != nil {
		t.Fatalf("expected nil fallback for unmapped source, got %v", sel)
	}
}

func TestTier0SelectsAffectedTestsFromDepsGraph(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{
		"schema_version":1,
		"engines":[{"language":"python","image":"eng-py:1","paths":["src/**"],"budget":{}}],
		"tests":{"image":"tests:1","paths":["tests/**"],"command":"nop"}
	}`)
	write(t, dir, "src/a.py", "IMPL a\n")
	write(t, dir, "src/b.py", "IMPL b\n")
	write(t, dir, "tests/test_a.t", "ta uses:a\n")
	write(t, dir, "tests/test_b.t", "tb uses:b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")

	dr := &depsFake{fakeEngine: &fakeEngine{}, edges: []contract.DepsEdge{
		{From: "tests/test_a.t", To: "src/a.py"},
		{From: "tests/test_b.t", To: "src/b.py"},
	}}
	a.Runner = dr
	ft := &fakeTests{}
	a.Tests = ft

	cand := candidateOf(t, a, map[string]string{"src/a.py": "IMPL a\n# changed\n"})
	r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, Tier0Extra{Tests: true})
	if err != nil || !r.Reviewed {
		t.Fatalf("Tier0With deps_graph failed: r=%+v err=%v", r, err)
	}
	if len(ft.selected) != 1 || strings.TrimSpace(ft.selected[0]) != "tests/test_a.t" {
		t.Fatalf("expected A2DLC_TESTS=tests/test_a.t from deps_graph, got selected=%+v", ft.selected)
	}
}

func TestTier0SelectsTestsNamedAfterChangedModuleWhenNotImported(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{
		"schema_version":1,
		"engines":[{"language":"python","image":"eng-py:1","paths":["app/**"],"budget":{}}],
		"tests":{"image":"tests:1","paths":["tests/**"],"command":"nop"}
	}`)
	write(t, dir, "app/api/routes/devices.py", "IMPL devices\n")
	write(t, dir, "tests/test_router_wiring.py", "tw uses:devices\n")
	write(t, dir, "tests/test_devices_tool_decision_reasons.py", "td uses:client\n")
	write(t, dir, "tests/test_unrelated.py", "tu uses:other\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")

	// Only test_router_wiring.py imports devices.py directly; test_devices_tool_decision_reasons.py exercises it
	// through an HTTP client fixture and has no import edge in deps_graph.
	dr := &depsFake{fakeEngine: &fakeEngine{}, edges: []contract.DepsEdge{
		{From: "tests/test_router_wiring.py", To: "app/api/routes/devices.py"},
	}}
	a.Runner = dr
	ft := &fakeTests{}
	a.Tests = ft

	cand := candidateOf(t, a, map[string]string{"app/api/routes/devices.py": "IMPL devices\n# changed\n"})
	r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, Tier0Extra{Tests: true})
	if err != nil || !r.Reviewed {
		t.Fatalf("Tier0With failed: r=%+v err=%v", r, err)
	}
	want := "tests/test_devices_tool_decision_reasons.py tests/test_router_wiring.py"
	if len(ft.selected) != 1 || strings.TrimSpace(ft.selected[0]) != want {
		t.Fatalf("expected A2DLC_TESTS=%q, got selected=%+v", want, ft.selected)
	}
}

func TestTier0ImpactFileIncludesAlwaysTests(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{
		"schema_version":1,
		"engines":[],
		"tests":{"image":"tests:1","paths":["tests/**"],"command":"nop"}
	}`)
	write(t, dir, ".tests-impact.json", `{"always":["tests/test_invariants.t"],"by_file":{"src/a.py":["tests/test_a.t"]}}`)
	write(t, dir, "src/a.py", "IMPL a\n")
	write(t, dir, "tests/test_a.t", "ta uses:a\n")
	write(t, dir, "tests/test_invariants.t", "ti uses:a\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")

	cand := candidateOf(t, a, map[string]string{"src/a.py": "IMPL a\n# changed\n"})
	ft := &fakeTests{}
	a.Tests = ft
	r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, Tier0Extra{Tests: true})
	if err != nil || !r.Reviewed {
		t.Fatalf("Tier0With failed: r=%+v err=%v", r, err)
	}
	want := "tests/test_a.t tests/test_invariants.t"
	if len(ft.selected) != 1 || strings.TrimSpace(ft.selected[0]) != want {
		t.Fatalf("expected A2DLC_TESTS=%q, got selected=%+v", want, ft.selected)
	}
}

// factory-5ae: supports {"map":{...}} .tests-impact.json and narrows whole-suite commands that have no selector of their own.
func TestTier0ImpactMapSchemaAndCommandNarrowing(t *testing.T) {
	a, _, dir := newRepo(t)
	write(t, dir, ".a2dlc/config.json", `{
		"schema_version":1,
		"engines":[],
		"tests":{"image":"tests:1","paths":["tests/**"],"command":"python -m pytest -q --junitxml=$A2DLC_JUNIT"}
	}`)
	write(t, dir, ".tests-impact.json", `{"map":{"app/domain/a.py":["tests/test_a.t"],"app/domain/b.py":["tests/test_b.t"]}}`)
	write(t, dir, "app/domain/a.py", "IMPL a\n")
	write(t, dir, "app/domain/b.py", "IMPL b\n")
	write(t, dir, "tests/test_a.t", "ta uses:a\n")
	write(t, dir, "tests/test_b.t", "tb uses:b\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-qm", "init")

	cand := candidateOf(t, a, map[string]string{"app/domain/a.py": "IMPL a\n# edit\n"})
	ft := &fakeTests{}
	a.Tests = ft
	r, _, err := a.Tier0With(context.Background(), "HEAD", cand, nil, Tier0Extra{Tests: true})
	if err != nil || !r.Reviewed {
		t.Fatalf("Tier0With failed: r=%+v err=%v", r, err)
	}
	if len(ft.selected) != 1 || strings.TrimSpace(ft.selected[0]) != "tests/test_a.t" {
		t.Fatalf("expected A2DLC_TESTS=tests/test_a.t, got selected=%+v", ft.selected)
	}
	if len(ft.runs) != 1 || !strings.Contains(ft.runs[0], "tests/test_a.t") {
		t.Fatalf("expected narrowed pytest command to include tests/test_a.t, got runs=%+v", ft.runs)
	}

	// Commands already referencing $A2DLC_TESTS or $A2DLC_CHANGED are never rewritten.
	withSel := "python scripts/select_tests.py $A2DLC_CHANGED"
	if got := narrowTier0Command(withSel, []string{"tests/test_a.py"}); got != withSel {
		t.Fatalf("command with own selector was rewritten: %q", got)
	}
	// Go whole-suite command narrows ./... to unique affected package directories.
	if got := narrowTier0Command("go test -count=1 ./...", []string{"internal/app/foo_test.go", "internal/app/bar_test.go"}); got != "go test -count=1 ./internal/app" {
		t.Fatalf("go test narrowing = %q", got)
	}
}

type depsFake struct {
	*fakeEngine
	edges []contract.DepsEdge
}

func (d *depsFake) Deps(context.Context, contract.EngineConfig, contract.Request, string, string) (contract.DepsResponse, error) {
	return contract.DepsResponse{SchemaVersion: contract.SchemaVersion, Edges: d.edges}, nil
}
