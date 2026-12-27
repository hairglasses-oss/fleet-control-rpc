package probe

import "time"

// Schema is the version string of the probe report.
const Schema = "fleet.probe.v1"

// Axis names, one label per axis per host (the fleet standard, Resource classes).
const (
	AxisCPU  = "cpu"
	AxisMem  = "mem"
	AxisGPU  = "gpu"
	AxisHost = "host"
	AxisNet  = "net"
	AxisSt   = "st"
)

// Label states. Unknown never matches a placement request.
const (
	StateObserved = "observed"
	StateUnknown  = "unknown"
)

// Label is one axis reading with the evidence it rests on.
type Label struct {
	Axis     string            `json:"axis"`
	Value    string            `json:"value"`            // e.g. perf, l, cuda:24, alwayson, direct, local,home
	State    string            `json:"state"`            // observed | unknown
	Reason   string            `json:"reason,omitempty"` // why unknown, or the rule that fired
	Evidence map[string]string `json:"evidence,omitempty"`
}

// Seats is the published seat count and the inputs that produced it.
type Seats struct {
	Count         int    `json:"count"`
	MemAvailableB int64  `json:"mem_available_bytes"`
	NProc         int    `json:"nproc"`
	SeatBytes     int64  `json:"seat_bytes"` // 12 GiB default until Phase 0 p95 RSS replaces it
	Rule          string `json:"rule"`
	State         string `json:"state"`
	Reason        string `json:"reason,omitempty"`
}

// Report is what the probe emits and what fleet-host-agent publishes.
type Report struct {
	Schema     string            `json:"schema"`
	Host       string            `json:"host"`
	ObservedAt time.Time         `json:"observed_at"`
	Labels     []Label           `json:"labels"`
	Seats      Seats             `json:"seats"`
	Facts      map[string]string `json:"facts,omitempty"` // raw facts worth keeping (model, kernel, os id)
	Errors     []string          `json:"errors,omitempty"`
}

// DefaultSeatBytes is the standard's stated default, not a measurement.
const DefaultSeatBytes int64 = 12 << 30

func unknown(axis, reason string) Label {
	return Label{Axis: axis, Value: "", State: StateUnknown, Reason: reason}
}

func observed(axis, value, reason string, ev map[string]string) Label {
	return Label{Axis: axis, Value: value, State: StateObserved, Reason: reason, Evidence: ev}
}
