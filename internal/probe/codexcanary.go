package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var codexCanarySkipOnce sync.Once

// Codex canary (codex only). A tool=codex placement on a host whose Codex
// account is walled used to launch, be refused by the launcher (exit 75) and
// read EXITED with no reason (node-4). The probe now asks the
// launcher's own read-only usage gate whether the account is walled:
//
//	python3 -I <launcher dir>/lib/hg-codex-usage-gate.py --codex-bin <raw codex>
//
// The gate starts the raw codex app-server and reads the rate limits; it runs
// NO model turn. Exit 0 is ALLOW, 75 WALLED, 3 UNKNOWN, 64 usage. It publishes:
//
//	tool.codex.canary             ok | fail
//	tool.codex.canary_at          RFC 3339 UTC time the canary last ran
//	tool.codex.canary_reason      fail only: quota
//	tool.codex.canary_resets_at   fail only, when parseable: RFC 3339 UTC time of
//	                              the primary window reset
//
// Only an affirmative verdict is published. UNKNOWN, a missing gate or raw
// binary, a gate that failed any other way and a timeout publish NO canary key:
// absence is not a refusal. Nothing else from the gate output (no account data,
// no used percent) is read beyond the verdict and the primary reset.
const (
	CodexCanaryTimeout = 60 * time.Second
	codexGateName      = "hg-codex-usage-gate.py"
	codexGateExitAllow = 0
	codexGateExitWall  = 75
	maxCodexGateOut    = 64 << 10
	codexCanaryReason  = "quota"
)

// canaryOutcome is the result class of one codex gate run.
type canaryOutcome int

const (
	canaryDone    canaryOutcome = iota // ok or fail, cacheable
	canaryUnknown                      // gate could not decide: publish nothing
	canaryCut                          // the probe's own deadline ended the run: cache nothing
)

// codexCanaryPlan finds the gate script beside the resolved launcher and the
// raw codex binary. ok is false when either is missing.
func codexCanaryPlan(src Source, o Options, launcher string) (gate, raw string, ok bool) {
	lr := resolvedPath(src, launcher)
	gate = filepath.Join(filepath.Dir(lr), "lib", codexGateName)
	if fi, can, err := statOf(src, gate); !can || err != nil || !fi.Mode().IsRegular() {
		return "", "", false
	}
	usable := func(p string) bool {
		fi, can, err := statOf(src, p)
		return can && err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 && resolvedPath(src, p) != lr
	}
	if v := o.getenv("CODEX_REAL_BIN"); v != "" {
		if filepath.IsAbs(v) && usable(v) {
			return gate, v, true
		}
		return "", "", false
	}
	if h := o.getenv("HOME"); filepath.IsAbs(h) {
		m, _ := src.Glob(filepath.Join(h, ".local", "share", "mise", "installs", "codex", "*", "bin", "codex"))
		for _, p := range m {
			if usable(p) {
				return gate, p, true
			}
		}
	}
	for _, d := range toolSearchDirs(o) {
		if p := filepath.Join(d, "codex"); usable(p) {
			return gate, p, true
		}
	}
	return "", "", false
}

// runCodexCanary runs the gate and maps its exit code. resetsAt is set only on
// fail and only when the primary reset parses.
func runCodexCanary(ctx context.Context, src Source, gate, raw string) (canary, reason, resetsAt string, out canaryOutcome) {
	cctx, cancel := context.WithTimeout(ctx, CodexCanaryTimeout)
	defer cancel()
	b, err := runBounded(cctx, src, CodexCanaryTimeout, "python3", "-I", gate, "--codex-bin", raw)
	if ctx.Err() != nil {
		return "", "", "", canaryCut
	}
	code := codexGateExitAllow
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || cctx.Err() != nil {
			return "", "", "", canaryUnknown
		}
		code = ee.ExitCode()
	}
	verdict, resets, parsed := parseCodexGate(b)
	switch code {
	case codexGateExitAllow:
		if parsed && verdict != "ALLOW" {
			return "", "", "", canaryUnknown
		}
		return CanaryOK, "", "", canaryDone
	case codexGateExitWall:
		if parsed && verdict != "WALLED" {
			return "", "", "", canaryUnknown
		}
		return CanaryFail, codexCanaryReason, resets, canaryDone
	}
	return "", "", "", canaryUnknown
}

// parseCodexGate reads the gate's JSON line: the verdict and the primary reset
// as RFC 3339 UTC ("" when absent or implausible). Nothing else is kept.
func parseCodexGate(b []byte) (verdict, resetsAt string, parsed bool) {
	if len(b) > maxCodexGateOut {
		b = b[:maxCodexGateOut]
	}
	lines := bytes.Split(b, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		l := bytes.TrimSpace(lines[i])
		if !bytes.HasPrefix(l, []byte("{")) {
			continue
		}
		var v struct {
			Verdict  string                 `json:"verdict"`
			ResetsAt map[string]json.Number `json:"resets_at"`
		}
		if json.Unmarshal(l, &v) != nil {
			continue
		}
		if p, ok := v.ResetsAt["primary"]; ok {
			if f, err := p.Float64(); err == nil && f >= 1e9 && f < 4.1e9 {
				resetsAt = time.Unix(int64(f), 0).UTC().Format(time.RFC3339)
			}
		}
		return strings.TrimSpace(v.Verdict), resetsAt, true
	}
	return "", "", false
}

// codexCanaryStep refreshes e's canary when it is stale and not recently
// undecided; changed says e must be stored. It publishes nothing itself: the
// caller publishes only a fresh canary.
func codexCanaryStep(ctx context.Context, src Source, o Options, now time.Time, launcher string, e toolCapEntry) (out toolCapEntry, changed bool) {
	if e.canaryFresh(now) {
		return e, false
	}
	if !e.CanaryTryAt.IsZero() && !e.CanaryTryAt.After(now) && now.Sub(e.CanaryTryAt) < ToolCapsFailTTL {
		return e, false
	}
	gate, raw, ok := codexCanaryPlan(src, o, launcher)
	if !ok {
		codexCanarySkipOnce.Do(func() {
			slog.Warn("codex_canary_skipped", "reason", "usage gate script or raw codex binary not found", "effect", "no canary reading published; placement is not refused on a missing reading")
		})
		return e, false
	}
	c, why, resets, res := runCodexCanary(ctx, src, gate, raw)
	switch res {
	case canaryDone:
		e.CanaryAt, e.Canary, e.CanaryReason, e.CanaryResetsAt, e.CanaryTryAt = now.UTC(), c, why, resets, time.Time{}
		e.Models, e.DefaultModel = 0, ""
		return e, true
	case canaryUnknown:
		e.CanaryAt, e.Canary, e.CanaryReason, e.CanaryResetsAt = time.Time{}, "", "", ""
		e.CanaryTryAt = now.UTC()
		return e, true
	}
	return e, false
}
