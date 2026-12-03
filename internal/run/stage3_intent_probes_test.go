package run

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/app"
	"github.com/falsable/a2dlc/internal/contract"
	"github.com/falsable/a2dlc/internal/engine"
)

type engineIntentProbes struct {
	engineRun
	tier0Probes [][]contract.Probe
	stage4Calls int
}

func (f *engineIntentProbes) Run(ctx context.Context, cfg contract.EngineConfig, req contract.Request, baseDir, candDir string) (contract.Response, error) {
	if !app.DivergenceProbe(ctx) {
		f.mu.Lock()
		f.stage4Calls++
		f.mu.Unlock()
	}
	return f.engineRun.Run(ctx, cfg, req, baseDir, candDir)
}

func (f *engineIntentProbes) Tier0(_ context.Context, _ contract.EngineConfig, req contract.Request, _, candDir string) (contract.Tier0Response, error) {
	f.mu.Lock()
	f.tier0++
	f.mu.Unlock()
	var b contract.Tier0Budget
	if err := json.Unmarshal(req.Budget, &b); err != nil {
		return contract.Tier0Response{}, err
	}
	f.mu.Lock()
	f.tier0Probes = append(f.tier0Probes, b.Probes)
	f.mu.Unlock()

	r := contract.Tier0Response{SchemaVersion: contract.SchemaVersion, Findings: []contract.Tier0Finding{}}
	for _, p := range b.Probes {
		src, _ := os.ReadFile(filepath.Join(candDir, p.TargetFile()))
		if strings.Contains(string(src), "x * 3") {
			r.Findings = append(r.Findings, contract.Tier0Finding{
				Kind:    contract.Tier0Probe,
				File:    p.TargetFile(),
				Message: p.ID + ": " + p.Description + " failed",
			})
		}
	}
	r.OK = len(r.Findings) == 0
	return r, engine.ValidateTier0(req, r)
}

