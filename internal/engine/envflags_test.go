package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The test list of a large repo fits neither a Windows command line nor a line of docker's env file: it goes to a file
// under /io and the command's shell reads it back.
func TestEnvFlagsPutLongValuesInAFileUnderIO(t *testing.T) {
	io := t.TempDir()
	long := strings.Repeat("tests/test_some_module_name.py ", 3000) // about 93000 characters
	huge := strings.Repeat("x", envExportMax+1)
	args, prefix, drop, err := envFlags(map[string]string{"A2DLC_TESTS": long, "HUGE": huge, "A2DLC_CHANGED": "", "MULTI": "a\nb"}, io)
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 4 || args[0] != "-e" || args[1] != "MULTI=a\nb" || args[2] != "--env-file" {
		t.Fatalf("args = %q", args)
	}
	if b, _ := os.ReadFile(args[3]); string(b) != "A2DLC_CHANGED=\n" {
		t.Fatalf("env file = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(io, "env-A2DLC_TESTS")); string(b) != long {
		t.Fatalf("the list under io holds %d bytes, want %d", len(b), len(long))
	}
	// the huge one is read back and not exported: a program could not start with it in its environment
	if want := `A2DLC_TESTS="$(cat /io/env-A2DLC_TESTS)"; export A2DLC_TESTS; HUGE="$(cat /io/env-HUGE)"; `; prefix != want {
		t.Fatalf("prefix = %q", prefix)
	}
	drop()
	if _, err := os.Stat(args[3]); !os.IsNotExist(err) {
		t.Fatalf("the env file is still there after drop: %v", err)
	}
}

func TestEnvFlagsWithShortValuesAddNothingToTheCommand(t *testing.T) {
	args, prefix, drop, err := envFlags(map[string]string{"A2DLC_TESTS": "tests/test_a.py"}, t.TempDir())
	if err != nil || prefix != "" || len(args) != 2 {
		t.Fatalf("args = %q, prefix = %q, err = %v", args, prefix, err)
	}
	drop()
	if args, prefix, drop, err = envFlags(nil, t.TempDir()); err != nil || len(args) != 0 || prefix != "" {
		t.Fatalf("args = %q, prefix = %q, err = %v", args, prefix, err)
	}
	drop()
}
