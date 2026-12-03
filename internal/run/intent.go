package run

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/falsable/a2dlc/internal/contract"
)

// Slice intent (Stage 0) and the run's budget (CB-03 and the loop limits). A run is for one intent: it is set when the
// run is created, and resuming it with another is an error, just like using another base.

// MaxInnerDefault is the limit of the Tier 0 loop (Stage 3) without --max-inner or intent (protocol §5, Stage 3).
const MaxInnerDefault = 5

// readIntent reads and validates the --intent file; nil without a path.
func readIntent(path string) (*contract.Intent, []byte, error) {
	if path == "" {
		return nil, nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("--intent: %w", err)
	}
	in, err := decodeIntent(b)
	if err != nil {
		return nil, nil, fmt.Errorf("--intent %s does not match the contract: %w", path, err)
	}
	return in, b, nil
}

func decodeIntent(b []byte) (*contract.Intent, error) {
	var in contract.Intent
	if err := contract.DecodeStrictBytes(b, &in); err != nil {
		return nil, err
	}
	if err := in.Validate(); err != nil {
		return nil, err
	}
	return &in, nil
}

// fixIntent decides which intent the machine runs with: the one from --intent (newValue) or the one the run already
// saved. What counts is the hash that Stage 0 recorded; without Stage 0 yet, the intent.json in the folder. The file is
// written by Stage 0, exactly as it arrived.
func (m *Machine) fixIntent(newValue *contract.Intent, newBytes []byte) error {
	var s0 *contract.StageRun
	for i := range m.state.Stages {
		if m.state.Stages[i].ID == "0" {
			s0 = &m.state.Stages[i]
		}
	}
	recorded := ""
	if s0 != nil && s0.Artifact != nil {
		recorded = s0.Artifact.SHA256
	}
	path := filepath.Join(m.dir, ArtIntent)
	fileBytes, err := os.ReadFile(path)
	switch {
	case err == nil:
		onDisk, err := decodeIntent(fileBytes)
		if err != nil {
			return fmt.Errorf("%s does not match the contract: %w", path, err)
		}
		if recorded == "" && s0 != nil && s0.Status == contract.StageSkipped {
			return fmt.Errorf("the run for %s started without an intent and %s appeared; to run it with one, delete %s", m.state.SliceID, path, m.dir)
		}
		if recorded != "" && hashBytes(fileBytes) != recorded {
			return fmt.Errorf("%s changed since Stage 0 recorded it: the run is for an intent; for another, delete %s", path, m.dir)
		}
		if newBytes != nil && hashBytes(newBytes) != hashBytes(fileBytes) {
			return fmt.Errorf("the run for %s is for another intent (%s); for this one, delete %s", m.state.SliceID, path, m.dir)
		}
		m.intent, m.intentBytes = onDisk, fileBytes
	case !errors.Is(err, os.ErrNotExist):
		return err
	case newBytes != nil:
		if recorded != "" && hashBytes(newBytes) != recorded {
			return fmt.Errorf("the run for %s is for another intent (sha %s); for this one, delete %s", m.state.SliceID, recorded, m.dir)
		}
		if recorded == "" && s0 != nil && (s0.Status == contract.StageDone || s0.Status == contract.StageSkipped) {
			return fmt.Errorf("the run for %s started without an intent; to run it with one, delete %s", m.state.SliceID, m.dir)
		}
		m.intent, m.intentBytes = newValue, newBytes
	case recorded != "":
		return fmt.Errorf("%s is missing, which Stage 0 recorded: pass --intent with the same file", path)
	}
	if m.intent == nil {
		return nil
	}
	if m.intent.SliceID != m.state.SliceID {
		return fmt.Errorf("the intent is for slice %q and the run is for %q", m.intent.SliceID, m.state.SliceID)
	}
	if m.intent.Mode != m.state.Mode {
		return fmt.Errorf("the intent is in mode %s and the run is in %s", m.intent.Mode, m.state.Mode)
	}
	return nil
}

