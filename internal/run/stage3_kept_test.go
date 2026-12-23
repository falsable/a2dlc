package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
)

// engineCut is an engine whose Tier 0 breaks (like a docker that went away) while cut is above zero.
type engineCut struct {
	*engineRun
	cut int
}

func (e *engineCut) Tier0(ctx context.Context, c contract.EngineConfig, r contract.Request, base, cand string) (contract.Tier0Response, error) {
	if e.cut > 0 {
		e.cut--
		return contract.Tier0Response{}, errors.New("docker: error during connect")
	}
	return e.engineRun.Tier0(ctx, c, r, base, cand)
}

// A run cut while Tier 0 judged the builder's work judges that same work when it resumes: the round is paid once.
func TestACutTier0DoesNotPayTheRoundTwice(t *testing.T) {
	a, dir, engine := repoBuilder(t)
	a.Runner = &engineCut{engineRun: engine, cut: 1}
	var requests []contract.BuilderRequest
	first := &fakeLauncher{script: fakeBuilder(t, &requests, converge)}
	opts := Options{Slice: "g.v1", MaxInner: 3}
	st, err := Run(context.Background(), a, first, opts)
	if s := byID(st)["3"]; err == nil && s.Status == contract.StageDone {
		t.Fatalf("the first run had to be cut: %+v", s)
	}
	kept := filepath.Join(dir, ".a2dlc/run/g.v1", keptName(contract.RoleBuilderPrimary))
	if _, err := os.Stat(kept); err != nil {
		t.Fatal(err)
	}
	st, err = Run(context.Background(), a, first, opts)
	if s := byID(st)["3"]; err != nil || s.Status != contract.StageDone || !strings.Contains(s.Reason, "already built") {
		t.Fatalf("%v %+v", err, s)
	}
	if len(requests) != 1 {
		t.Fatalf("the builder ran %d times", len(requests))
	}
	if _, err := os.Stat(kept); !os.IsNotExist(err) {
		t.Fatalf("a decided round is not kept: %v", err)
	}
	var c contract.Candidate
	readJSONTest(t, filepath.Join(dir, ".a2dlc/run/g.v1", ArtCandidate), &c)
	if got := git(t, dir, "show", c.Commit+":src/f.py"); !strings.Contains(got, "x * 2") {
		t.Fatalf("the candidate is not the builder's work: %q", got)
	}
}

// The kept round goes on with its number: findings on it start the next round, with the feedback and the work in /work.
func TestAKeptRoundWithFindingsGoesOnWithTheNextRound(t *testing.T) {
	a, _, engine := repoBuilder(t)
	a.Runner = &engineCut{engineRun: engine, cut: 1}
	var requests []contract.BuilderRequest
	l := &fakeLauncher{script: fakeBuilder(t, &requests, func(pl contract.BuilderRequest) map[string]string {
		if pl.Round == 1 {
			return broken(pl)
		}
		return converge(pl)
	})}
	opts := Options{Slice: "g.v1", MaxInner: 3}
	Run(context.Background(), a, l, opts)
	st, err := Run(context.Background(), a, l, opts)
	if s := byID(st)["3"]; err != nil || s.Status != contract.StageDone {
		t.Fatalf("%v %+v", err, s)
	}
	if len(requests) != 2 || requests[1].Round != 2 || requests[1].Tier0Feedback == nil {
		t.Fatalf("%+v", requests)
	}
}

// A tree that is no longer in the object store, another request and a used up round all build afresh.
func TestAKeptRoundThatDoesNotServeBuildsAfresh(t *testing.T) {
	a, dir, engine := repoBuilder(t)
	a.Runner = &engineCut{engineRun: engine, cut: 1}
	var requests []contract.BuilderRequest
	l := &fakeLauncher{script: fakeBuilder(t, &requests, converge)}
	opts := Options{Slice: "g.v1", MaxInner: 3}
	Run(context.Background(), a, l, opts)
	kept := filepath.Join(dir, ".a2dlc/run/g.v1", keptName(contract.RoleBuilderPrimary))
	var k keptRound
	readJSONTest(t, kept, &k)

	m := &Machine{dir: filepath.Dir(kept)}
	for name, change := range map[string]func(*keptRound){
		"another request": func(k *keptRound) { k.Key = "other" },
		"used up":         func(k *keptRound) { k.Uses = maxKeptUses },
		"round over":      func(k *keptRound) { k.Round = 9 },
	} {
		c := k
		change(&c)
		if _, err := m.writeArtifact(keptName(contract.RoleBuilderPrimary), c); err != nil {
			t.Fatal(err)
		}
		if got, err := m.takeKept(contract.RoleBuilderPrimary, k.Key, 3); err != nil || got != nil {
			t.Fatalf("%s: %v %+v", name, err, got)
		}
	}
	k.Tree = strings.Repeat("a", 40)
	if _, err := m.writeArtifact(keptName(contract.RoleBuilderPrimary), k); err != nil {
		t.Fatal(err)
	}
	st, err := Run(context.Background(), a, l, opts)
	if s := byID(st)["3"]; err != nil || s.Status != contract.StageDone || len(requests) != 2 {
		t.Fatalf("%v %+v requests=%d", err, s, len(requests))
	}
}
