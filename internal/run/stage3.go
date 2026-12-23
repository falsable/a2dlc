package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/falsable/a2dlc/internal/app"
	"github.com/falsable/a2dlc/internal/contract"
	"github.com/falsable/a2dlc/internal/verdict"
)

// Stage 3: Tier 0 inner loop (§5) with one Builder (N=1, block 3 of the construction order, ADR 0004). The core
// exports the run's base to a temporary folder outside the repo, which the launcher mounts as /work (copied without
// .git), and launches builder_primary. What counts is the state of /work when each iteration ends, not what the role
// says: the core turns it into a git tree (TreeFromDir, without the gate outputs) and runs Tier 0 on it with the
// engines (operation: tier0: compile, typecheck, lint and the locked probes). If ok, the tree stays as a commit on the
// base (candidate.json and refs/a2dlc/run/<slice>/builder_primary) and Stage 4 judges that commit. If not, the findings
// go to tier0_feedback.json, which the builder sees in the next iteration over the same /work. Once the rounds are
// exhausted (max_inner_iterations: --max-inner, else intent.budget, else MaxInnerDefault; intent.go) the stage
// escalates. With N=2 builder_orthogonal also runs, each with its own /work (n2.go).

// builderInput is what the two builders of a run receive: the same intent, the same S* and the same probes.
type builderInput struct {
	intent, contractJSON json.RawMessage
	probes               []contract.Probe
	rounds               int
	boundary             *contract.Boundary // CB-04: boundary of the intent (boundary.go); nil if it does not declare one
	extra                app.Tier0Extra     // the intent's forbidden imports and side effects, unioned into the Tier 0 policy
	engineLanguage       string             // builder_request.engine_language ("" when not python or typescript: the schema default)
	critical             *bool              // builder_request.critical: the route's track is N=2
}

// buildResult is how a builder's loop ended: with a candidate (candidate) or with the stage state and its reason.
// boundary are the escalations that stop the stage before Tier 0: protected_boundary (CB-04) for a builder that crossed
// the intent's boundary, and dependency_not_allowed (sec-dependency-allowlist) for a dependency outside the allowlist.
type buildResult struct {
	status, reason, artifact string
	candidate                *contract.CandidateEntry
	notes                    []string
	boundary                 []contract.Escalation
	agot                     *exhaustion // CB-02b: the builder spent its rounds (and the tier_up, if there is one)
}

func stageTier0(ctx context.Context, m *Machine) (string, string, string, error) {
	const role = contract.RoleBuilderPrimary
	if _, ok := m.roles.Roles[role]; !ok {
		return m.tier0SinBuilder(ctx)
	}
	// what a previous run of the stage left must not reach its first iteration, and the signatures, the selection and the
	// Saboteur's tests (overlay/) belonged to the old candidates: the overlay is only resumed within a run of Stage 4
	if err := os.RemoveAll(filepath.Join(m.dir, dirOverlay)); err != nil {
		return "", "", "", err
	}
	for _, artifact := range []string{ArtTier0, ArtTier0Orthogonal, ArtCandidate, ArtSignatures, ArtSelection} {
		if err := os.Remove(filepath.Join(m.dir, artifact)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", "", err
		}
	}
	if err := m.removePriorExhaustion(); err != nil {
		return "", "", "", err
	}
	intent, err := m.readObject(ArtIntent)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	contractJSON, err := m.readObject(ArtContract)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	probes, err := m.readProbes()
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	boundary, err := readBoundary(intent)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	extra, err := readTier0Extra(intent)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	route, err := m.readRoute()
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	critical := route.Track == contract.TrackN2
	in := builderInput{intent: intent, contractJSON: contractJSON, probes: probes, rounds: m.maxInner, boundary: boundary, extra: extra,
		engineLanguage: m.engineLanguage(probes), critical: &critical}
	n2, note, err := m.trackN2()
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	if n2 {
		var p, o buildResult
		var errP, errO error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			p, errP = m.build(ctx, role, ArtTier0, in)
		}()
		go func() {
			defer wg.Done()
			o, errO = m.build(ctx, contract.RoleBuilderOrthogonal, ArtTier0Orthogonal, in)
		}()
		wg.Wait()
		if errP != nil {
			return "", "", "", errP
		}
		if errO != nil {
			return "", "", "", errO
		}
		return m.resolveTier0N2(p, o)
	}
	p, err := m.build(ctx, role, ArtTier0, in)
	if err != nil {
		return "", "", "", err
	}
	if len(p.boundary) > 0 {
		return m.escalateBoundary(p)
	}
	if p.candidate == nil {
		if p.agot != nil {
			artifact, err := m.escalateExhausted([]exhaustion{*p.agot})
			if err != nil {
				return "", "", "", err
			}
			return p.status, join(p.reason, note, "escalated "+KindBuilderExhaustion+" in "+artifact), p.artifact, nil
		}
		return p.status, join(append([]string{note}, p.reason)...), p.artifact, nil
	}
	c := p.candidate
	artifact, err := m.writeArtifact(ArtCandidate, contract.Candidate{SchemaVersion: contract.SchemaVersion, Builder: c.Builder,
		Commit: c.Commit, TreeHash: c.TreeHash, Iterations: c.Iterations, Unchecked: c.Unchecked, HeadersMissing: c.HeadersMissing, Tier0Reviewed: c.Tier0Reviewed, Lemmas: c.Lemmas, ReturnedDivergences: c.ReturnedDivergences})
	return contract.StageDone, join(append([]string{note}, p.notes...)...), artifact, err
}

