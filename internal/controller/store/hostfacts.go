package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// Probe fact names for the desktop and Claude-slot facts (internal/probe
// hostfacts.go and claude_slot.go publish them; the vocabulary is fixed here
// as well because the report is remote text).
const (
	factCompositor  = "compositor"
	factHostMapMt   = "host_map.mtime"
	factSlotSlot    = "claude_slot.slot"
	factSlotMethod  = "claude_slot.auth_method"
	factSlotSHA8    = "claude_slot.email_sha8"
	factSlotForced  = "claude_slot.forced"
	factSlotSource  = "claude_slot.source"
	factSlotSlotSrc = "claude_slot.slot_source" // optional: agents before 2026-11-10 PM omit it
	factSlotObsAt   = "claude_slot.observed_at"
	hostMapAbsent   = "absent"
	maxFactTimeLen  = 40
	factClockSkewOK = time.Minute // a fact time may lead the controller clock by this much
)

// slotTokenRE is the charset and length for a slot id and an auth method,
// like relayrev's validRevision: remote text that lands in /v1/hosts.
var slotTokenRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,48}$`)

var sha8RE = regexp.MustCompile(`^[0-9a-f]{8}$`)

func validCompositor(v string) bool {
	switch v {
	case "niri", "hyprland", "kwin", "gnome", "none", "unknown":
		return true
	}
	return false
}

func validSlotSource(v string) bool {
	switch v {
	case model.SlotSrcConfigDir, model.SlotSrcInstallRecord, model.SlotSrcAcctTokenStat:
		return true
	}
	return false
}

func validClaudeSource(v string) bool {
	switch v {
	case model.ClaudeSrcAuthStatus, model.ClaudeSrcInstallRecord, model.ClaudeSrcForceMarker,
		model.ClaudeSrcAcctTokenStat, model.ClaudeSrcUnknown:
		return true
	}
	return false
}

// factTime parses an RFC 3339 fact that is not later than now plus the skew
// allowance.
func factTime(v string, now time.Time) (time.Time, bool) {
	if v == "" || len(v) > maxFactTimeLen {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil || t.After(now.Add(factClockSkewOK)) {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// parseClaudeSlot validates the six claude_slot.* facts as one group: all must
// be present and well formed, else the group is ignored. An unknown source
// must carry no slot, method or hash and forced=false. The seventh,
// claude_slot.slot_source, is optional (older agents omit it); when present it
// must be "" exactly when slot is "", else one of the slot-source values.
func parseClaudeSlot(facts map[string]string, now time.Time) (*model.ClaudeSlot, bool) {
	for _, k := range []string{factSlotSlot, factSlotMethod, factSlotSHA8, factSlotForced, factSlotSource, factSlotObsAt} {
		if _, ok := facts[k]; !ok {
			return nil, false
		}
	}
	slot, method, sha8 := facts[factSlotSlot], facts[factSlotMethod], facts[factSlotSHA8]
	if slot != "" && !slotTokenRE.MatchString(slot) {
		return nil, false
	}
	if method != "" && !slotTokenRE.MatchString(method) {
		return nil, false
	}
	if sha8 != "" && !sha8RE.MatchString(sha8) {
		return nil, false
	}
	var forced bool
	switch facts[factSlotForced] {
	case "true":
		forced = true
	case "false":
	default:
		return nil, false
	}
	src := facts[factSlotSource]
	if !validClaudeSource(src) {
		return nil, false
	}
	if src == model.ClaudeSrcUnknown && (slot != "" || method != "" || sha8 != "" || forced) {
		return nil, false
	}
	slotSrc, hasSlotSrc := facts[factSlotSlotSrc]
	if hasSlotSrc && (slot == "") != (slotSrc == "") {
		return nil, false
	}
	if slotSrc != "" && !validSlotSource(slotSrc) {
		return nil, false
	}
	at, ok := factTime(facts[factSlotObsAt], now)
	if !ok {
		return nil, false
	}
	return &model.ClaudeSlot{Slot: slot, SlotSource: slotSrc, AuthMethod: method, EmailSHA8: sha8, Forced: forced, Source: src, ObservedAt: at}, true
}

// parseHostFacts merges the desktop and Claude-slot facts of one report into
// prev. A fact that is absent or fails its vocabulary check leaves the stored
// value alone; nothing here can fail the report.
func parseHostFacts(prev model.HostFacts, facts map[string]string, now time.Time) model.HostFacts {
	out := prev
	if v, ok := facts[factCompositor]; ok && validCompositor(v) {
		out.Compositor = v
	}
	if v, ok := facts[factHostMapMt]; ok {
		if v == hostMapAbsent {
			out.HostMapMtime, out.HostMapAbsent = nil, true
		} else if t, ok := factTime(v, now); ok {
			out.HostMapMtime, out.HostMapAbsent = &t, false
		}
	}
	if cs, ok := parseClaudeSlot(facts, now); ok {
		out.ClaudeSlot = cs
	}
	// hotproc.* is replaced, not merged: a report that carries no hotproc.state
	// (an agent that is not sampling) clears the stored group, so the controller
	// shows absent instead of an old reading.
	out.HotProc = parseHotProc(facts, now)
	// disk.* and the memory facts are replaced the same way.
	out.Resources = parseResources(facts, now)
	out.ComputeUnit = parseComputeUnit(facts, now)
	return out
}

const (
	factComputeUnitSchema = "compute_unit.schema"
	factKVMAvailable      = "kvm_available"
	factCgroupIODelegated = "cgroup_io_delegated"
	factComputeUnitTier   = "compute_unit_tier"
	factADOTActive        = "adot_collector_active"
)

func factBool(facts map[string]string, key string) (*bool, bool) {
	switch facts[key] {
	case "true":
		b := true
		return &b, true
	case "false":
		b := false
		return &b, true
	default:
		return nil, false
	}
}

func validComputeUnitTier(v string) bool {
	switch v {
	case model.ComputeUnitTierKVMFirecracker, model.ComputeUnitTierCgroupV2Container:
		return true
	}
	return false
}

func parseComputeUnit(facts map[string]string, now time.Time) *model.ComputeUnit {
	if s, ok := facts[factComputeUnitSchema]; ok && s != model.ComputeUnitSchema {
		return nil
	}
	cu := &model.ComputeUnit{
		Schema:     model.ComputeUnitSchema,
		ObservedAt: now.UTC(),
	}
	seen := false
	if b, ok := factBool(facts, factKVMAvailable); ok {
		cu.KVMAvailable = b
		seen = true
	}
	if b, ok := factBool(facts, factCgroupIODelegated); ok {
		cu.CgroupIODelegated = b
		seen = true
	}
	if t, ok := facts[factComputeUnitTier]; ok && validComputeUnitTier(t) {
		cu.ComputeUnitTier = t
		seen = true
	}
	if b, ok := factBool(facts, factADOTActive); ok {
		cu.ADOTCollectorActive = b
		seen = true
	}
	if !seen {
		return nil
	}
	if cu.KVMAvailable != nil && cu.ComputeUnitTier != "" {
		if (*cu.KVMAvailable && cu.ComputeUnitTier != model.ComputeUnitTierKVMFirecracker) ||
			(!*cu.KVMAvailable && cu.ComputeUnitTier != model.ComputeUnitTierCgroupV2Container) {
			return nil
		}
	}
	return cu
}

// resourceFactMax bounds every numeric resource fact: 1 EiB.
const resourceFactMax = 1 << 60

func resourceInt(facts map[string]string, key string) (*int64, bool) {
	v, ok := facts[key]
	if !ok {
		return nil, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || n > resourceFactMax {
		return nil, false
	}
	return &n, true
}

var fstypeRE = regexp.MustCompile(`^[a-z0-9._-]{1,32}$`)

// parseResources validates the disk.* and memory/throttle facts of one
// report; nil when it carried none that pass.
func parseResources(facts map[string]string, now time.Time) *model.HostResources {
	r := &model.HostResources{ObservedAt: now.UTC()}
	seen := false
	for _, name := range []string{"root", "data"} {
		size, ok1 := resourceInt(facts, "disk."+name+".size_bytes")
		avail, ok2 := resourceInt(facts, "disk."+name+".avail_bytes")
		if !ok1 || !ok2 || *size == 0 || *avail > *size {
			continue
		}
		d := model.DiskMount{Name: name, SizeBytes: *size, AvailBytes: *avail}
		if t := facts["disk."+name+".fstype"]; fstypeRE.MatchString(t) {
			d.FSType = t
		}
		r.Disk = append(r.Disk, d)
		seen = true
	}
	for _, f := range []struct {
		key string
		dst **int64
	}{
		{"mem.available_min_bytes", &r.MemAvailableMinBytes},
		{"mem.available_window_s", &r.MemAvailableWindowS},
		{"mem.swap_used_bytes", &r.SwapUsedBytes},
		{"mem.swap_free_bytes", &r.SwapFreeBytes},
		{"cpu.throttle_count", &r.ThrottleCount},
		{"cpu.throttle_cpus", &r.ThrottleCPUs},
	} {
		if v, ok := resourceInt(facts, f.key); ok {
			*f.dst = v
			seen = true
		}
	}
	// RTT is kept only with its target: a reading without the path it measured
	// says nothing about which link it describes.
	if t := facts["net.lan_target"]; rttTargetRE.MatchString(t) {
		avg, okA := resourceMs(facts, "net.ping_ms_avg")
		max, okM := resourceMs(facts, "net.ping_ms_max")
		if okA || okM {
			r.RTTTarget, seen = t, true
			if okA {
				r.RTTAvgMs = avg
			}
			if okM {
				r.RTTMaxMs = max
			}
		}
	}
	if !seen {
		return nil
	}
	return r
}

// rttMsMax bounds an RTT fact: a minute is far past any pong timeout.
const rttMsMax = 60000

var rttTargetRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// resourceMs reads a non-negative, finite millisecond fact up to rttMsMax.
func resourceMs(facts map[string]string, key string) (*float64, bool) {
	s, ok := facts[key]
	if !ok {
		return nil, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || v < 0 || v > rttMsMax {
		return nil, false
	}
	return &v, true
}

var _ model.HostFactsReader = (*Store)(nil)

// migrateHostFacts creates the table holding each host's validated desktop and
// Claude-slot facts. A table of its own keeps fleet_hosts and
// its scan untouched; a host with no row has never reported them.
func migrateHostFacts(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fleet_host_facts (
  hid        TEXT PRIMARY KEY REFERENCES fleet_hosts(hid),
  facts_json TEXT NOT NULL
)`)
	return err
}

