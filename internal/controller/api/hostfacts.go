package api

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Host-map freshness: the niri host-map file is fresh while its mtime is at
// most hostMapFreshS seconds old. On a host whose reported compositor is a
// known one other than niri nothing maintains the file, so its age says
// nothing: the state is not_applicable (age_s is still shown when known).
// An unknown or unreported compositor keeps the fresh/stale reading.
const (
	hostMapFreshS = 180

	hostMapFresh         = "fresh"
	hostMapStale         = "stale"
	hostMapAbsent        = "absent"
	hostMapNotApplicable = "not_applicable"
)

// hostMapApplies is false only for a known compositor other than niri.
func hostMapApplies(compositor string) bool {
	switch compositor {
	case "hyprland", "kwin", "gnome", "none":
		return false
	}
	return true
}

// hostMapView is the host-map file's freshness, computed at read time from the
// mtime the host last reported, so it keeps aging between reports. AgeS is
// absent when the file does not exist.
type hostMapView struct {
	AgeS  *int64 `json:"age_s,omitempty"`
	State string `json:"state"`
}

// claudeSlotView is the host's Claude account slot. email_sha8 is a hash,
// never an email. A source of "unknown" carries empty slot, auth_method and
// email_sha8 and forced=false.
type claudeSlotView struct {
	Slot       string    `json:"slot"`
	SlotSource string    `json:"slot_source,omitempty"`
	AuthMethod string    `json:"auth_method"`
	EmailSHA8  string    `json:"email_sha8"`
	Forced     bool      `json:"forced"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
}

// stateCounts counts hosts by state, with a key (possibly 0) for every known
// state so a reader never meets a missing one. Excluded hosts count too.
func stateCounts(hosts []hostView) map[string]int {
	out := make(map[string]int, len(model.HostStates))
	for _, st := range model.HostStates {
		out[st] = 0
	}
	for _, h := range hosts {
		out[h.State]++
	}
	return out
}

func hostMapOf(f model.HostFacts, now time.Time) *hostMapView {
	switch {
	case f.HostMapMtime != nil:
		age := int64(now.Sub(*f.HostMapMtime) / time.Second)
		if age < 0 {
			age = 0 // the host's clock leads ours
		}
		st := hostMapFresh
		switch {
		case !hostMapApplies(f.Compositor):
			st = hostMapNotApplicable
		case age > hostMapFreshS:
			st = hostMapStale
		}
		return &hostMapView{AgeS: &age, State: st}
	case f.HostMapAbsent:
		if !hostMapApplies(f.Compositor) {
			return &hostMapView{State: hostMapNotApplicable}
		}
		return &hostMapView{State: hostMapAbsent}
	}
	return nil
}

type computeUnitView struct {
	Schema              string    `json:"schema"`
	KVMAvailable        *bool     `json:"kvm_available,omitempty"`
	CgroupIODelegated   *bool     `json:"cgroup_io_delegated,omitempty"`
	ComputeUnitTier     string    `json:"compute_unit_tier,omitempty"`
	ADOTCollectorActive *bool     `json:"adot_collector_active,omitempty"`
	ObservedAt          time.Time `json:"observed_at"`
}

func computeUnitOf(f model.HostFacts) *computeUnitView {
	c := f.ComputeUnit
	if c == nil {
		return nil
	}
	return &computeUnitView{
		Schema:              c.Schema,
		KVMAvailable:        c.KVMAvailable,
		CgroupIODelegated:   c.CgroupIODelegated,
		ComputeUnitTier:     c.ComputeUnitTier,
		ADOTCollectorActive: c.ADOTCollectorActive,
		ObservedAt:          c.ObservedAt.UTC(),
	}
}

func claudeSlotOf(f model.HostFacts) *claudeSlotView {
	c := f.ClaudeSlot
	if c == nil {
		return nil
	}
	return &claudeSlotView{
		Slot: c.Slot, SlotSource: c.SlotSource, AuthMethod: c.AuthMethod, EmailSHA8: c.EmailSHA8,
		Forced: c.Forced, Source: c.Source, ObservedAt: c.ObservedAt.UTC(),
	}
}

// fillHostFacts adds compositor, host_map, claude_slot and hotproc to v when the store
// can read them (model.HostFactsReader).
func (s *Server) fillHostFacts(ctx context.Context, v *hostView, now time.Time) error {
	// gitsync is read from its own optional interface, so a store that keeps one
	// of the two groups and not the other still reports the one it has.
	gs, err := s.gitSyncFor(ctx, v.Hid, now)
	if err != nil {
		return err
	}
	v.GitSync = gs
	cw, err := s.codexWallFor(ctx, v.Hid, now)
	if err != nil {
		return err
	}
	v.CodexWall = cw
	tc, err := s.toolCapsFor(ctx, v.Hid, now)
	if err != nil {
		return err
	}
	v.Tools = tc
	fr, ok := s.Store.(model.HostFactsReader)
	if !ok {
		return nil
	}
	f, err := fr.HostFacts(ctx, v.Hid)
	if err != nil {
		return err
	}
	v.Compositor, v.HostMap, v.ClaudeSlot = f.Compositor, hostMapOf(f, now), claudeSlotOf(f)
	v.HotProc = hotProcOf(f, now)
	v.Resources = resourcesOf(f, now)
	v.ComputeUnit = computeUnitOf(f)
	return nil
}