// readIntentProbes reads intent.json if present, decodes Intent, and returns its Probes; nil if there is no intent.
func (m *Machine) readIntentProbes() ([]contract.Probe, error) {
	b, err := os.ReadFile(filepath.Join(m.dir, ArtIntent))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	in, err := decodeIntent(b)
	if err != nil {
		return nil, fmt.Errorf("%s out of contract: %w", ArtIntent, err)
	}
	return in.Probes, nil
}

// mergeProbes appends probes from extra whose ID is not already in base, preserving deterministic order.
func mergeProbes(base, extra []contract.Probe) []contract.Probe {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base))
	out := make([]contract.Probe, 0, len(base)+len(extra))
	for _, p := range base {
		seen[p.ID] = true
		out = append(out, p)
	}
	for _, p := range extra {
		if !seen[p.ID] {
			seen[p.ID] = true
			out = append(out, p)
		}
	}
	return out
}

// readProbes returns the S* probes that Stage 1 left in probes.json merged with any probes declared in intent.json; nil if neither has probes.
func (m *Machine) readProbes() ([]contract.Probe, error) {
	var base []contract.Probe
	b, err := os.ReadFile(filepath.Join(m.dir, ArtProbes))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		var probeFile contract.Probes
		if err := contract.DecodeStrictBytes(b, &probeFile); err != nil {
			return nil, fmt.Errorf("probes.json out of contract (contracts/probes.schema.json): %w", err)
		}
		base = probeFile.Probes
	}
	extra, err := m.readIntentProbes()
	if err != nil {
		return nil, err
	}
	return mergeProbes(base, extra), nil
}

// tier0SinBuilder is Stage 3 when roles.json has no builder_primary: the candidate is already in the working tree. Its
// changes are checked as a builder's are, before Tier 0: the intent's boundary (CB-04) and the dependency allowlist, since
// nobody else reviews them and Tier 0 must not run on a tree that crosses them. If Stage 1 left probes, Tier 0 runs them
// anyway on that tree (measured 2026-10-17: without this, S* said resta(3, 5) == -2, the candidate returned 0 and nobody
// executed it). A red probe is a violation of S* that no role can iterate on, so the stage escalates with the findings in
// tier0.json and the run stops there. Without probes, skipped.
func (m *Machine) tier0SinBuilder(ctx context.Context) (string, string, string, error) {
	const reason = "no builder_primary role in roles.json: the candidate is already in the tree"
	intent, err := m.readObject(ArtIntent)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	boundary, err := readBoundary(intent)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	extra, err := readTier0Extra(intent)
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	tree, err := m.app.Repo.WorktreeTree()
	if err != nil {
		return "", "", "", err
	}
	diffs, err := m.app.Repo.DiffNames(m.baseSha, tree)
	if err != nil {
		return "", "", "", err
	}
	crossed, err := m.reviewBoundary(m.baseSha, tree, diffs, boundary, "")
	if err != nil {
		return "", "", "", err
	}
	deps, _, err := m.reviewDependencies("", tree, diffs)
	if err != nil {
		return "", "", "", err
	}
	if items := append(crossed, deps...); len(items) > 0 {
		var where []string
		for _, e := range items {
			where = append(where, e.Target)
		}
		artifact, err := m.escalate(items)
		if err != nil {
			return "", "", "", err
		}
		return contract.StageEscalated, join(reason, "CB-04 or dependency_not_allowed in the working tree ("+strings.Join(where, ", ")+
			"): without a builder nobody fixes them; see "+ArtEscalations), artifact, nil
	}
	probes, err := m.readProbes()
	if err != nil {
		return contract.StageFailed, err.Error(), "", nil
	}
	if len(probes) == 0 {
		return contract.StageSkipped, reason, "", nil
	}
	res, unreviewed, err := m.app.Tier0With(ctx, m.baseSha, tree, probes, extra)
	if err != nil {
		return contract.StageFailed, "Tier 0 could not run on the working tree: " + err.Error(), "", nil
	}
	artifact, err := m.writeArtifact(ArtTier0, res)
	if err != nil {
		return "", "", "", err
	}
	notes := []string{reason + "; Tier 0 ran the S* probes on it"}
	if len(unreviewed) > 0 {
		notes = append(notes, "Tier 0 did not review: "+strings.Join(unreviewed, ", "))
	}
	if !res.OK {
		var ids []string
		for _, f := range res.Findings {
			ids = append(ids, f.Kind+" "+f.File+": "+f.Message)
		}
		return contract.StageEscalated, join(append(notes, fmt.Sprintf("Tier 0 red in the working tree (%d findings in %s; without a builder nobody fixes them): %s",
			len(res.Findings), ArtTier0, strings.Join(ids, " | ")))...), artifact, nil
	}
	// there were probes and none could run (without file/expr or without engine): nobody executed S* on the tree. It is
	// not done (nothing was reviewed) nor an escalation (there is no builder to fix and no decision to make): skipped with
	// the reason, as without probes; Stage 4 and the Saboteur keep judging the tree.
	if !res.Reviewed {
		return contract.StageSkipped, join(append(notes, noteTier0NotRun(false, unreviewed)+"; the S* probes were left unexecuted on the working tree")...), artifact, nil
	}
	return contract.StageDone, join(notes...), artifact, nil
}

