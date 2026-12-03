package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Freehand's pre_bash hook (src/freehand/hooks.py in microsoft/FreeHand) blocks the command on a non-zero exit and
// returns stderr to the model. a2dlc hook freehand applies the Bash rules of the Claude PreToolUse hook to that event.
func TestFreehandPreBashHook(t *testing.T) {
	a, _, _ := newRepo(t)
	run := func(event, command string) (int, string, string) {
		in, _ := json.Marshal(map[string]any{"event": event, "session": "s1", "cwd": a.Repo.Dir, "command": command})
		var out, errb bytes.Buffer
		code := a.Hook(context.Background(), "freehand", bytes.NewReader(in), &out, &errb)
		return code, out.String(), errb.String()
	}
	for _, cmd := range []string{
		"git push origin HEAD --no-verify",
		"git add -A; git push -q -n",
		`bash -c "git -c core.hooksPath=/dev/null push"`,
		"echo '{}' > .a2dlc/verdict.json",
		"rm .git/hooks/pre-push",
	} {
		code, out, errb := run("pre_bash", cmd)
		if code == 0 || !strings.Contains(errb, "a2dlc PreToolUse: cannot ") || out != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q: the command must be blocked with the reason on stderr", cmd, code, out, errb)
		}
	}
	for _, cmd := range []string{"git status", "git push origin HEAD", "git commit -m x --no-verify", "cat .a2dlc/verdict.json"} {
		if code, out, errb := run("pre_bash", cmd); code != 0 || out != "" || errb != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q: an allowed command exits 0 and says nothing", cmd, code, out, errb)
		}
	}
	// the other events only observe: they never block and never run level 0
	for _, ev := range []string{"post_bash", "post_turn", "on_session_start"} {
		if code, out, errb := run(ev, "git push --no-verify"); code != 0 || out != "" || errb != "" {
			t.Errorf("%s: code %d, stdout %q, stderr %q", ev, code, out, errb)
		}
	}
}
