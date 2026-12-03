package run

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/falsable/a2dlc/internal/contract"
)

// hashLauncher also records the hash of the request.json each launch finds in /in, which is the file the role reads.
type hashLauncher struct {
	*envLauncher
	requestSHA []string
}

func (l *hashLauncher) Launch(ctx context.Context, r contract.Role, s LaunchSpec) (LaunchResult, error) {
	b, err := os.ReadFile(filepath.Join(s.InDir, "request.json"))
	if err != nil {
		return LaunchResult{}, err
	}
	l.requestSHA = append(l.requestSHA, hashBytes(b))
	return l.envLauncher.Launch(ctx, r, s)
}

// a2dlc-tcd1: each builder round's request.json carries payload.budget with the same round_usd and remaining_usd the core puts
// in the env of that launch, seconds_left when the intent declares budget.deadline_unix, and the ledger records the hash of that
// very file, not of a copy.
func TestBuilderRequestCarriesBudget(t *testing.T) {
	cost := goldenCost(t)
	run := func(t *testing.T, slice string, opts Options, deadline *int64) (*hashLauncher, []contract.BuilderRequest, contract.RunLedger) {
		t.Helper()
		a, dir, _ := repoBuilder(t)
		env := `,"env":{"A2DLC_LLM_CMD":"{round_usd} {remaining_usd}"}`
		if opts.MaxCostUSD == 0 {
			env = "" // a role whose env uses the placeholders needs a cost cap
		}
		write(t, dir, ".a2dlc/roles.json", `{"schema_version":1,"roles":{"builder_primary":{"family":"claude","image":"img:1","argv":["sh","x"],"retries":0`+env+`}}}`)
		var requests []contract.BuilderRequest
		launcher := &hashLauncher{envLauncher: &envLauncher{fakeLauncher: &fakeLauncher{script: costed(fakeBuilder(t, &requests, broken), cost)}}}
		opts.Slice = slice
		opts.Intent = intentFile(t, func(in *contract.Intent) {
			in.SliceID, in.Mode, in.Goal = slice, contract.ModeLite, "f doubles"
			in.Budget.DeadlineUnix = deadline
		})
		if _, err := Run(context.Background(), a, launcher, opts); err != nil {
			t.Fatal(err)
		}
		return launcher, requests, ledgerOf(t, filepath.Join(dir, ".a2dlc/run", slice))
	}

	t.Run("round_usd and remaining_usd equal the env of the launch, and the ledger hashes the file the role read", func(t *testing.T) {
		l, requests, lg := run(t, "tcd1.usd", Options{MaxInner: 3, MaxCostUSD: 0.3}, nil)
		if len(requests) != 3 || len(l.envs) != 3 || len(lg.Entries) != 3 {
			t.Fatalf("%d requests, %d launches, %d ledger entries; wanted 3", len(requests), len(l.envs), len(lg.Entries))
		}
		for i, rq := range requests {
			b := rq.Budget
			if b == nil || b.RoundUSD == nil || b.RemainingUSD == nil || b.SecondsLeft != nil {
				t.Fatalf("round %d: budget %+v; wanted round_usd and remaining_usd and no seconds_left", i+1, b)
			}
			if got, want := fmt.Sprintf("%s %s", usd4(*b.RoundUSD), usd4(*b.RemainingUSD)), l.envs[i]["A2DLC_LLM_CMD"]; got != want {
				t.Fatalf("round %d: request.json says %q, the env got %q", i+1, got, want)
			}
			var sha string
			for _, in := range lg.Entries[i].Inputs {
				if in.Path == "/in/request.json" {
					sha = in.SHA256
				}
			}
			if sha == "" || sha != l.requestSHA[i] {
				t.Fatalf("round %d: the ledger hashes %q, the role read %q", i+1, sha, l.requestSHA[i])
			}
		}
		if first := *requests[0].Budget; *first.RoundUSD != 0.15 || *first.RemainingUSD != 0.3 {
			t.Fatalf("first round: %+v; wanted half of 0.30 and 0.30", first)
		}
	})

	t.Run("budget.deadline_unix adds seconds_left from the launch", func(t *testing.T) {
		deadline := time.Date(2026, 10, 17, 13, 0, 0, 0, time.UTC).Unix() // an hour after the test clock's start (run_test.go)
		_, requests, _ := run(t, "tcd1.deadline", Options{MaxInner: 2, MaxCostUSD: 0.3}, &deadline)
		prev := int64(3600)
		for i, rq := range requests {
			b := rq.Budget
			if b == nil || b.SecondsLeft == nil || *b.SecondsLeft <= 0 || *b.SecondsLeft >= prev {
				t.Fatalf("round %d: budget %+v; wanted seconds_left below the previous %d", i+1, b, prev)
			}
			prev = *b.SecondsLeft
		}
	})

	t.Run("a deadline in the past is 0 seconds left, and a run with no cost cap still gets seconds_left", func(t *testing.T) {
		deadline := int64(1)
		_, requests, _ := run(t, "tcd1.past", Options{MaxInner: 2}, &deadline)
		for i, rq := range requests {
			if b := rq.Budget; b == nil || b.SecondsLeft == nil || *b.SecondsLeft != 0 || b.RoundUSD != nil || b.RemainingUSD != nil {
				t.Fatalf("round %d: budget %+v; wanted only seconds_left 0", i+1, b)
			}
		}
	})

	t.Run("no cost cap and no deadline: no budget", func(t *testing.T) {
		_, requests, _ := run(t, "tcd1.none", Options{MaxInner: 2}, nil)
		if len(requests) == 0 {
			t.Fatal("no builder request")
		}
		for i, rq := range requests {
			if rq.Budget != nil {
				t.Fatalf("round %d: budget %+v; wanted none", i+1, rq.Budget)
			}
		}
	})
}

// A deadline below 1 is not a Unix second the schema accepts.
func TestIntentDeadlineMustBePositive(t *testing.T) {
	zero := int64(0)
	in := v34Intent(func(in *contract.Intent) { in.Budget.DeadlineUnix = &zero })
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "deadline_unix") {
		t.Fatalf("deadline_unix 0: %v", err)
	}
	ok := int64(1798761600)
	in = v34Intent(func(in *contract.Intent) { in.Budget.DeadlineUnix = &ok })
	if err := in.Validate(); err != nil {
		t.Fatalf("deadline_unix %d: %v", ok, err)
	}
}
