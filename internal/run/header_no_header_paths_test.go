package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falsable/a2dlc/internal/contract"
)

func TestNoHeaderPathsSkipsHeaderRequirementAndRefusesStamping(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Shared registry file without @a2dlc header (appended entry only)
	mustWrite("tests/impact_map.py", "IMPACT_MAP = {'tests/test_new.py': ['src/new.py']}\n")
	// Regular owned file WITH @a2dlc header
	mustWrite("src/new.py", "# @a2dlc:slice_id = \"s-1\"\n# @a2dlc:mode = \"lite\"\ndef ok(): return 1\n")

	req := contract.BuilderHeader{
		SliceID:              "s-1",
		Mode:                 "lite",
		ProtectedInvariants:  []string{},
		RejectedAlternatives: []string{},
		DoNotRefactor:        []string{},
		NoHeaderPaths:        []string{"tests/impact_map.py", "docs/*.md"},
	}

	// 1. Appending to a listed file with NO header produces zero faltan and zero mismatch.
	rev, err := reviewHeaders(dir, []string{"tests/impact_map.py", "src/new.py"}, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rev.faltan) != 0 || len(rev.mismatch) != 0 {
		t.Fatalf("expected clean header review for no_header_paths file without header; got faltan=%v mismatch=%v", rev.faltan, rev.mismatch)
	}

	// 2. Stamping an @a2dlc header onto a listed no_header_paths file fails reviewHeaders.
	mustWrite("tests/impact_map.py", "# @a2dlc:slice_id = \"s-1\"\nIMPACT_MAP = {}\n")
	revStamped, err := reviewHeaders(dir, []string{"tests/impact_map.py"}, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(revStamped.mismatch) != 1 || !strings.Contains(revStamped.mismatch[0], "no_header_paths") {
		t.Fatalf("expected mismatch when stamping a no_header_paths file, got %+v", revStamped)
	}

	// 3. Stage 3 Tier 0 drops Tier0Header findings on listed files (even with require_header=true)
	//    while preserving Tier0Header findings on unlisted files.
	tier0OnlyListed := contract.Tier0Response{
		OK: false,
		Findings: []contract.Tier0Finding{
			{Kind: contract.Tier0Header, File: "tests/impact_map.py", Message: "missing @a2dlc header"},
		},
	}
	filtered := filterNoHeaderFindings(tier0OnlyListed, req.NoHeaderPaths)
	if !filtered.OK || len(filtered.Findings) != 0 {
		t.Fatalf("expected Tier0Header on listed file to be filtered and OK=true, got %+v", filtered)
	}

	tier0Mixed := contract.Tier0Response{
		OK: false,
		Findings: []contract.Tier0Finding{
			{Kind: contract.Tier0Header, File: "tests/impact_map.py", Message: "missing @a2dlc header"},
			{Kind: contract.Tier0Header, File: "src/other.py", Message: "missing @a2dlc header"},
		},
	}
	filteredMixed := filterNoHeaderFindings(tier0Mixed, req.NoHeaderPaths)
	if filteredMixed.OK || len(filteredMixed.Findings) != 1 || filteredMixed.Findings[0].File != "src/other.py" {
		t.Fatalf("expected unlisted Tier0Header finding to remain, got %+v", filteredMixed)
	}
}
