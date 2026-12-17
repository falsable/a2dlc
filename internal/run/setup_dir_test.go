package run

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
)

func TestRunReadsRolesFromRunDirWithoutDirtyingTreeHash(t *testing.T) {
	a, dir := repoLite(t)
	git(t, dir, "checkout", "--", "src/f.py")
	base := git(t, dir, "rev-parse", "HEAD")

	// Writing .a2dlc/run/roles.json leaves WorktreeTree identical to CommitTree(base).
	write(t, dir, pathRunRoles, `{"schema_version":1,"roles":{"builder_primary":{"family":"claude","image":"img-run:1","argv":["sh","run"],"retries":0}}}`)
	wtTree, err := a.Repo.WorktreeTree()
	if err != nil {
		t.Fatal(err)
	}
	baseTree, err := a.Repo.CommitTree(base)
	if err != nil {
		t.Fatal(err)
	}
	if wtTree != baseTree {
		t.Fatalf("WorktreeTree = %s, want base tree %s (.a2dlc/run/roles.json must be excluded)", wtTree, baseTree)
	}

	m := &Machine{app: a}
	if err := m.readRoles(); err != nil {
		t.Fatal(err)
	}
	if got := m.roles.Roles[contract.RoleBuilderPrimary].Image; got != "img-run:1" {
		t.Fatalf("readRoles loaded image %q, want img-run:1", got)
	}

	// .a2dlc/run/roles.json takes precedence over .a2dlc/roles.json when both exist.
	write(t, dir, pathRoles, `{"schema_version":1,"roles":{"builder_primary":{"family":"claude","image":"img-repo:1","argv":["sh","repo"],"retries":0}}}`)
	m2 := &Machine{app: a}
	if err := m2.readRoles(); err != nil {
		t.Fatal(err)
	}
	if got := m2.roles.Roles[contract.RoleBuilderPrimary].Image; got != "img-run:1" {
		t.Fatalf("readRoles precedence got %q, want img-run:1", got)
	}
}

