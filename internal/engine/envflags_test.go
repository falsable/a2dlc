package engine

import (
	"os"
	"strings"
	"testing"
)

// The test list of a large repo does not fit in a Windows command line: it goes to docker in a file, and no argument
// carries it.
func TestEnvFlagsPutLongValuesInAFile(t *testing.T) {
	long := strings.Repeat("tests/test_some_module_name.py ", 1200) // about 37000 characters
	args, drop, err := envFlags(map[string]string{"A2DLC_TESTS": long, "A2DLC_CHANGED": "", "MULTI": "a\nb"})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, a := range args {
		total += len(a)
	}
	if total > 1000 {
		t.Fatalf("the arguments still carry the long value: %d characters", total)
	}
	if len(args) != 4 || args[0] != "-e" || args[1] != "MULTI=a\nb" || args[2] != "--env-file" {
		t.Fatalf("args = %q", args)
	}
	b, err := os.ReadFile(args[3])
	if err != nil {
		t.Fatal(err)
	}
	if want := "A2DLC_CHANGED=\nA2DLC_TESTS=" + long + "\n"; string(b) != want {
		t.Fatalf("env file holds %d bytes, want %d", len(b), len(want))
	}
	drop()
	if _, err := os.Stat(args[3]); !os.IsNotExist(err) {
		t.Fatalf("the env file is still there after drop: %v", err)
	}
}

func TestEnvFlagsWithNothingToPassWriteNoFile(t *testing.T) {
	args, drop, err := envFlags(nil)
	if err != nil || len(args) != 0 {
		t.Fatalf("args = %q, err = %v", args, err)
	}
	drop()
}
