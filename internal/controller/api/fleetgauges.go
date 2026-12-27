package api

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// relayRevisionsFreshFor is how recent an ok relay poll must be to count in
// fleet_relay_revisions_distinct.
const relayRevisionsFreshFor = 15 * time.Minute

// hostCounts computes the count-only gauges on /metrics from one snapshot read.
// It reuses newestDeploy/deployFor (deploy states) and the same 2 h freshness
// and floor reads buildHostView uses, so /v1/hosts and /metrics cannot disagree.
// Nothing here keeps a host, peer or revision: only counts and one rate.
func (s *Server) hostCounts(ctx context.Context, now time.Time) (accounting.HostCounts, error) {
	snaps, err := s.visibleSnapshots(ctx)
	if err != nil {
		return accounting.HostCounts{}, err
	}
	out := accounting.HostCounts{
		Deploy: map[string]int64{}, RelayHosts: map[string]int64{}, Iperf3Paths: map[string]int64{},
		States: map[string]int64{}, HeartbeatStale: map[string]int64{}, HeartbeatAgeMax: map[string]float64{},
		DiskFreeRatioMin: map[string]float64{}, DiskLow: map[string]int64{}, DiskReporting: map[string]int64{},
		RTTReporting: map[string]int64{}, RTTMaxMs: map[string]float64{},
		UptimeReporting: map[string]int64{}, UptimeBelowSLO: map[string]int64{}, UptimeRatioMin: map[string]float64{},
	}
	var ups map[string]model.Uptime
	if us, ok := s.Store.(model.UptimeStore); ok {
		if ups, err = us.Uptimes(ctx, UptimeGaugeWindow, now); err != nil {
			return accounting.HostCounts{}, err
		}
	}
	ref := newestDeploy(snaps, now)
	revs := map[string]bool{}
	var floorMin *float64
	fr, hasFloor := s.Store.(model.Iperf3FloorReader)
	hf, hasFacts := s.Store.(model.HostFactsReader)
	for _, sn := range snaps {
		h := sn.Host
		out.Deploy[deployFor(h.Deploy, ref, now).State]++
		heartbeatCounts(&out, sn, s.excluded(h), now)
		if hasFacts && !s.excluded(h) {
			f, err := hf.HostFacts(ctx, h.Hid)
			if err != nil {
				return accounting.HostCounts{}, err
			}
			if ratio, ok := diskFreeRatioMin(f, now); ok {
				class := hostClassOf(sn)
				out.DiskReporting[class]++
				if ratio < DiskLowRatio {
					out.DiskLow[class]++
				}
				if v, seen := out.DiskFreeRatioMin[class]; !seen || ratio < v {
					out.DiskFreeRatioMin[class] = ratio
				}
			}
			if ms, ok := rttFresh(f, now); ok {
				class := hostClassOf(sn)
				out.RTTReporting[class]++
				if v, seen := out.RTTMaxMs[class]; !seen || ms > v {
					out.RTTMaxMs[class] = ms
				}
			}
		}
		if u, ok := ups[h.Hid]; ok && !s.excluded(h) && u.ExpectedMinutes >= UptimeMinExpectedMinutes {
			class := hostClassOf(sn)
			out.UptimeReporting[class]++
			if u.Ratio < accounting.UptimeSLO {
				out.UptimeBelowSLO[class]++
			}
			if v, seen := out.UptimeRatioMin[class]; !seen || u.Ratio < v {
				out.UptimeRatioMin[class] = u.Ratio
			}
		}

		if s.Relay != nil && h.Tag == model.TagAgentHost {
			if _, ex := s.Exclude.Check(h); !ex {
				o, polled := s.Relay.Observation(h.Hid)
				switch {
				case s.relayNotApplicable(h):
					out.RelayHosts["not_applicable"]++
				case !polled:
					out.RelayHosts["never"]++
				case o.Error != "":
					out.RelayHosts["error"]++
				default:
					out.RelayHosts["ok"]++
					if o.Revision != "" && now.Sub(o.ObservedAt) <= relayRevisionsFreshFor {
						revs[o.Revision] = true
					}
				}
			}
		}

		smp := h.Iperf3
		if smp == nil {
			continue
		}
		if now.Sub(smp.At) < accounting.Iperf3FreshWindow {
			out.Iperf3Paths["fresh"]++
			if smp.Mbps < accounting.Iperf3BelowFloorMbps {
				out.Iperf3Paths["below_floor"]++
			}
		} else {
			out.Iperf3Paths["stale"]++
		}
		if hasFloor {
			fl, err := fr.Iperf3Floor(ctx, h.Hid, smp.Peer, now)
			if err != nil {
				return accounting.HostCounts{}, err
			}
			if fl.Samples >= 2 && !math.IsNaN(fl.Mbps) && (floorMin == nil || fl.Mbps < *floorMin) {
				v := fl.Mbps
				floorMin = &v
			}
		}
	}
	out.RelayRevs = int64(len(revs))
	out.Iperf3Floor = floorMin
	return out, nil
}

// excluded reports whether h is a compiled-in or registry exclusion; with no
// exclusion set wired nothing is excluded.
func (s *Server) excluded(h model.Host) bool {
	_, ex := s.Exclude.Check(h)
	return ex
}

// heartbeatCounts adds one host to the state and heartbeat gauges. Excluded
// hosts (teammate and lost machines) are never counted: they run no agent, so
// they would read as permanently stale.
func heartbeatCounts(out *accounting.HostCounts, sn model.HostSnapshot, excluded bool, now time.Time) {
	if excluded {
		return
	}
	h := sn.Host
	if slices.Contains(accounting.HostStateNames, h.State) {
		out.States[h.State]++
	}
	class := hostClassOf(sn)
	if h.LastHeartbeat == nil {
		if h.Tag == model.TagAgentHost {
			out.HeartbeatNever++
		}
		return
	}
	age := now.Sub(*h.LastHeartbeat)
	if age < 0 {
		age = 0
	}
	if age >= accounting.HeartbeatStaleAfter {
		out.HeartbeatStale[class]++
	}
	if v, ok := out.HeartbeatAgeMax[class]; !ok || age.Seconds() > v {
		out.HeartbeatAgeMax[class] = age.Seconds()
	}
}

// hostClassOf is the host's host-axis label, or "unknown".
func hostClassOf(sn model.HostSnapshot) string {
	if l, ok := sn.Labels["host"]; ok && slices.Contains(accounting.HostClassNames, l.Value) {
		return l.Value
	}
	return "unknown"
}