// stage3Timing is where the time of one builder round went. With A2DLC_TIMINGS set it goes to stderr as one JSON line per
// step (prefix "a2dlc-timings "), to measure runs without a field in any contract; unset, nothing is written.
type stage3Timing struct {
	Role           string            `json:"role"`
	Round          int               `json:"round"`
	Started        string            `json:"started,omitempty"` // a step that begins: a run killed inside it still says where it was
	BuilderMs      int64             `json:"builder_ms,omitempty"`
	ReviewMs       int64             `json:"review_ms,omitempty"`
	Tier0Ms        int64             `json:"tier0_ms,omitempty"`
	Tier0          *contract.Timings `json:"tier0,omitempty"`
	LemmasMs       int64             `json:"lemmas_ms,omitempty"`
	DifferentialMs int64             `json:"differential_ms,omitempty"`
}

func (s stage3Timing) log() {
	if os.Getenv("A2DLC_TIMINGS") == "" {
		return
	}
	b, _ := json.Marshal(s)
	fmt.Fprintf(os.Stderr, "a2dlc-timings %s\n", b)
}

// resetTo empties dir and fills it again.
func resetTo(dir string, fill func() error) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return fill()
}

// build runs the builder → Tier 0 loop of a builder with its own /work, freshly exported from the base. tier0Artifact is
// the artifact where its findings remain for the next iteration: each builder has its own, and the policy only lets it
// see its own (policy.go). Rounds are counted per builder (Round, MaxRounds, Iterations of the candidate) and added to
// m.iter, which is what the state records for the stage.
func (m *Machine) build(ctx context.Context, role, tier0Artifact string, in builderInput) (c buildResult, err error) {
	// /work lives outside the repo: inside .a2dlc/run/ each WorktreeTree (hook, check, approve) would rehash an entire copy
	// of the repo. The candidate survives as a commit.
	work, err := os.MkdirTemp("", "a2dlc-work-*")
	if err != nil {
		return buildResult{}, err
	}
	defer os.RemoveAll(work)
	if err := m.app.Repo.Export(m.baseSha, work); err != nil {
		return buildResult{}, err
	}
	// CB-02b: if roles.json declares tier_up, iteration in.rounds+1 is run by that role, with the same /work and the last
	// feedback. A defer labels how that iteration ends: ok (the note), or escalated for any reason (CB-02b).
	var feedback *contract.Tier0Response
	header, err := m.requestHeader(in.intent, in.contractJSON)
	if err != nil {
		return buildResult{status: contract.StageFailed, reason: err.Error()}, nil
	}
	tierUp := m.roles.Roles[role].TierUp
	agent := exhaustion{role: role, rounds: in.rounds}
	extra, inTierUp := 0, false
	if tierUp != nil {
		extra, agent.tierUp = 1, tierUp.Family
	}
	defer func() {
		if err != nil || !inTierUp {
			return
		}
		switch {
		case c.status == contract.StageDone:
			c.notes = append([]string{fmt.Sprintf("CB-02b: builder exhausted after %d rounds; the higher tier (%s) resolved it", agent.rounds, tierUp.Family)}, c.notes...)
		case c.status == contract.StageEscalated && c.agot == nil && len(c.boundary) == 0:
			// a boundary or dependency escalation is a decision for a person, not a builder that ran out of rounds: it stays
			agent.reasonTierUp, agent.last = c.reason, findingsSummary(feedback)
			c = m.exhausted(agent, tier0Artifact)
		}
	}()
	returned := map[string]bool{} // lemma divergences already sent back to this builder (lemmas.go)
	var bestTree string
	var bestFeedback *contract.Tier0Response
	var bestScore, bestRound int
	var roundNotes []string
	ratchetFeedback := func(round int, tree string, next *contract.Tier0Response) error {
		score := demingDefectScore(next)
		if bestTree == "" || score <= bestScore {
			cp := *next
			bestTree, bestFeedback, bestScore, bestRound = tree, &cp, score, round
			feedback = next
			_, err := m.writeArtifact(tier0Artifact, *next)
			return err
		}
		if err := resetTo(work, func() error { return m.app.Repo.Export(bestTree, work) }); err != nil {
			return err
		}
		roundNotes = append(roundNotes, fmt.Sprintf("deming-ratchet: round %d regressed (defect score %d > %d from round %d); restored /work to round %d candidate", round, score, bestScore, bestRound, bestRound))
		feedback = bestFeedback
		_, err := m.writeArtifact(tier0Artifact, *bestFeedback)
		return err
	}
	lastRound := in.rounds + extra
	coverageOnce, coverageSent := false, false
	if cfg, err := m.app.Config(); err == nil && cfg.Tests != nil {
		coverageOnce = cfg.Tests.Tier0Coverage == contract.Tier0CoverageOnce
	}
	var prevFindings []contract.Tier0Finding
	type cachedTier0 struct {
		res        contract.Tier0Response
		unreviewed []string
	}
	tier0Cache := map[string]cachedTier0{}
	key, err := m.keptKey(role, in)
	if err != nil {
		return buildResult{}, err
	}
	kept, err := m.takeKept(role, key, lastRound)
	if err != nil {
		return buildResult{}, err
	}
	firstRound := 1
	if kept != nil {
		if err := resetTo(work, func() error { return m.app.Repo.Export(kept.Tree, work) }); err != nil {
			// the tree is gone from the object store: build afresh
			kept = nil
			if err := resetTo(work, func() error { return m.app.Repo.Export(m.baseSha, work) }); err != nil {
				return buildResult{}, err
			}
		} else {
			firstRound = kept.Round
			roundNotes = append(roundNotes, fmt.Sprintf("round %d was already built when the previous run was cut; its tree is judged without building it again", kept.Round))
		}
	}
	defer func() {
		// a decided round is not kept; a cut or failed stage keeps it for the next run
		if err == nil && c.status != contract.StageFailed {
			m.dropKept(role)
		}
	}()
	for round := firstRound; round <= lastRound; round++ {
		cfg, maxRounds := (*contract.Role)(nil), in.rounds
		if round > in.rounds {
			cfg, maxRounds, inTierUp = tierUp, round, true
		}
		rc := m.roles.Roles[role]
		if cfg != nil {
			rc = *cfg
		}
		if round < lastRound && m.halfStarves(rc) {
			lastRound, maxRounds, agent.rounds = round, round, round
			roundNotes = append(roundNotes, fmt.Sprintf("round %d got all that was left and was the last: half of it was under %.0f%% of max_cost_usd", round, roundFloor*100))
		}
		m.incIter()
		paradigm := m.roles.Roles[role].Paradigm
		if role == contract.RoleBuilderPrimary && m.intent != nil && m.intent.Paradigm != "" {
			paradigm = m.intent.Paradigm
		}
		if cfg != nil && cfg.Paradigm != "" {
			// the tier_up round follows its own role's paradigm: a stronger model is given boundary rules, not the method
			paradigm = cfg.Paradigm
		}
		pl := contract.BuilderRequest{Intent: in.intent, Contract: in.contractJSON, Probes: in.probes, Round: round, MaxRounds: maxRounds, Tier0Feedback: feedback, Header: &header, Boundary: in.boundary,
			EngineLanguage: in.engineLanguage, Paradigm: paradigm, Critical: in.critical}
		roundStart := time.Now()
		rctx := withRoundsLeft(ctx, lastRound-round+1)
		resumed := kept
		kept = nil
		var invocation Invocation
		if resumed == nil {
			if invocation, err = m.invokeRole(rctx, role, cfg, "3", pl, work); err != nil {
				return buildResult{}, err
			}
		}
		timing := stage3Timing{Role: role, Round: round, BuilderMs: time.Since(roundStart).Milliseconds()}
		reviewStart := time.Now()
		var resp contract.BuilderResponse
		noAnswer := ""
		switch {
		case resumed != nil:
			resp, noAnswer = resumed.Response, resumed.NoAnswer
		case invocation.AuthErr != "":
			return buildResult{status: contract.StageFailed, reason: "authentication failed (not retried): " + invocation.AuthErr}, nil
		case invocation.Response == nil:
			// a CLI stopped by its budget mid-edit gives no answer but can leave a candidate: the core judges the tree, not the claim
			noAnswer = fmt.Sprintf("the builder did not give a valid answer in %d attempts", len(invocation.Entries))
		case invocation.Response.Status == contract.RoleRefused:
			return buildResult{status: contract.StageEscalated, reason: "the builder refused: " + invocation.Response.Reason}, nil
		default:
			if err := contract.DecodeStrictBytes(invocation.Response.Payload, &resp); err != nil {
				return buildResult{status: contract.StageFailed, reason: "builder payload out of contract: " + err.Error()}, nil
			}
			if dup := duplicateLemma(resp.Lemmas); dup != "" {
				return buildResult{status: contract.StageFailed, reason: "builder payload out of contract: lemma " + dup + " is declared twice"}, nil
			}
		}
		// the full tree (with the gate outputs the base has committed, like approvals.json) is what gets committed and what
		// says whether the builder touched .a2dlc/; tree_hash is that commit's, without the outputs
		tree, err := m.app.Repo.TreeFromDirComplete(m.baseSha, work)
		if err != nil {
			return buildResult{}, err
		}
		diffs, err := m.app.Repo.DiffNames(m.baseSha, tree)
		if err != nil {
			return buildResult{}, err
		}
		var delGate []string
		for _, d := range diffs {
			if strings.HasPrefix(d, ".a2dlc/") {
				delGate = append(delGate, d)
			}
		}
		// check ignores .a2dlc/ in the diff and reads config and waivers from the working tree, but the commit would carry
		// them and a merge of the candidate would put them into the repo: the gate is not the builder's.
		if len(delGate) > 0 {
			return buildResult{status: contract.StageEscalated, reason: "CB-04: the builder touched " + strings.Join(delGate, ", ") + " in /work: the config, the waivers and the gate signatures are not its own"}, nil
		}
		if len(diffs) == 0 && noAnswer != "" {
			if round < lastRound {
				// a CLI stopped by its round cap before it edited anything: the next round has the rest of the budget
				roundNotes = append(roundNotes, fmt.Sprintf("round %d: %s and left no changes in /work; the next round goes on", round, noAnswer))
				continue
			}
			return buildResult{status: contract.StageFailed, reason: noAnswer}, nil
		}
		if noAnswer != "" {
			roundNotes = append(roundNotes, fmt.Sprintf("round %d: %s; its changes in /work were judged as the round's candidate", round, noAnswer))
		}
		if len(diffs) == 0 {
			return buildResult{status: contract.StageEscalated, reason: fmt.Sprintf("the builder left no changes in /work (round %d)", round)}, nil
		}
		// CB-04 of the intent's boundary: crossing it escalates without Tier 0 or another iteration (boundary.go)
		boundary, err := m.reviewBoundary(m.baseSha, tree, diffs, in.boundary, role)
		if err != nil {
			return buildResult{}, err
		}
		if len(boundary) > 0 {
			var where []string
			for _, e := range boundary {
				where = append(where, e.Target)
			}
			return buildResult{status: contract.StageEscalated, boundary: boundary,
				reason: "CB-04: the builder crossed the intent's boundary in /work (" + strings.Join(where, ", ") + "): raising privileges is a person's decision, who widens the boundary in the intent and relaunches; see " + ArtEscalations}, nil
		}
		// sec-dependency-allowlist: a dependency the candidate adds or changes that the base's allowlist does not name
		// escalates the stage, before Tier 0 and with no waiver: adding it is the owner's signed change to the allowlist
		deps, allowFile, err := m.reviewDependencies(role, tree, diffs)
		if err != nil {
			return buildResult{}, err
		}
		if len(deps) > 0 {
			var where []string
			for _, e := range deps {
				where = append(where, e.Target)
			}
			return buildResult{status: contract.StageEscalated, boundary: deps,
				reason: "dependency_not_allowed: the builder added or changed dependencies that " + allowFile + " does not allow (" + strings.Join(where, ", ") + "); see " + ArtEscalations}, nil
		}
		// the builder's loop is the one place where config.tests is part of Tier 0, over every changed file
		extra := in.extra
		extra.Tests = true
		timing.ReviewMs = time.Since(reviewStart).Milliseconds()
		if resumed == nil {
			if _, err := m.writeArtifact(keptName(role), keptRound{Key: key, Tree: tree, Round: round, Response: resp, NoAnswer: noAnswer}); err != nil {
				return buildResult{}, err
			}
		}
		var res contract.Tier0Response
		var unreviewed []string
		if cached, ok := tier0Cache[tree]; ok {
			res, unreviewed = cached.res, cached.unreviewed
			roundNotes = append(roundNotes, fmt.Sprintf("round %d: tree unchanged (%s); reused Tier 0 result", round, shortSHA(tree)))
			timing.log()
		} else {
			tctx, tier0Timings := app.WithTimings(ctx)
			tier0Start := time.Now()
			stage3Timing{Role: role, Round: round, Started: "tier0"}.log()
			res, unreviewed, err = m.app.Tier0With(tctx, m.baseSha, tree, in.probes, extra)
			timing.Tier0Ms, timing.Tier0 = time.Since(tier0Start).Milliseconds(), tier0Timings()
			timing.log()
			if err != nil {
				// a downed engine is not feedback: sending it to the builder would spend paid rounds on something that is not its own
				return buildResult{status: contract.StageFailed, reason: "Tier 0 could not run: " + err.Error()}, nil
			}
			if cfg, cerr := m.app.Config(); cerr == nil && len(cfg.NoHeaderPaths) > 0 {
				res = filterNoHeaderFindings(res, cfg.NoHeaderPaths)
			}
			tier0Cache[tree] = cachedTier0{res: res, unreviewed: unreviewed}
		}
		if _, err := m.writeArtifact(tier0Artifact, res); err != nil {
			return buildResult{}, err
		}
		// a tool of the engine that did not run (mypy over its timeout, missing) is not the builder's to fix: like a downed
		// engine, it ends the stage instead of spending paid rounds that cannot change it
		if !res.OK && onlyKind(res.Findings, contract.Tier0Tool) {
			return buildResult{status: contract.StageFailed, reason: "Tier 0 could not run: " + findingsSummary(&res)}, nil
		}
		// tests.tier0_coverage once: coverage findings go back one time; after that (or on the last round) a tree whose only
		// findings are coverage is the candidate, and Stage 4's precondition, not the builder's rounds, decides it
		if !res.OK && coverageOnce && onlyCoverage(res.Findings) {
			if coverageSent || round == lastRound {
				roundNotes = append(roundNotes, fmt.Sprintf("tier0_coverage once: round %d left only coverage findings (%s); taken as the candidate for Stage 4 to judge", round, findingsSummary(&res)))
				res.OK = true
			} else {
				coverageSent = true
			}
		}
		if res.OK {
			prevFindings = nil // a round that passed Tier 0 breaks the "same as the previous round" comparison
		} else {
			same := round > 1 && sameFindings(prevFindings, res.Findings)
			prevFindings = res.Findings
			if err := ratchetFeedback(round, tree, &res); err != nil {
				return buildResult{}, err
			}
			// the same findings twice in a row: more normal rounds only burn budget, so go to CB-02b now
			if same && round < in.rounds {
				agent.rounds = round
				agent.stalled = fmt.Sprintf("no progress: round %d returned the same Tier 0 findings as round %d", round, round-1)
				if tierUp == nil {
					agent.last = findingsSummary(feedback)
					return m.exhausted(agent, tier0Artifact), nil
				}
				round = in.rounds // the loop's increment lands on the tier_up round
			}
			continue
		}
		// Tier 0 ok without having run anything (no engine had files or probes) is not a reviewed candidate: what nobody
		// executed is INCONCLUSIVE, never PASS (§5 Stage 3); the stage escalates instead of giving the tree a pass
		if !res.Reviewed {
			return buildResult{status: contract.StageEscalated, reason: noteTier0NotRun(false, unreviewed) + "; nobody reviewed the builder's candidate and the stage does not accept it"}, nil
		}
		// a builder stopped at its cap never said it was done, and a green Tier 0 only says the visible checks hold: while a
		// round is left the tree goes back to it to finish (its session resumes, RFC-0009 R1); the last round's tree is taken as is
		if noAnswer != "" && round < lastRound {
			fb := contract.Tier0Response{SchemaVersion: contract.SchemaVersion, Findings: []contract.Tier0Finding{{Kind: contract.Tier0Unfinished, File: "/work",
				Message: fmt.Sprintf("round %d stopped at its budget before you answered; Tier 0 found nothing on /work, which does not mean the intent is done: finish what the intent asks, with its tests, and answer", round)}}}
			if err := ratchetFeedback(round, tree, &fb); err != nil {
				return buildResult{}, err
			}
			roundNotes = append(roundNotes, fmt.Sprintf("round %d: Tier 0 passed the tree of a builder that did not answer; it went back to finish", round))
			continue
		}
		// lemmas (§5 Stage 2, decision 12; lemmas.go): a refuted postcondition is the builder's, so it goes back as Tier 0
		// feedback and spends the round, and so does a divergence from the base's lemma the first time and while a round is
		// left; the rest is recorded in candidate.json
		lemmasStart := time.Now()
		lem, err := m.checkLemmas(ctx, tree, resp.Lemmas, in.critical != nil && *in.critical, returned, round < lastRound)
		stage3Timing{Role: role, Round: round, LemmasMs: time.Since(lemmasStart).Milliseconds()}.log()
		if err != nil {
			return buildResult{status: contract.StageFailed, reason: "the lemmas could not be checked: " + err.Error()}, nil
		}
		if lem.feedback != nil {
			if err := ratchetFeedback(round, tree, lem.feedback); err != nil {
				return buildResult{}, err
			}
			continue
		}
		// the differential on the accepted tree (divergence.go): a function that now differs from the base goes back once
		divStart := time.Now()
		div, err := m.checkDivergences(ctx, tree, returned, round < lastRound)
		stage3Timing{Role: role, Round: round, DifferentialMs: time.Since(divStart).Milliseconds()}.log()
		if err != nil {
			return buildResult{status: contract.StageFailed, reason: "the differential could not run on the builder's tree: " + err.Error()}, nil
		}
		if div.feedback != nil {
			if err := ratchetFeedback(round, tree, div.feedback); err != nil {
				return buildResult{}, err
			}
			continue
		}
		// @a2dlc headers (§6.3): one declared for another run fails the stage (unless it is the base's own, inherited from an earlier slice); the missing ones go to candidate.json and the reason
		rev, err := reviewHeaders(work, diffs, header, func(rel string) (string, bool) {
			b, err := m.app.Repo.Show(m.baseSha, rel)
			return string(b), err == nil
		})
		if err != nil {
			return buildResult{}, err
		}
		if len(rev.mismatch) > 0 {
			return buildResult{status: contract.StageFailed, reason: strings.Join(rev.mismatch, " | ")}, nil
		}
		commit, err := m.app.Repo.CommitOn(tree, m.baseSha, "a2dlc "+role+" "+m.state.RunID, m.now())
		if err != nil {
			return buildResult{}, err
		}
		m.mu.Lock()
		m.differential = div.answers
		m.mu.Unlock()
		var notes []string
		if len(unreviewed) > 0 {
			notes = append(notes, "Tier 0 did not review: "+strings.Join(unreviewed, ", "))
		}
		notes = append(notes, roundNotes...)
		notes = append(notes, rev.notes...)
		notes = append(notes, lem.notes...)
		notes = append(notes, div.notes...)
		if err := m.app.Repo.UpdateRef("refs/a2dlc/run/"+m.state.SliceID+"/"+role, commit); err != nil {
			notes = append(notes, "the commit "+commit[:10]+" was left without a ref: "+err.Error())
		}
		hash, err := m.app.Repo.CommitTree(commit)
		if err != nil {
			return buildResult{}, err
		}
		reviewed := res.Reviewed
		return buildResult{status: contract.StageDone, notes: notes,
			candidate: &contract.CandidateEntry{Builder: role, Commit: commit, TreeHash: hash, Iterations: round, Unchecked: unreviewed, HeadersMissing: rev.faltan, Tier0Reviewed: &reviewed, Lemmas: lem.recorded, ReturnedDivergences: div.kept}}, nil
	}
	agent.last = findingsSummary(feedback)
	return m.exhausted(agent, tier0Artifact), nil
}

