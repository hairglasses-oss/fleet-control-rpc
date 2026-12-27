package api

import (
	"sort"
	"sync"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// unitSightings keeps, per host, the placement ids its newest heartbeat listed
// as active units of ours. A placement lives on one host, so one
// placement id listed by two hosts whose heartbeats are both within the lease
// TTL is a duplicate live session: a relaunch after a partition, say, while
// the first copy kept running. The record is in controller memory only and
// each heartbeat replaces its host's set whole.
type unitSightings struct {
	mu sync.Mutex
	by map[string]hostSighting
	// detected holds every placement id this process has seen duplicated, with
	// when it was first seen, for fleet_duplicate_placements_detected_total.
	detected map[string]time.Time
}

type hostSighting struct {
	at    time.Time
	units map[string]string // placement id -> unit
}

// dupHostView is one host's copy of a duplicated placement.
type dupHostView struct {
	Hid    string    `json:"hid"`
	Unit   string    `json:"unit"`
	SeenAt time.Time `json:"seen_at"`
}

// dupPlacementView is one duplicated placement on GET /v1/fleet.
type dupPlacementView struct {
	PlacementID string        `json:"placement_id"`
	FirstSeen   time.Time     `json:"first_seen"`
	Hosts       []dupHostView `json:"hosts"`
}

// record replaces hid's sighting with hb's active, non-foreign units that
// carry a placement id, and returns the placement ids among them that another
// host's fresh sighting also lists, each with those other hosts (sorted).
func (u *unitSightings) record(hid string, units []agent.UnitState, now time.Time) map[string][]string {
	set := map[string]string{}
	for _, us := range units {
		if us.Active && !us.Foreign && us.PlacementID != "" {
			set[us.PlacementID] = us.Unit
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.by == nil {
		u.by = map[string]hostSighting{}
		u.detected = map[string]time.Time{}
	}
	u.by[hid] = hostSighting{at: now.UTC(), units: set}
	var dup map[string][]string
	for other, s := range u.by {
		if other == hid || now.Sub(s.at) > model.LeaseTTL {
			continue
		}
		for pid := range set {
			if _, ok := s.units[pid]; ok {
				if dup == nil {
					dup = map[string][]string{}
				}
				dup[pid] = append(dup[pid], other)
				if _, seen := u.detected[pid]; !seen {
					u.detected[pid] = now.UTC()
				}
			}
		}
	}
	for pid := range dup {
		sort.Strings(dup[pid])
	}
	return dup
}

// duplicates lists every placement id that two or more hosts' fresh
// sightings list at now, sorted by placement id, hosts sorted by hid. It is
// never nil.
func (u *unitSightings) duplicates(now time.Time) []dupPlacementView {
	u.mu.Lock()
	defer u.mu.Unlock()
	holders := map[string][]dupHostView{}
	for hid, s := range u.by {
		if now.Sub(s.at) > model.LeaseTTL {
			continue
		}
		for pid, unit := range s.units {
			holders[pid] = append(holders[pid], dupHostView{Hid: hid, Unit: unit, SeenAt: s.at})
		}
	}
	out := []dupPlacementView{}
	for pid, hs := range holders {
		if len(hs) < 2 {
			continue
		}
		sort.Slice(hs, func(i, j int) bool { return hs[i].Hid < hs[j].Hid })
		out = append(out, dupPlacementView{PlacementID: pid, FirstSeen: u.detected[pid], Hosts: hs})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PlacementID < out[j].PlacementID })
	return out
}

// detectedTotal is the number of distinct placement ids this process has seen
// duplicated.
func (u *unitSightings) detectedTotal() int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return int64(len(u.detected))
}
