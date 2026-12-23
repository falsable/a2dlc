package run

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/falsable/a2dlc/internal/contract"
)

// maxKeptUses is how many times one kept round is judged again: a tree whose judgment always breaks must not stop a later
// run from building afresh.
const maxKeptUses = 3

// keptRound is a builder round already paid for, kept before Tier 0 judges it. /work is a temporary folder, so without this
// a run cut during Tier 0 (a docker error, a timeout) paid for the same round twice.
type keptRound struct {
	Key      string                   `json:"key"`  // the base, the role and what the builder was asked
	Tree     string                   `json:"tree"` // the git tree of /work after the round
	Round    int                      `json:"round"`
	Response contract.BuilderResponse `json:"response"`
	NoAnswer string                   `json:"no_answer,omitempty"`
	Uses     int                      `json:"uses"`
}

func keptName(role string) string { return "kept_round_" + role + ".json" }

func (m *Machine) keptKey(role string, in builderInput) (string, error) {
	b, err := json.Marshal([]any{m.baseSha, role, in.intent, in.contractJSON, in.probes})
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

// takeKept returns the round a cut run left, or nil when there is none, it answers another request or it was used up. Any
// doubt about the file means building afresh.
func (m *Machine) takeKept(role, key string, lastRound int) (*keptRound, error) {
	b, err := os.ReadFile(filepath.Join(m.dir, keptName(role)))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var k keptRound
	if json.Unmarshal(b, &k) != nil || k.Key != key || k.Tree == "" || k.Round < 1 || k.Round > lastRound || k.Uses >= maxKeptUses {
		return nil, nil
	}
	k.Uses++
	_, err = m.writeArtifact(keptName(role), k)
	return &k, err
}

func (m *Machine) dropKept(role string) { os.Remove(filepath.Join(m.dir, keptName(role))) }