// onlyCoverage says whether findings is non-empty and every finding is a Tier 0 coverage finding.
func onlyCoverage(findings []contract.Tier0Finding) bool {
	return onlyKind(findings, contract.Tier0Coverage)
}

// onlyKind says whether findings is not empty and every finding is of that kind.
func onlyKind(findings []contract.Tier0Finding, kind string) bool {
	for _, f := range findings {
		if f.Kind != kind {
			return false
		}
	}
	return len(findings) > 0
}

// sameFindings says whether two Tier 0 answers carry the same (kind, file, line, message) multiset; a nil line differs from any number.
func sameFindings(a, b []contract.Tier0Finding) bool {
	key := func(f contract.Tier0Finding) string {
		line := "-"
		if f.Line != nil {
			line = strconv.Itoa(*f.Line)
		}
		return strings.Join([]string{f.Kind, f.File, line, f.Message}, "\x00")
	}
	count := map[string]int{}
	for _, f := range a {
		count[key(f)]++
	}
	for _, f := range b {
		count[key(f)]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return true
}

// join joins the non-empty reasons of a stage.
func join(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}

// demingDefectScore computes a deterministic defect severity score for a Tier 0 feedback payload so the Deming Funnel
// ratchet can detect round-to-round regressions (Deming's Funnel Rule 2/3/4 tampering) and restore the lowest-defect
// candidate tree before the next builder round.
func demingDefectScore(fb *contract.Tier0Response) int {
	if fb == nil {
		return 0
	}
	score := 0
	for _, f := range fb.Findings {
		switch f.Kind {
		case contract.Tier0Compile, contract.Tier0Typecheck:
			score += 100
		case contract.Tier0Probe:
			score += 20
		default:
			score += 5
		}
	}
	return score
}

// readTier0Extra reads what the intent adds to the Tier 0 policy: intent.capabilities.forbidden_imports,
// intent.boundary.forbidden_side_effects, and intent.change_kind. A nil intent or one without them adds nothing.
func readTier0Extra(intent json.RawMessage) (app.Tier0Extra, error) {
	var out app.Tier0Extra
	if intent == nil {
		return out, nil
	}
	var in struct {
		Capabilities *contract.Capabilities `json:"capabilities"`
		Boundary     *contract.Boundary     `json:"boundary"`
		ChangeKind   string                 `json:"change_kind"`
	}
	if err := json.Unmarshal(intent, &in); err != nil {
		return out, fmt.Errorf("intent.json does not match the contract: %w", err)
	}
	if in.Capabilities != nil {
		out.ForbiddenImports = in.Capabilities.ForbiddenImports
	}
	if in.Boundary != nil {
		out.ForbiddenSideEffects = in.Boundary.ForbiddenSideEffects
	}
	out.ChangeKind = in.ChangeKind
	return out, nil
}

// engineLanguage is builder_request.engine_language: the language of the only engine the config has, or else the one of
// the engine that covers the probes' files when they all agree. Only python and typescript are named by the schema; any
// other answer, or none, leaves the field to its default (python). The config is read by Tier 0 too, so an unreadable one
// is left to it.
func (m *Machine) engineLanguage(probes []contract.Probe) string {
	cfg, err := m.app.Config()
	if err != nil {
		return ""
	}
	langs := map[string]bool{}
	if len(cfg.Engines) == 1 {
		langs[cfg.Engines[0].Language] = true
	} else {
		var files []string
		for _, p := range probes {
			if f := p.TargetFile(); f != "" {
				files = append(files, f)
			}
		}
		byEngine, _ := verdict.Assign(cfg.Engines, files)
		for i := range byEngine {
			langs[cfg.Engines[i].Language] = true
		}
	}
	if len(langs) != 1 {
		return ""
	}
	for l := range langs {
		if l == "python" || l == "typescript" {
			return l
		}
	}
	return ""
}

// reviewDependencies returns one dependency_not_allowed escalation per dependency that the candidate adds or changes
// outside the base's allowlist (app.DependencyChanges), and the allowlist file the message names (config.supply_chain).
// diffs are the paths the candidate changed; tree is its tree. Unparsed manifests come out as unparsed:<file>.
func (m *Machine) reviewDependencies(role, tree string, diffs []string) ([]contract.Escalation, string, error) {
	allowFile, err := m.app.DepsAllowlistFile()
	if err != nil {
		return nil, "", err
	}
	allow, err := m.app.DepsAllowlist(m.baseSha)
	if err != nil {
		return nil, "", err
	}
	changes, err := m.app.DependencyChanges(m.baseSha, tree, diffs, allow)
	if err != nil {
		return nil, "", err
	}
	var items []contract.Escalation
	for _, c := range changes {
		if c.Allowed {
			continue
		}
		target := c.Ecosystem + ":" + c.Name
		e := itemEscalation("dependency_not_allowed", target,
			"The builder added or changed a dependency that the allowlist does not name. A person adds it to the allowlist (a signed change) or the builder drops it; the builder cannot waive it.",
			"dependency "+target+" is not in "+allowFile)
		e.Builder = role
		items = append(items, e)
	}
	return items, allowFile, nil
}

// readObject reads a JSON artifact of the run, which must be an object; nil if it does not exist.
func (m *Machine) readObject(artifact string) (json.RawMessage, error) {
	b, err := os.ReadFile(filepath.Join(m.dir, artifact))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s is not a JSON object: %v", artifact, err)
	}
	return json.RawMessage(b), nil
}

