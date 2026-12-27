package api

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// floorStore adds the optional model.Iperf3FloorReader to the fake store.
type floorStore struct {
	*fakeStore
	floor   float64
	samples int
	asked   []string // hid/peer of every call
}

func (f *floorStore) Iperf3Floor(_ context.Context, hid, peer string, now time.Time) (model.Iperf3FloorStat, error) {
	f.asked = append(f.asked, hid+"/"+peer)
	// The oldest sample is 90 minutes before the request.
	return model.Iperf3FloorStat{Mbps: f.floor, Samples: f.samples, Oldest: now.Add(-90 * time.Minute)}, nil
}

// TestHostsIperf3Floor: the floor rides inside the iperf3 object only with two
// or more samples; existing fields keep their names and values.
func TestHostsIperf3Floor(t *testing.T) {
	for _, c := range []struct {
		name    string
		samples int
		want    string
	}{
		{"two samples", 2, `{"peer":"studio-host-2","mbps":3.7,"at":"2026-11-08T01:00:00Z","age_s":1800,"fresh":true,"floor_mbps":1.25,"samples":2,"floor_window_s":5400}`},
		{"one sample", 1, `{"peer":"studio-host-2","mbps":3.7,"at":"2026-11-08T01:00:00Z","age_s":1800,"fresh":true}`},
		{"none", 0, `{"peer":"studio-host-2","mbps":3.7,"at":"2026-11-08T01:00:00Z","age_s":1800,"fresh":true}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, &fakeLauncher{})
			fs := &floorStore{fakeStore: r.store, floor: 1.25, samples: c.samples}
			r.srv.Store = fs
			at := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
			r.store.snaps = []model.HostSnapshot{
				{Host: model.Host{
					Hid: "node-1", RegistryName: "studio-host", Tag: model.TagAgentHost, State: model.HostUnverified,
					Iperf3: &model.Iperf3Sample{Peer: "studio-host-2", Mbps: 3.7, At: at},
				}},
				{Host: model.Host{Hid: "node-3", RegistryName: "studio-host-3", Tag: model.TagAgentHost, State: model.HostUnverified}},
			}
			w := r.do("GET", "/v1/hosts", addrMobile, nil)
			if w.Code != 200 {
				t.Fatalf("code %d", w.Code)
			}
			var doc struct {
				Hosts []map[string]json.RawMessage `json:"hosts"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || len(doc.Hosts) != 2 {
				t.Fatalf("doc %v %s", err, w.Body.String())
			}
			if got := string(doc.Hosts[0]["iperf3"]); got != c.want {
				t.Fatalf("iperf3 = %s\nwant     %s", got, c.want)
			}
			if _, ok := doc.Hosts[1]["iperf3"]; ok {
				t.Fatalf("host without a sample has an iperf3 key")
			}
			if len(fs.asked) != 1 || fs.asked[0] != "node-1/studio-host-2" {
				t.Fatalf("floor asked for %v, want only node-1/studio-host-2", fs.asked)
			}
		})
	}
}
