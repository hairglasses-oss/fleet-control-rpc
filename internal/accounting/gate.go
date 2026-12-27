package accounting

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
)

// A gate job runs its command in a throwaway clone of GateRepo checked
// out at GateHead and leaves a log that `hg-land --local-gate` accepts: a
// head=<full sha> claim and a final rc=<code> line (the harness's hg-land,
// "--local-gate LOG must be evidence about THE COMMIT BEING LANDED").

var gateHead = regexp.MustCompile(`^[0-9a-f]{40}$`)

// MaxGateRepoLen bounds gate_repo (a path on the placed host).
const MaxGateRepoLen = 512

// Gate is the gate block of a job exit receipt: which commit the command ran
// at and where the host kept its log. Log is a path on the placement's host.
type Gate struct {
	Repo string `json:"repo"`
	Head string `json:"head"`
	Log  string `json:"log"`
}

// ValidateGateRequest checks a request's gate_repo and gate_head: both or
// neither; the repo an absolute, clean path with no control characters; the
// head a full 40-hex commit id (an abbreviation could name another commit by
// the time the job runs).
func ValidateGateRequest(repo, head string) error {
	if repo == "" && head == "" {
		return nil
	}
	if repo == "" || head == "" {
		return errors.New("gate_repo and gate_head go together")
	}
	if !gateHead.MatchString(head) {
		return errors.New("gate_head must be a full 40-hex lowercase commit id")
	}
	if len(repo) > MaxGateRepoLen || !filepath.IsAbs(repo) || filepath.Clean(repo) != repo || strings.ContainsFunc(repo, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return errors.New("gate_repo must be an absolute clean path on the host")
	}
	return nil
}

// Validate checks a receipt's gate block.
func (g *Gate) Validate() error {
	if g == nil {
		return nil
	}
	if err := ValidateGateRequest(g.Repo, g.Head); err != nil || g.Repo == "" {
		return errors.New("invalid gate block")
	}
	if g.Log == "" || len(g.Log) > 1024 || !filepath.IsAbs(g.Log) || filepath.Clean(g.Log) != g.Log || filepath.Ext(g.Log) != ".log" {
		return errors.New("invalid gate log path")
	}
	return nil
}
