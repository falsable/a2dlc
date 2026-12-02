package run

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
)

func TestInvokeDoesNotRetryAuthError(t *testing.T) {
	a, dir, _ := repoBuilder(t)
	write(t, dir, ".a2dlc/roles.json", `{"schema_version":1,"roles":{"builder_primary":{"family":"claude","image":"img:1","argv":["sh","x"],"retries":2}}}`)

	launcherFake := &fakeLauncher{
		script: func(s LaunchSpec) (*contract.RoleResponse, int, bool) {
			var req contract.RoleRequest
			b, err := os.ReadFile(filepath.Join(s.InDir, "request.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := contract.DecodeStrictBytes(b, &req); err != nil {
				t.Fatal(err)
			}
			return &contract.RoleResponse{
				SchemaVersion: 1,
				RunID:         req.RunID,
				Role:          s.Role,
				Stage:         s.Stage,
				Attempt:       s.Attempt,
				Status:        contract.RoleError,
				Reason:        "HTTP 401 authentication_failed: Not logged in",
				Cost:          &contract.Cost{USD: 0},
				Payload:       []byte("{}"),
			}, 1, false
		},
	}

	m, err := open(a, launcherFake, Options{Slice: "auth-retry", Mode: contract.ModeLite})
	if err != nil {
		t.Fatal(err)
	}

	work := filepath.Join(dir, ".a2dlc/run/auth-retry/work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	inv, err := m.Invoke(context.Background(), contract.RoleBuilderPrimary, "3", contract.BuilderRequest{Round: 1, MaxRounds: 1}, work)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Entries) != 1 || len(launcherFake.seen) != 1 {
		t.Fatalf("expected 1 launch without retries, got entries=%d seen=%d", len(inv.Entries), len(launcherFake.seen))
	}
	if inv.AuthErr == "" || !strings.Contains(inv.AuthErr, "authentication_failed") {
		t.Fatalf("expected AuthErr to be populated, got %q", inv.AuthErr)
	}
}

func TestStage3StopsOnFirstAuthErrorWithoutNextRoundsOrTierUp(t *testing.T) {
	a, dir, _ := repoBuilder(t)
	write(t, dir, ".a2dlc/roles.json", `{"schema_version":1,"roles":{"builder_primary":{"family":"claude","image":"img:1","argv":["sh","x"],"retries":2,
 "tier_up":{"family":"gemini","image":"img:2","argv":["sh","y"],"retries":1}}}}`)

	launcherFake := &fakeLauncher{
		script: func(s LaunchSpec) (*contract.RoleResponse, int, bool) {
			var req contract.RoleRequest
			b, err := os.ReadFile(filepath.Join(s.InDir, "request.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := contract.DecodeStrictBytes(b, &req); err != nil {
				t.Fatal(err)
			}
			return &contract.RoleResponse{
				SchemaVersion: 1,
				RunID:         req.RunID,
				Role:          s.Role,
				Stage:         s.Stage,
				Attempt:       s.Attempt,
				Status:        contract.RoleError,
				Reason:        "claude failed: Not logged in",
				Cost:          &contract.Cost{USD: 0},
				Payload:       []byte("{}"),
			}, 1, false
		},
	}

	st, err := Run(context.Background(), a, launcherFake, Options{Slice: "auth-stop", MaxInner: 5})
	if err != nil {
		t.Fatal(err)
	}
	s3 := st.Stages[5]
	if s3.Status != contract.StageFailed || !strings.Contains(s3.Reason, "authentication failed (not retried)") {
		t.Fatalf("unexpected stage 3 result: %+v", s3)
	}
	if len(launcherFake.seen) != 1 {
		t.Fatalf("expected 1 total launch across rounds and tier_up, got %d", len(launcherFake.seen))
	}
	var lg contract.RunLedger
	readJSONTest(t, filepath.Join(dir, ".a2dlc/run/auth-stop", "ledger.json"), &lg)
	if len(lg.Entries) != 1 {
		t.Fatalf("expected 1 ledger entry, got %d", len(lg.Entries))
	}
}

func TestIsAuthErrorNoFalsePositives(t *testing.T) {
	positives := []string{
		"authentication_failed: invalid key",
		"API returned authentication_error",
		"Not logged in · Please run /login",
		"invalid x-api-key header",
		"Invalid API Key provided",
		"invalid_api_key",
		"GET /v1/models returned HTTP 401",
		"401 Unauthorized",
		"status 401 from provider",
		"HTTP 403 error",
		"403 Forbidden",
	}
	for _, p := range positives {
		if !isAuthError(p) {
			t.Errorf("isAuthError(%q) = false, want true", p)
		}
	}

	negatives := []string{
		"",
		"line 401 syntax error",
		"port 4010 connection refused",
		"cli timed out after 300s",
		"error on line 403 in app.py",
	}
	for _, n := range negatives {
		if isAuthError(n) {
			t.Errorf("isAuthError(%q) = true, want false", n)
		}
	}
}
