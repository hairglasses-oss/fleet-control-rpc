package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// TestHostsIperf3Path: a stored sample renders as one hid -> peer path with
// its age and the 2 h fresh rule; a host with none has no iperf3 key at all.
func TestHostsIperf3Path(t *testing.T) {
	r := newRig(t, &fakeLauncher{})
	// The rig's clock reads 2026-11-08T01:30:00Z (TestGetHostsShape).
	at := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	old := time.Date(2026, 11, 7, 23, 0, 0, 0, time.UTC)
	prevMbps := 250.32
	r.store.snaps = []model.HostSnapshot{
		{Host: model.Host{
			Hid: "node-1", RegistryName: "studio-host", Tag: model.TagAgentHost, State: model.HostUnverified,
			Iperf3: &model.Iperf3Sample{Peer: "studio-host-2", Mbps: 3.7, At: at, PrevMbps: &prevMbps, PrevAt: &old},
		}},
		{Host: model.Host{
			Hid: "node-2", RegistryName: "studio-host-2", Tag: model.TagAgentHost, State: model.HostUnverified,
			Iperf3: &model.Iperf3Sample{Peer: "studio-host", Mbps: 5.64, At: old},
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
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || len(doc.Hosts) != 3 {
		t.Fatalf("doc %v %s", err, w.Body.String())
	}
	want := []string{
		`{"peer":"studio-host-2","mbps":3.7,"at":"2026-11-08T01:00:00Z","age_s":1800,"fresh":true,"prev_mbps":250.32,"prev_at":"2026-11-07T23:00:00Z"}`,
		`{"peer":"studio-host","mbps":5.64,"at":"2026-11-07T23:00:00Z","age_s":9000,"fresh":false}`,
	}
	for i, wnt := range want {
		if got := string(doc.Hosts[i]["iperf3"]); got != wnt {
			t.Fatalf("host %d iperf3 = %s, want %s", i, got, wnt)
		}
	}
	if _, ok := doc.Hosts[2]["iperf3"]; ok {
		t.Fatalf("host without a sample has an iperf3 key: %s", doc.Hosts[2]["iperf3"])
	}
}