// TestEscalationProposalToIntentProbesRejectsFaultyCandidateInTier0 verifies the full feedback loop:
//  1. Run N behavior_divergence escalation -> ProposeFromEscalations emits an executable Probe with Target & File.
//  2. Placing that probe in intent.probes of Run N+1 (--mode lite) routes it into Stage 3 Tier 0 and rejects a faulty
//     candidate deterministically before Stage 4, while recording /in/intent.json in the ledger.
//  3. Stage 1 closeContract merges intent.probes into probes.json without overwriting S* probes or mutating contract.json.
func TestEscalationProposalToIntentProbesRejectsFaultyCandidateInTier0(t *testing.T) {
	a, dir, _ := repoBuilder(t)

	// 1. Run N escalation -> ProposeFromEscalations
	escs := contract.Escalations{
		SchemaVersion: contract.SchemaVersion,
		TreeHash:      "git-tree:" + strings.Repeat("a", 40),
		CreatedAt:     "2026-12-01T10:00:00Z",
		Items: []contract.Escalation{{
			ID:      "esc-0123456789ab",
			Kind:    "behavior_divergence",
			Target:  "src/f.py::f",
			Summary: "behavior divergence on x=3",
			Evidence: contract.Evidence{
				Message:        "f(x=3) diverged",
				Counterexample: &contract.Counterexample{Args: "x=3", Old: "6", New: "9"},
			},
			ResolveWith: []string{},
			ClusterID:   contract.ClusterID("behavior_divergence", "src/f.py::f"),
		}},
	}
	escBytes, err := json.Marshal(escs)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, ".a2dlc/run/run-n/escalations.json", string(escBytes))

	proposals, err := a.ProposeFromEscalations(a.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(proposals.Proposals) != 1 {
		t.Fatalf("expected 1 proposal, got %+v", proposals)
	}
	prop := proposals.Proposals[0]
	if !prop.Probe.Executable() || prop.Probe.Target == nil || *prop.Probe.Target != "src/f.py::f" ||
		prop.Probe.File == nil || *prop.Probe.File != "src/f.py" || prop.Probe.Input != "x=3" || prop.Probe.Expected != "6" {
		t.Fatalf("unexpected proposal probe: %+v", prop.Probe)
	}

	// 2a. Run N+1 (--mode lite): faulty candidate is rejected by Tier 0 BEFORE Stage 4.
	intentPath := intentFile(t, func(in *contract.Intent) {
		in.SliceID = "run-n-plus-1"
		in.Mode = contract.ModeLite
		in.Goal = "preserve f(3)==6"
		in.Budget.MaxInnerIterations = 1
		in.Probes = []contract.Probe{prop.Probe}
	})
	wantIntentBytes, err := os.ReadFile(intentPath)
	if err != nil {
		t.Fatal(err)
	}

	eng := &engineIntentProbes{}
	a.Runner = eng
	var requests []contract.BuilderRequest
	launcherFail := &fakeLauncher{script: fakeBuilder(t, &requests, func(contract.BuilderRequest) map[string]string {
		return map[string]string{"src/f.py": "def f(x):\n    return x * 3\n"}
	})}

	st, err := Run(context.Background(), a, launcherFail, Options{Slice: "run-n-plus-1", Mode: contract.ModeLite, Intent: intentPath})
	if err != nil {
		t.Fatal(err)
	}
	if eng.tier0 != 1 || len(eng.tier0Probes) != 1 || len(eng.tier0Probes[0]) != 1 || eng.tier0Probes[0][0].ID != prop.Probe.ID {
		t.Fatalf("Tier 0 did not receive intent probe: tier0=%d probes=%+v", eng.tier0, eng.tier0Probes)
	}
	if eng.stage4Calls != 0 {
		t.Fatalf("Stage 4 ran %d times on a candidate rejected by Tier 0", eng.stage4Calls)
	}
	s3, s4 := st.Stages[5], st.Stages[6]
	if s3.Status != contract.StageEscalated || s4.Status != contract.StagePending || st.Outcome == nil || *st.Outcome != "escalated" {
		t.Fatalf("expected Stage 3 escalated and Stage 4 pending, got s3=%+v s4=%+v outcome=%v", s3, s4, st.Outcome)
	}
	var tier0Res contract.Tier0Response
	readJSONTest(t, filepath.Join(dir, ".a2dlc/run/run-n-plus-1", ArtTier0), &tier0Res)
	if tier0Res.OK || len(tier0Res.Findings) != 1 || tier0Res.Findings[0].Kind != contract.Tier0Probe || tier0Res.Findings[0].File != "src/f.py" {
		t.Fatalf("unexpected tier0.json: %+v", tier0Res)
	}

	var lg contract.RunLedger
	readJSONTest(t, filepath.Join(dir, ".a2dlc/run/run-n-plus-1", "ledger.json"), &lg)
	if len(lg.Entries) != 1 {
		t.Fatalf("expected 1 ledger entry, got %d", len(lg.Entries))
	}
	wantHash := hashBytes(wantIntentBytes)
	foundIntent := false
	for _, in := range lg.Entries[0].Inputs {
		if in.Path == "/in/intent.json" {
			foundIntent = true
			if in.SHA256 != wantHash {
				t.Fatalf("ledger /in/intent.json hash=%s, want %s", in.SHA256, wantHash)
			}
		}
	}
	if !foundIntent {
		t.Fatalf("ledger entry missing /in/intent.json: %+v", lg.Entries[0].Inputs)
	}

	// 2b. With 2 inner rounds, round 1 fails Tier 0 and passes feedback to round 2, which fixes it and proceeds to Stage 4.
	intentFixedPath := intentFile(t, func(in *contract.Intent) {
		in.SliceID = "run-n-plus-1-fix"
		in.Mode = contract.ModeLite
		in.Goal = "preserve f(3)==6"
		in.Budget.MaxInnerIterations = 2
		in.Probes = []contract.Probe{prop.Probe}
	})
	eng2 := &engineIntentProbes{}
	a.Runner = eng2
	var reqs2 []contract.BuilderRequest
	launcherFix := &fakeLauncher{script: fakeBuilder(t, &reqs2, func(pl contract.BuilderRequest) map[string]string {
		if pl.Tier0Feedback == nil {
			return map[string]string{"src/f.py": "def f(x):\n    return x * 3\n"}
		}
		return map[string]string{"src/f.py": "def f(x):\n    return x * 2\n"}
	})}
	st2, err := Run(context.Background(), a, launcherFix, Options{Slice: "run-n-plus-1-fix", Mode: contract.ModeLite, Intent: intentFixedPath})
	if err != nil {
		t.Fatal(err)
	}
	if st2.Stages[5].Status != contract.StageDone || st2.Stages[5].Iterations != 2 || eng2.stage4Calls != 1 {
		t.Fatalf("expected Stage 3 done in 2 iterations and 1 Stage 4 call, got s3=%+v stage4Calls=%d", st2.Stages[5], eng2.stage4Calls)
	}

	// 3. Stage 1 closeContract merge: S* probes + intent.probes are merged deterministically into probes.json (dedup by ID)
	// while contract.json preserves only S*'s probes.
	aSpec, launcherSpec, optsSpec, specRunDir := prepareGreenfield(t, "calc.media.v1")
	specIntent := intentFile(t, func(in *contract.Intent) {
		in.SliceID = "calc.media.v1"
		in.Mode = contract.ModeGreenfield
		in.Goal = "arithmetic mean"
		in.Invariants = []string{"there is no mean of nothing"}
		in.Probes = []contract.Probe{
			{ID: "BP-01", Description: "duplicate id ignored", Input: "x=9", Expected: "99", Kind: "example", Target: prop.Probe.Target},
			prop.Probe,
		}
	})
	optsSpec.Intent = specIntent
	launcherSpec.script = scriptSpec(t, 1)
	stSpec, err := Run(context.Background(), aSpec, launcherSpec, optsSpec)
	if err != nil {
		t.Fatal(err)
	}
	if stSpec.Stages[2].Status != contract.StageDone {
		t.Fatalf("Stage 1 did not finish done: %+v", stSpec.Stages[2])
	}
	var mergedProbes contract.Probes
	readJSONTest(t, filepath.Join(specRunDir, ArtProbes), &mergedProbes)
	contractHash, err := HashFile(filepath.Join(specRunDir, ArtContract))
	if err != nil {
		t.Fatal(err)
	}
	if mergedProbes.ContractHash != contractHash {
		t.Fatalf("probes.json contract_hash=%s != contract.json hash=%s", mergedProbes.ContractHash, contractHash)
	}
	if len(mergedProbes.Probes) != 2 || mergedProbes.Probes[0].ID != "BP-01" || mergedProbes.Probes[0].Expected != "2.5" || mergedProbes.Probes[1].ID != "ESC-1" {
		t.Fatalf("unexpected merged probes in probes.json: %+v", mergedProbes.Probes)
	}
	var sStar contract.SliceContract
	readJSONTest(t, filepath.Join(specRunDir, ArtContract), &sStar)
	if len(sStar.Probes) != 1 || sStar.Probes[0].ID != "BP-01" {
		t.Fatalf("contract.json probes should remain S*-only, got: %+v", sStar.Probes)
	}
}