// candidate is the commit left by Stage 3 if it finished done with candidate.json, or "" (Stage 4 then judges the
// working tree, as check does). With N=2, once Stage 4 has chosen (selection.json), it is the selected one's.
func (m *Machine) candidate() (string, error) {
	c, err := m.readCandidate()
	if err != nil || c == nil {
		return "", err
	}
	return m.selected(c)
}

// readCandidate is candidate.json if Stage 3 finished done with it; nil if not.
func (m *Machine) readCandidate() (*contract.Candidate, error) {
	for _, s := range m.state.Stages {
		if s.ID != "3" || s.Status != contract.StageDone || s.Artifact == nil || s.Artifact.Path != ArtCandidate {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.dir, ArtCandidate))
		if err != nil {
			return nil, err
		}
		var c contract.Candidate
		if err := contract.DecodeStrictBytes(b, &c); err != nil {
			return nil, fmt.Errorf("%s out of contract: %w", ArtCandidate, err)
		}
		return &c, nil
	}
	return nil, nil
}

// Candidate is the commit a finished run delivers: the one Stage 3 left in candidate.json, or the one selection.json chose
// between two builders. Empty when Stage 3 did not finish done. The plan runner (internal/plan) merges it into the base
// of the slices that depend on this one.
func Candidate(a app.App, st contract.RunState) (string, error) {
	m := &Machine{app: a, state: st, dir: filepath.Join(a.Repo.Dir, filepath.FromSlash(pathRun), st.SliceID)}
	return m.candidate()
}

// RunDir is the folder of a slice's run.
func RunDir(a app.App, slice string) string {
	return filepath.Join(a.Repo.Dir, filepath.FromSlash(pathRun), slice)
}
