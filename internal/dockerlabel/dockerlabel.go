// Package dockerlabel adds the labels the caller of a2dlc asked for (A2DLC_LABELS="key=value,key=value") to every container
// and network a2dlc creates. a2dlc names them by role and time only, so an orchestrator that runs several a2dlc processes
// cannot tell which ones a killed run left behind; with its own labels it can find and remove exactly those.
package dockerlabel

import (
	"os"
	"regexp"
	"strings"
)

// Env is the variable a caller sets.
const Env = "A2DLC_LABELS"

// a label is a lowercase key and a plain value: nothing docker would read as another flag
var pair = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}=[A-Za-z0-9._:/@-]{0,128}$`)

// Args returns "--label key=value" for each well-formed pair in A2DLC_LABELS; malformed pairs are dropped.
func Args() []string { return parse(os.Getenv(Env)) }

func parse(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); pair.MatchString(p) {
			out = append(out, "--label", p)
		}
	}
	return out
}
