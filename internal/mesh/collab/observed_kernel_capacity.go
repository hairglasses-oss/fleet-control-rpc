package collab

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh"
)

type kernelCapacity struct {
	CPU, Memory, IO, AvailablePercent, AvailableGiB float64
	hasPercent                                      bool
	Refusal                                         string
}

func decodeKernelCapacity(data []byte, now time.Time) (map[string]kernelCapacity, error) {
	var doc struct {
		Schema string                     `json:"schema"`
		Time   float64                    `json:"ts"`
		Stale  float64                    `json:"stale_s"`
		Hosts  map[string]json.RawMessage `json:"hosts"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc.Schema != "hg-psi-fleet/v1" || doc.Stale <= 0 || doc.Time <= 0 || doc.Hosts == nil {
		return nil, errors.New("invalid hg-psi fleet snapshot")
	}
	seconds := float64(now.UnixMilli()) / 1000
	fresh := func(ts float64) bool { return ts > 0 && ts <= seconds && seconds-ts <= doc.Stale }
	percent := func(v *float64) bool { return v != nil && *v >= 0 && *v <= 100 }
	out := make(map[string]kernelCapacity, len(doc.Hosts))
	for raw, data := range doc.Hosts {
		name, _ := CanonicalHostAndRole(raw)
		var row struct {
			Fresh     bool     `json:"fresh"`
			OK        bool     `json:"psi_ok"`
			CPU       *float64 `json:"cpu_psi_avg10"`
			Memory    *float64 `json:"mem_psi_avg10"`
			IO        *float64 `json:"io_psi_avg10"`
			Available *float64 `json:"mem_avail_pct"`
			Record    struct {
				Time float64 `json:"ts"`
			} `json:"record"`
		}
		var sample kernelCapacity
		_, seen := out[name]
		switch {
		case name == "":
			continue
		case seen:
			sample.Refusal = "ambiguous_capacity_sample"
		case json.Unmarshal(data, &row) != nil:
			sample.Refusal = "invalid_capacity_sample"
		case !fresh(doc.Time) || !row.Fresh || !fresh(row.Record.Time):
			sample.Refusal = "stale_capacity_sample"
		case !row.OK || !percent(row.CPU) || !percent(row.Memory) || !percent(row.IO) || !percent(row.Available):
			sample.Refusal = "incomplete_capacity_sample"
		default:
			sample = kernelCapacity{CPU: *row.CPU, Memory: *row.Memory, IO: *row.IO, AvailablePercent: *row.Available, hasPercent: true}
		}
		out[name] = sample
	}
	return out, nil
}

func observedCapacityRefusal(host string, samples map[string]kernelCapacity, runningSpots map[string]bool) string {
	name, role := CanonicalHostAndRole(host)
	switch role {
	case mesh.RoleAssociateConsented, mesh.RoleAssociateObserveOnly:
		return "associate_planning_only"
	case "gcp_spot":
		if runningSpots == nil {
			return "spot_inventory_unknown"
		}
		if !runningSpots[name] {
			return "spot_not_running_or_absent"
		}
	case mesh.RoleStudio:
	default:
		return "host_not_compute_target"
	}
	sample, ok := samples[name]
	switch {
	case !ok:
		return "capacity_sample_missing"
	case sample.Refusal != "":
		return sample.Refusal
	case sample.AvailablePercent <= 0 && sample.AvailableGiB <= 0:
		return "no_available_memory"
	case sample.Memory >= 20 || sample.IO >= 45 || sample.CPU >= 75:
		return "psi_pressure_clamped"
	default:
		return ""
	}
}

func eligibleRankedPeer(peer MatchedPeer, ranks map[string]HostCapacity) bool {
	rank, exists := ranks[peer.Host]
	if !exists || !peer.Eligible || rank.Host != peer.Host || rank.Role != peer.Role {
		return false
	}
	if peer.Role == mesh.RoleAssociateConsented || peer.Role == mesh.RoleAssociateObserveOnly {
		return rank.RefusalReason == "associate_planning_only"
	}
	return rank.Eligible
}

func decodeLegacyKernelCapacity(data []byte) map[string]kernelCapacity {
	var doc struct {
		Hosts map[string]struct {
			CPU       *float64 `json:"cpu_some"`
			Memory    *float64 `json:"mem_some"`
			IO        *float64 `json:"io_some"`
			Available *float64 `json:"mem_avail_gib"`
		} `json:"hosts"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	rows := make(map[string]kernelCapacity, len(doc.Hosts))
	for host, row := range doc.Hosts {
		name, _ := CanonicalHostAndRole(host)
		if _, exists := rows[name]; exists {
			rows[name] = kernelCapacity{Refusal: "ambiguous_capacity_sample"}
			continue
		}
		valid := func(p *float64) bool { return p != nil && *p >= 0 && *p <= 100 }
		if !valid(row.CPU) || !valid(row.Memory) || !valid(row.IO) || row.Available == nil || *row.Available < 0 {
			rows[name] = kernelCapacity{Refusal: "incomplete_capacity_sample"}
			continue
		}
		rows[name] = kernelCapacity{CPU: *row.CPU, Memory: *row.Memory, IO: *row.IO, AvailableGiB: *row.Available}
	}
	return rows
}