// applyBudget resolves the limits: the command line (> 0) wins, then the intent's budget, then the default. max_mutants
// has no flag: the intent's wins, then config.mutation.max_mutants (stage5.go), then the default. It is recalculated on
// every open, since only max_cost_usd stays in state.json. A --max-cost-usd on resume replaces the stored limit: it is
// the remedy CB-03 offers («widen budget»).
func (m *Machine) applyBudget(opts Options, newValue bool) {
	var b *contract.IntentBudget
	if m.intent != nil {
		b = m.intent.Budget
	}
	m.maxRounds, m.maxInner, m.maxMutants = MaxRoundsDefault, MaxInnerDefault, 0
	if b != nil {
		m.maxRounds, m.maxInner = b.MaxTier1AdversarialRounds, b.MaxInnerIterations
		if b.MaxMutants != nil {
			m.maxMutants = *b.MaxMutants // null = not set; the schema and Validate require >= 1 if it is not null
		}
	}
	if opts.MaxRounds > 0 {
		m.maxRounds = opts.MaxRounds
	}
	if opts.MaxInner > 0 {
		m.maxInner = opts.MaxInner
	}
	m.maxSpec = opts.MaxSpecRounds // Stage 1 sets MaxSpecRoundsDefault if it stays at 0; the intent does not set it

	switch {
	case opts.MaxCostUSD > 0:
		c := opts.MaxCostUSD
		m.state.Budget.MaxCostUSD = &c
	case newValue && b != nil && b.MaxCostUSD != nil:
		c := *b.MaxCostUSD
		m.state.Budget.MaxCostUSD = &c
	}
}

// errCB03 is returned by Invoke when the cost already exceeded the limit before launch. A stage propagates it as is (or
// wrapped with %w) and runStage turns it into an escalation with the exceeded reason.
var errCB03 = errors.New("CB-03: budget exhausted")

// exceeded is CB-03: the reported cost or the reported tokens exceed their limit, and the reason names the one that tripped
// first (cost, then tokens). Returns "" if there is no limit or none was exceeded. A cap of null in the intent is no cap.
func (m *Machine) exceeded() string {
	m.mu.Lock()
	b := m.state.Budget
	m.mu.Unlock()
	if b.MaxCostUSD != nil && b.SpentUSD > *b.MaxCostUSD {
		return fmt.Sprintf("CB-03: cost %.4f USD exceeds max_cost_usd %.4f", b.SpentUSD, *b.MaxCostUSD)
	}
	if max := m.maxTokens(); max != nil && b.SpentTokens != nil && *b.SpentTokens > *max {
		return fmt.Sprintf("CB-03: %d tokens exceed budget.max_tokens %d", *b.SpentTokens, *max)
	}
	return ""
}

// RemainingUSD is the placeholder a value of roles.<role>.env may carry. The core replaces it at each launch with the USD
// left under max_cost_usd, so the role's own hard cap (the CLI's --max-budget-usd, the adapter's A2DLC_BUDGET_USD) shrinks
// as the run spends. CB-03 only stops between launches: without this a launch that starts just under the cap may spend
// its whole own cap again.
const RemainingUSD = "{remaining_usd}"

// RoundUSD is half of RemainingUSD while more Stage 3 builder rounds follow (the tier_up round included) and all of it in the
// last round, so one launch cannot spend what the feedback rounds need and the first round still has room to read the repo
// (an even split gave a first round USD 0.20 of 1, spent reading); a round whose half would be under roundFloor is the last
// and gets all of it (halfStarves); outside Stage 3's loop it equals RemainingUSD.
const RoundUSD = "{round_usd}"

// roundFloor is the least share of max_cost_usd a Stage 3 round gets while more rounds follow.
// shortcut: a fixed quarter, from PREREG-entropos-F2 (resumed rounds of USD 0.06 of 1 bought one turn each); derive it from
// the session's last round when a measurement asks for it.
const roundFloor = 0.25

// halfStarves says whether r uses RoundUSD and half of what is left is under roundFloor of max_cost_usd: Stage 3 then makes
// this round the last, so it gets all of it instead of leaving later rounds too little to act.
func (m *Machine) halfStarves(r contract.Role) bool {
	uses := false
	for _, v := range r.Env {
		uses = uses || strings.Contains(v, RoundUSD)
	}
	m.mu.Lock()
	b := m.state.Budget
	m.mu.Unlock()
	return uses && b.MaxCostUSD != nil && (*b.MaxCostUSD-b.SpentUSD)/2 < roundFloor**b.MaxCostUSD
}

