package api

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// diskStore adds host facts to the gauge rig's store.
type diskStore struct {
	*gaugeStore
	facts map[string]model.HostFacts
}

func (d *diskStore) HostFacts(_ context.Context, hid string) (model.HostFacts, error) {
	return d.facts[hid], nil
}

func disk(at time.Time, mounts ...model.DiskMount) model.HostFacts {
	return model.HostFacts{Resources: &model.HostResources{ObservedAt: at, Disk: mounts}}
}

func mount(name string, size, avail int64) model.DiskMount {
	return model.DiskMount{Name: name, FSType: "btrfs", SizeBytes: size, AvailBytes: avail}
}

func diskRig(t *testing.T) *rig {
	t.Helper()
	r := gaugeRig(t, heartbeatSnaps(), nil)
	fresh, old := t0.Add(-2*time.Minute), t0.Add(-ResourcesFreshFor-time.Second)
	r.srv.Store = &diskStore{gaugeStore: r.srv.Store.(*gaugeStore), facts: map[string]model.HostFacts{
		"node-1":   disk(fresh, mount("root", 1000, 500), mount("data", 1000, 80)),                  // data 8%: low; min 0.08
		"node-2":   disk(fresh, mount("root", 1000, 100)),                                           // exactly 10%: not low
		"node-3":   disk(old, mount("root", 1000, 1)),                                               // stale: not counted
		"node-4":   {Resources: &model.HostResources{ObservedAt: fresh, SwapUsedBytes: diskI64(5)}}, // no disk: not reporting
		"lap":      disk(fresh, mount("root", 1000, 900)),
		"laptop-1": disk(fresh, mount("root", 1000, 0)), // excluded: counted nowhere
	}}
	return r
}

func TestHostCountsDisk(t *testing.T) {
	got := counts(t, diskRig(t))
	if want := map[string]int64{"alwayson": 2, "mobile": 1}; !reflect.DeepEqual(got.DiskReporting, want) {
		t.Errorf("reporting %v want %v", got.DiskReporting, want)
	}
	if want := map[string]int64{"alwayson": 1}; !reflect.DeepEqual(got.DiskLow, want) {
		t.Errorf("low %v want %v", got.DiskLow, want)
	}
	if want := map[string]float64{"alwayson": 0.08, "mobile": 0.9}; !reflect.DeepEqual(got.DiskFreeRatioMin, want) {
		t.Errorf("min %v want %v", got.DiskFreeRatioMin, want)
	}
}

func TestDiskGaugesMetricsExactLines(t *testing.T) {
	body := diskRig(t).do("GET", "/metrics", addrNode2, nil).Body.String()
	fams := []string{"fleet_hosts_disk_reporting", "fleet_hosts_disk_low", "fleet_host_disk_free_ratio_min"}
	want := []string{
		`fleet_hosts_disk_reporting{host_class="alwayson"} 2`,
		`fleet_hosts_disk_reporting{host_class="mobile"} 1`,
		`fleet_hosts_disk_reporting{host_class="unknown"} 0`,
		`fleet_hosts_disk_low{host_class="alwayson"} 1`,
		`fleet_hosts_disk_low{host_class="mobile"} 0`,
		`fleet_hosts_disk_low{host_class="unknown"} 0`,
		`fleet_host_disk_free_ratio_min{host_class="alwayson"} 0.08`,
		`fleet_host_disk_free_ratio_min{host_class="mobile"} 0.9`,
	}
	if got := metricLines(body, fams...); !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, f := range fams {
		if !strings.Contains(body, "# TYPE "+f+" gauge\n") {
			t.Errorf("%s lacks TYPE gauge", f)
		}
	}
	// A store without host facts: counts zero, ratio family absent.
	plain := metricLines(gaugeRig(t, heartbeatSnaps(), nil).do("GET", "/metrics", addrNode2, nil).Body.String(), "fleet_host_disk_free_ratio_min", "fleet_hosts_disk_low")
	if len(plain) != 3 || strings.Contains(strings.Join(plain, "\n"), "ratio") {
		t.Fatalf("no-facts case: %v", plain)
	}
}

func TestHostsResourcesView(t *testing.T) {
	r := diskRig(t)
	_, hosts, _ := getHostsDoc(t, r)
	by := map[string]map[string]json.RawMessage{}
	for _, h := range hosts {
		var hid string
		_ = json.Unmarshal(h["hid"], &hid)
		by[hid] = h
	}
	var node1, node3 resourcesView
	if json.Unmarshal(by["node-1"]["resources"], &node1) != nil || json.Unmarshal(by["node-3"]["resources"], &node3) != nil {
		t.Fatalf("resources missing: %s / %s", by["node-1"]["resources"], by["node-3"]["resources"])
	}
	if node1.Stale || len(node1.Disk) != 2 || node1.Disk[1].Name != "data" || node1.Disk[1].FreeRatio != 0.08 || !node1.Disk[1].Low || node1.Disk[0].Low {
		t.Fatalf("node-1 view %+v", node1)
	}
	if !node3.Stale {
		t.Fatalf("node-3 not stale: %+v", node3)
	}
	if _, ok := by["node-6"]["resources"]; ok {
		t.Fatal("host with no report shows resources")
	}
}

func diskI64(v int64) *int64 { return &v }
