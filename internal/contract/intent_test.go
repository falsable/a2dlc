package contract

import (
	"os"
	"path/filepath"
	"testing"
)

// The invalid intent examples of the contract are also rejected by Validate: the core does not accept an intent that
// the schema rejects, and the valid ones pass.
func TestIntentValidateFollowsSchema(t *testing.T) {
	for folder, mustPass := range map[string]bool{"valid": true, "invalid": false} {
		examples, _ := filepath.Glob("../../contracts/examples/" + folder + "/intent__*.json")
		if len(examples) < 2 {
			t.Fatalf("%s: %d intent examples", folder, len(examples))
		}
		for _, e := range examples {
			b, _ := os.ReadFile(e)
			var in Intent
			err := DecodeStrictBytes(b, &in)
			if err == nil {
				err = in.Validate()
			}
			if (err == nil) != mustPass {
				t.Errorf("%s: err = %v", filepath.Base(e), err)
			}
		}
	}
}

// What the schema does not express about delivery.rings is required by Validate: strict order and 100 at the end.
func TestIntentValidateDeliveryRings(t *testing.T) {
	b, _ := os.ReadFile("../../contracts/examples/valid/intent__delivery-writes.json")
	var in Intent
	if err := DecodeStrictBytes(b, &in); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		rings []int
		ok    bool
	}{{[]int{1, 10, 100}, true}, {[]int{100}, true}, {nil, true}, {[]int{}, false}, {[]int{10, 1, 100}, false}, {[]int{1, 1, 100}, false}, {[]int{1, 50}, false}} {
		in.Delivery.Rings = c.rings
		if err := in.Validate(); (err == nil) != c.ok {
			t.Errorf("rings %v: err = %v", c.rings, err)
		}
	}
	// writes is required: without it we do not know whether CB-06 applies
	in.Delivery.Rings = nil
	in.Delivery.Writes = nil
	if err := in.Validate(); err == nil {
		t.Fatal("delivery without writes accepted")
	}
}

func TestProbeTargetFileAndExecutable(t *testing.T) {
	file := "src/f.py"
	expr := "f(2) == 4"
	target := "src/g.py::g"
	if p := (Probe{ID: "BP-1", Description: "d", Input: "x=2", Expected: "4", Kind: "example", File: &file, Expr: &expr}); !p.Executable() || p.TargetFile() != "src/f.py" {
		t.Fatalf("file+expr probe: executable=%v targetFile=%q", p.Executable(), p.TargetFile())
	}
	if p := (Probe{ID: "ESC-1", Description: "d", Input: "x=2", Expected: "4", Kind: "example", Target: &target}); !p.Executable() || p.TargetFile() != "src/g.py" {
		t.Fatalf("structured example probe: executable=%v targetFile=%q", p.Executable(), p.TargetFile())
	}
	if p := (Probe{ID: "ESC-2", Description: "d", Input: "x=2", Expected: "4", Kind: "property", Target: &target}); p.Executable() {
		t.Fatal("property probe without expr must not be executable")
	}
	for _, bad := range []string{"src/g.py", "src/g.py::", "::g", "a:b::g", ""} {
		badTarget := bad
		p := Probe{ID: "ESC-3", Description: "d", Input: "x=2", Expected: "4", Kind: "example", Target: &badTarget}
		if p.Executable() {
			t.Fatalf("invalid target %q must not be executable", bad)
		}
		if err := p.Validate(); err == nil {
			t.Fatalf("invalid target %q passed Validate", bad)
		}
	}
}