func loadHostFacts(ctx context.Context, q queryer, hid string) (model.HostFacts, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT facts_json FROM fleet_host_facts WHERE hid=?`, hid).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return model.HostFacts{}, nil
	}
	if err != nil {
		return model.HostFacts{}, err
	}
	var f model.HostFacts
	if json.Unmarshal([]byte(raw), &f) != nil {
		return model.HostFacts{}, nil // an undecodable row reads as never reported
	}
	return f, nil
}

// applyHostFacts validates the report's desktop and Claude-slot facts and
// stores the merge with the previous ones. It writes only on a change.
func applyHostFacts(ctx context.Context, q queryer, hid string, facts map[string]string, now time.Time) error {
	prev, err := loadHostFacts(ctx, q, hid)
	if err != nil {
		return err
	}
	next := parseHostFacts(prev, facts, now)
	if reflect.DeepEqual(prev, next) {
		return nil
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO fleet_host_facts (hid, facts_json) VALUES (?,?)
ON CONFLICT(hid) DO UPDATE SET facts_json=excluded.facts_json`, hid, string(b))
	return err
}

// HostFacts returns the stored desktop and Claude-slot facts of one host; the
// zero value when it never reported them.
func (s *Store) HostFacts(ctx context.Context, hid string) (model.HostFacts, error) {
	return loadHostFacts(ctx, s.db, hid)
}
