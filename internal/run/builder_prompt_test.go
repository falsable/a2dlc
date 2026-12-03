package run

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
)

// renderBuilderPrompt asks roles/adapter.py, the only renderer of the role prompts, for what builder_primary receives
// when its request carries paradigm ("" leaves the key out).
func renderBuilderPrompt(t *testing.T, paradigm string) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		if py, err = exec.LookPath("python"); err != nil {
			t.Skip("python3 is not in PATH: the adapter renders the role prompts")
		}
	}
	const code = `import sys
sys.path.insert(0, sys.argv[1])
import adapter
payload = {"paradigm": sys.argv[2]} if sys.argv[2] else {}
sys.stdout.buffer.write(adapter.instructions({"role": "builder_primary", "stage": "3", "payload": payload}).encode("utf-8"))
`
	roles, err := filepath.Abs(filepath.Join("..", "..", "roles"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-X", "utf8", "-I", "-c", code, roles, paradigm).Output()
	if err != nil {
		t.Fatalf("adapter.instructions: %v %s", err, out)
	}
	return string(out)
}

// Rules that bound the builder (what the oracle needs to judge, what the host forbids) are in every render; the method
// rules (paradigm: write the slice as an explicit state machine) are in the default render and out of paradigm free.
func TestBuilderPromptParadigmFree(t *testing.T) {
	boundary := []string{"mypy --strict", "Postcondition:", "payload.lemmas", "Do not touch `/work/.a2dlc/`", "boundary` declares",
		"Do not create commits", "in a new test file", "@a2dlc:slice_id", "@a2dlc:contract_hash"}
	method := []string{"explicit state machine", "one transition function", "state machine\","}

	free := renderBuilderPrompt(t, "free")
	for _, n := range boundary {
		if !strings.Contains(free, n) {
			t.Errorf("paradigm free lost the boundary rule %q", n)
		}
	}
	for _, n := range method {
		if strings.Contains(free, n) {
			t.Errorf("paradigm free still carries the method guidance %q", n)
		}
	}
	def := renderBuilderPrompt(t, "")
	for _, n := range append(boundary, method...) {
		if !strings.Contains(def, n) {
			t.Errorf("the default render lacks %q", n)
		}
	}
	for name, text := range map[string]string{"free": free, "default": def} {
		if strings.Contains(text, "<!--") || strings.Contains(text, "-->") {
			t.Errorf("the %s render leaks a rule tag", name)
		}
	}
	if strings.Contains(renderBuilderPrompt(t, "functional"), "<!--") || !strings.Contains(renderBuilderPrompt(t, "functional"), "explicit state machine") {
		t.Error("another paradigm keeps the method text, which tells the builder to follow it instead")
	}

	// intent.paradigm is what makes the request carry it, over roles.json
	a, dir, _ := repoBuilder(t)
	write(t, dir, ".a2dlc/roles.json", rolesParadigm)
	path := filepath.Join(t.TempDir(), "intent.json")
	intent := `{"schema_version":1,"slice_id":"free.v1","mode":"lite","goal":"f doubles","invariants":[],"non_goals":[],"criticality":"low",
"paradigm":"free","budget":{"max_cost_usd":null,"max_inner_iterations":5,"max_tier1_adversarial_rounds":2,"max_mutants":null},"critical_paths":[],"acceptance":[]}`
	if err := os.WriteFile(path, []byte(intent), 0o644); err != nil {
		t.Fatal(err)
	}
	var requests []contract.BuilderRequest
	launcherFake := &fakeLauncher{script: fakeBuilder(t, &requests, func(contract.BuilderRequest) map[string]string {
		return map[string]string{"src/f.py": fixed}
	})}
	if _, err := Run(context.Background(), a, launcherFake, Options{Slice: "free.v1", Intent: path}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Fatalf("%d requests", len(requests))
	}
	if requests[0].Paradigm != "free" {
		t.Fatalf("paradigm %q: the intent's must win over roles.json (functional)", requests[0].Paradigm)
	}
}
