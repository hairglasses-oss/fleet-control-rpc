package model

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
)

// Write-scope claims at launch. A run request may name the paths its
// work will write (Request.Scope). Its placement holds that claim from the
// moment it has a chosen host until it ends, and for ScopeReleaseAfter past
// the end of a placement that started, so the work can land before another
// lane takes the same paths. A request whose scope overlaps a claim held by a
// different holder is refused (409, or kept QUEUED under max_wait_s) with the
// holding placement named. The same holder never conflicts with itself.
const (
	ScopeReleaseAfter = 5 * time.Minute
	MaxScopePaths     = 32
	MaxScopePathLen   = 512
)

// ScopeClaim is one placement's held write scope.
type ScopeClaim struct {
	PlacementID string   `json:"placement_id"`
	Holder      string   `json:"holder"`
	State       string   `json:"state"`
	Scope       []string `json:"scope"`
}

// NormalizeScope validates and canonicalises a request scope: each entry is
// trimmed and path-cleaned, duplicates are dropped and the result is sorted.
// An empty or nil scope stays nil. "/" and "." claim everything and are
// refused, as are entries with control characters, too many entries and
// over-long entries.
func NormalizeScope(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxScopePaths {
		return nil, fmt.Errorf("scope has %d paths, at most %d", len(in), MaxScopePaths)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, fmt.Errorf("scope has an empty path")
		}
		if len(p) > MaxScopePathLen {
			return nil, fmt.Errorf("scope path longer than %d bytes", MaxScopePathLen)
		}
		if strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
			return nil, fmt.Errorf("scope path has a control character")
		}
		p = path.Clean(p)
		if p == "/" || p == "." {
			return nil, fmt.Errorf("scope path %q claims everything", raw)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ScopesOverlap reports whether two cleaned scope paths share any path: one
// equals the other or contains it at a path-component boundary.
func ScopesOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

// ScopeConflict returns the first claim (in claims order) held by a holder
// other than holder whose scope overlaps scope, with the two overlapping
// paths, or ok=false when there is none.
func ScopeConflict(scope []string, holder string, claims []ScopeClaim) (c ScopeClaim, mine, theirs string, ok bool) {
	for _, cl := range claims {
		if cl.Holder == holder {
			continue
		}
		for _, a := range scope {
			for _, b := range cl.Scope {
				if ScopesOverlap(a, b) {
					return cl, a, b, true
				}
			}
		}
	}
	return ScopeClaim{}, "", "", false
}