type roundsLeftKey struct{}

func withRoundsLeft(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, roundsLeftKey{}, n)
}

func roundsLeftFrom(ctx context.Context, fallback int) int {
	if v, ok := ctx.Value(roundsLeftKey{}).(int); ok {
		return v
	}
	return fallback
}

// launchShares is what a launch gets under max_cost_usd, read once so the env and the builder's request.json carry the same
// values even while another builder spends in parallel. capped is false when the run has no max_cost_usd.
type launchShares struct {
	capped       bool
	left, round  float64
	limit, spent float64
}

// shares reads the run's budget for a launch: left is what is left under max_cost_usd, round its half while more rounds follow.
func (m *Machine) shares(ctx context.Context) launchShares {
	m.mu.Lock()
	b := m.state.Budget
	rl := roundsLeftFrom(ctx, m.roundsLeft)
	m.mu.Unlock()
	if b.MaxCostUSD == nil {
		return launchShares{}
	}
	s := launchShares{capped: true, limit: *b.MaxCostUSD, spent: b.SpentUSD, left: *b.MaxCostUSD - b.SpentUSD}
	s.round = s.left
	if rl > 1 {
		s.round = s.left / 2
	}
	return s
}

// usd4 is a USD amount as the env carries it: four decimals.
func usd4(v float64) string { return strconv.FormatFloat(v, 'f', 4, 64) }

// builderBudget is request.budget of a builder launch: the shares as the env spells them (four decimals) and, when the
// intent declares budget.deadline_unix, the seconds left at now. Nil when neither exists.
func (m *Machine) builderBudget(s launchShares, now time.Time) *contract.BuilderBudget {
	var b contract.BuilderBudget
	if s.capped {
		round, _ := strconv.ParseFloat(usd4(s.round), 64)
		left, _ := strconv.ParseFloat(usd4(math.Max(s.left, 0)), 64)
		b.RoundUSD, b.RemainingUSD = &round, &left
	}
	if m.intent != nil && m.intent.Budget != nil && m.intent.Budget.DeadlineUnix != nil {
		secs := max(*m.intent.Budget.DeadlineUnix-now.Unix(), 0)
		b.SecondsLeft = &secs
	}
	if b == (contract.BuilderBudget{}) {
		return nil
	}
	return &b
}

// withRemaining returns r with RemainingUSD and RoundUSD replaced in its env values. A role that uses either needs a cost cap
// in the run and something left under it.
func (m *Machine) withRemaining(role string, r contract.Role) (contract.Role, error) {
	return withShares(role, r, m.shares(context.Background()))
}

func withShares(role string, r contract.Role, s launchShares) (contract.Role, error) {
	uses := false
	for _, v := range r.Env {
		uses = uses || strings.Contains(v, RemainingUSD) || strings.Contains(v, RoundUSD)
	}
	if !uses {
		return r, nil
	}
	if !s.capped {
		return r, fmt.Errorf("roles.%s.env uses %s or %s and the run has no max_cost_usd", role, RemainingUSD, RoundUSD)
	}
	if s.left < 0.0001 {
		return r, fmt.Errorf("roles.%s: %.4f USD spent of max_cost_usd %.4f, nothing left for another launch", role, s.spent, s.limit)
	}
	env := make(map[string]string, len(r.Env))
	for k, v := range r.Env {
		v = strings.ReplaceAll(v, RemainingUSD, usd4(s.left))
		env[k] = strings.ReplaceAll(v, RoundUSD, usd4(s.round))
	}
	r.Env = env
	return r, nil
}

// maxTokens is the intent's budget.max_tokens, nil without an intent or without a cap.
func (m *Machine) maxTokens() *int {
	if m.intent == nil || m.intent.Budget == nil {
		return nil
	}
	return m.intent.Budget.MaxTokens
}