func TestLauncherMountsSetupDirReadOnlyAndReservesEnv(t *testing.T) {
	setupDir := t.TempDir()
	bin, recorded := dockerFake(t)
	r := contract.Role{Family: "claude", Image: "img:1", Argv: []string{"python3", "/setup/guard.py"}}
	_, err := DockerLauncher{Bin: bin}.Launch(context.Background(), r, LaunchSpec{
		Role:     contract.RoleBuilderPrimary,
		Stage:    "3",
		Attempt:  1,
		InDir:    t.TempDir(),
		OutDir:   t.TempDir(),
		WorkDir:  t.TempDir(),
		SetupDir: setupDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	args := readRecordedArgs(t, recorded)
	if !slices.Contains(args, setupDir+":/setup:ro") {
		t.Errorf("missing read-only /setup mount in %v", args)
	}
	if !slices.Contains(args, "A2DLC_SETUP=/setup") {
		t.Errorf("missing A2DLC_SETUP=/setup in %v", args)
	}

	// Without SetupDir, neither /setup mount nor A2DLC_SETUP env is injected.
	bin2, recorded2 := dockerFake(t)
	if _, err := (DockerLauncher{Bin: bin2}).Launch(context.Background(), r, LaunchSpec{
		Role:   "saboteur",
		Stage:  "4",
		InDir:  t.TempDir(),
		OutDir: t.TempDir(),
	}); err != nil {
		t.Fatal(err)
	}
	args2 := readRecordedArgs(t, recorded2)
	if strings.Contains(strings.Join(args2, " "), ":/setup:ro") || strings.Contains(strings.Join(args2, " "), "A2DLC_SETUP") {
		t.Errorf("unexpected /setup mount or A2DLC_SETUP without SetupDir: %v", args2)
	}

	// Roles cannot override A2DLC_SETUP.
	bin3, recorded3 := dockerFake(t)
	_, err = DockerLauncher{Bin: bin3}.Launch(context.Background(), contract.Role{
		Family: "claude", Image: "img:1", Argv: []string{"a"}, Env: map[string]string{"A2DLC_SETUP": "/evil"},
	}, LaunchSpec{Role: "builder_primary", Stage: "3", InDir: t.TempDir(), OutDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "A2DLC_SETUP") {
		t.Fatalf("expected error naming A2DLC_SETUP, got %v", err)
	}
	if _, statErr := os.Stat(recorded3); statErr == nil {
		t.Error("docker ran despite reserved A2DLC_SETUP override")
	}
}

func TestInvokePassesRunSetupDirToBuilderAndKeepsCandidateClean(t *testing.T) {
	a, dir, _ := repoBuilder(t)
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(pathRoles))); err != nil {
		t.Fatal(err)
	}
	base := git(t, dir, "rev-parse", "HEAD")
	write(t, dir, pathRunRoles, `{"schema_version":1,"roles":{"builder_primary":{"family":"claude","image":"img:1","argv":["python3","/setup/guard.py"],"retries":0}}}`)
	write(t, dir, pathRunSetup+"/guard.py", "# orchestrator helper\n")

	var requests []contract.BuilderRequest
	inner := fakeBuilder(t, &requests, func(contract.BuilderRequest) map[string]string {
		return map[string]string{"src/f.py": "def f(x):\n    return x + 1\n"}
	})
	var seenSetupDir string
	var setupInWork error
	launcherFake := &fakeLauncher{script: func(s LaunchSpec) (*contract.RoleResponse, int, bool) {
		seenSetupDir = s.SetupDir
		_, setupInWork = os.Stat(filepath.Join(s.WorkDir, filepath.FromSlash(pathRunSetup+"/guard.py")))
		return inner(s)
	}}

	path := intentFile(t, func(in *contract.Intent) {
		in.SliceID, in.Mode, in.Goal = "flq2-clean", contract.ModeLite, "add 1"
	})
	st, err := Run(context.Background(), a, launcherFake, Options{Slice: "flq2-clean", Intent: path})
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome == nil || *st.Outcome != contract.PASS {
		t.Fatalf("outcome = %v, want PASS (stages: %+v)", st.Outcome, st.Stages)
	}
	if !strings.HasSuffix(filepath.ToSlash(seenSetupDir), "/"+pathRunSetup) {
		t.Fatalf("builder SetupDir = %q, want suffix /%s", seenSetupDir, pathRunSetup)
	}
	if !os.IsNotExist(setupInWork) {
		t.Fatalf("setup file leaked into /work: err=%v", setupInWork)
	}

	cand := git(t, dir, "rev-parse", "refs/a2dlc/run/flq2-clean/builder_primary")
	if parent := git(t, dir, "rev-parse", cand+"^"); parent != base {
		t.Fatalf("candidate parent = %s, want base %s", parent, base)
	}
	diffs, err := a.Repo.DiffNames(base, cand)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(diffs, []string{"src/f.py"}) {
		t.Fatalf("candidate diff = %v, want only [src/f.py]", diffs)
	}

	// Non-directory .a2dlc/run/setup must not be mounted as SetupDir.
	if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(pathRunSetup))); err != nil {
		t.Fatal(err)
	}
	write(t, dir, pathRunSetup, "not-a-directory\n")
	var seenFileSetup string
	launcherFake2 := &fakeLauncher{script: func(s LaunchSpec) (*contract.RoleResponse, int, bool) {
		seenFileSetup = s.SetupDir
		return inner(s)
	}}
	path2 := intentFile(t, func(in *contract.Intent) {
		in.SliceID, in.Mode, in.Goal = "flq2-file", contract.ModeLite, "add 1"
	})
	if _, err := Run(context.Background(), a, launcherFake2, Options{Slice: "flq2-file", Intent: path2}); err != nil {
		t.Fatal(err)
	}
	if seenFileSetup != "" {
		t.Fatalf("non-directory setup path gave SetupDir = %q, want empty", seenFileSetup)
	}
}
