// Package ledger builds the fleet_ledger row for a placement that has ended
// . RowFor is pure: no clock, no I/O, no store. The row
// never carries a command line, an environment value, a working directory or
// any other path from the request; only identities, label values, times and
// numbers.
package ledger

import (
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Nominal $/host-hour by class combination (the fleet standard,
// "Host-hour pricing"). The numbers are for relative placement, not accounting.
const (
	RatePerfXLCuda = 1.20        // cpu=perf mem=xl gpu=cuda
	RateStdL       = 0.45        // cpu=std mem=l, laptop on AC
	RateLow        = 0.45 + 0.30 // cpu=low (on battery): base plus the battery wear surcharge
)

// Rate returns the nominal $/host-hour for a host's label values, or nil when
// the combination is not in the table (unknown, never zero). A nil class is an
// unknown label.
func Rate(cpu, mem, gpu *string, host ...*string) *float64 {
	v := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	c, m, g := v(cpu), v(mem), v(gpu)
	var h string
	if len(host) > 0 && host[0] != nil {
		h = v(host[0])
	}
	var r float64
	switch {
	case c == "perf" && (m == "xl" || m == "l") && (g == "cuda" || strings.HasPrefix(g, "cuda:")):
		r = RatePerfXLCuda
	case c == "perf" && m == "l":
		r = RateStdL
	case c == "low":
		if h != "" && h != "mobile" {
			r = RateStdL
		} else {
			r = RateLow
		}
	case c == "std" && m == "l":
		r = RateStdL
	default:
		return nil
	}
	return &r
}

// classOf returns the label value for axis, or nil when the snapshot has no
// label for it or the probe reported it unknown.
func classOf(snap *model.HostSnapshot, axis string) *string {
	if snap == nil {
		return nil
	}
	l, ok := snap.Labels[axis]
	if !ok {
		return nil
	}
	val := strings.TrimSpace(l.Value)
	if val == "" || strings.HasPrefix(val, "unknown:") {
		return nil
	}
	return &val
}

// stClasses splits the st label into its items. Unknown or absent is an empty
// (non-nil) slice, which the store writes as "[]".
func stClasses(snap *model.HostSnapshot) []string {
	out := []string{}
	if v := classOf(snap, "st"); v != nil {
		for _, part := range strings.Split(*v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// RowFor builds the ledger row for placement p, which has just been released at
// now. snap is the host snapshot the decision rested on (nil when the
// placement never reached a host). Fields with no source stay nil:
//
//   - started_at is p.StartedAt, the first RUNNING transition; a dry run or a
//     launch that failed never has one.
//   - exit_code is p.ExitCode as the release recorded it. The agent's launch
//     reply carries no exit code, so a placement that ended without one has
//     nil.
//   - cost_usd stays unknown until the store joins a provider dollar reading.
//   - preempted follows p.State == PREEMPTED. preempted_by stays nil: nothing
//     in the placement records which request preempted it.
//   - account_slot, cpu_s, peak_rss_bytes, io_bytes stay nil.
func RowFor(p model.Placement, snap *model.HostSnapshot, now time.Time) model.LedgerRow {
	hid := p.Hid
	if hid == "" && snap != nil {
		hid = snap.Host.Hid
	}
	unit := p.Unit
	if unit == "" && p.Launch != nil {
		unit = p.Launch.Unit
	}
	kind := p.Kind
	if kind == "" {
		kind = p.Request.Kind
	}
	ended := now.UTC()
	if p.EndedAt != nil {
		ended = p.EndedAt.UTC()
	}
	row := model.LedgerRow{
		PlacementID: p.PlacementID,
		Kind:        kind,
		Hid:         hid,
		Unit:        unit,
		EndedAt:     &ended,
		CPUClass:    classOf(snap, "cpu"),
		MemClass:    classOf(snap, "mem"),
		GPUClass:    classOf(snap, "gpu"),
		HostClass:   classOf(snap, "host"),
		NetClass:    classOf(snap, "net"),
		StClasses:   stClasses(snap),
		Preempted:   p.State == model.PlPreempted,
	}
	if p.StartedAt != nil {
		t := p.StartedAt.UTC()
		row.StartedAt = &t
	}
	if p.ExitCode != nil {
		c := *p.ExitCode
		row.ExitCode = &c
	}
	if h := strings.TrimSpace(p.Request.Holder); h != "" {
		row.Requester = &h
	}
	budget := p.Request.BudgetUSD
	if budget <= 0 {
		budget = model.DefaultBudgetUSD
	}
	row.BudgetUSD = &budget

	row.HostRateUSDH = Rate(row.CPUClass, row.MemClass, row.GPUClass, row.HostClass)

	return row
}
