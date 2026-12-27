package discover

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/mesh/conformance"
)

// RegistryRead is one field discovery reads from a registry row: its JSON
// key, the JSON types it may have, and whether a row without it is unusable.
type RegistryRead struct {
	Key      string
	Types    []string
	Required bool
}

// RegistryReads lists every registryEntry field (keep in step with the struct
// in claude.go; TestRegistryReadsMatchStruct fails when they part). Required
// fields are the ones Claude() cannot publish a row without: the pid and its
// start time prove liveness, the session id names it, the socket path delivers.
var RegistryReads = []RegistryRead{
	{Key: "pid", Types: []string{"number"}, Required: true},
	{Key: "sessionId", Types: []string{"string"}, Required: true},
	{Key: "messagingSocketPath", Types: []string{"string"}, Required: true},
	{Key: "procStart", Types: []string{"string"}, Required: true},
	{Key: "name", Types: []string{"string"}},
	{Key: "nameSource", Types: []string{"string"}},
	{Key: "kind", Types: []string{"string"}},
	{Key: "status", Types: []string{"string"}},
	{Key: "cwd", Types: []string{"string"}},
	{Key: "tmux", Types: []string{"string"}},
	{Key: "peerProtocol", Types: []string{"number"}},
	{Key: "spare", Types: []string{"bool"}},
	{Key: "parkedJobId", Types: []string{"string", "null"}},
	{Key: "jobId", Types: []string{"string"}},
}

// CheckRegistryRow returns what in raw would break discovery: a required field
// missing, a read field with another JSON type, or a row that does not decode
// into registryEntry. Keys discovery does not read are not problems (it ignores
// them by design); compare shapes with conformance.Diff to see those.
func CheckRegistryRow(raw []byte) []string {
	shape, err := conformance.Shape(raw)
	if err != nil {
		return []string{"row is not a JSON object: " + err.Error()}
	}
	var probs []string
	for _, f := range RegistryReads {
		t, ok := shape[f.Key]
		if !ok {
			if f.Required {
				probs = append(probs, "missing "+f.Key)
			}
			continue
		}
		if !contains(f.Types, t) {
			probs = append(probs, fmt.Sprintf("%s: got %s, want %s", f.Key, t, strings.Join(f.Types, " or ")))
		}
	}
	var e registryEntry
	if err := json.Unmarshal(raw, &e); err != nil && len(probs) == 0 {
		probs = append(probs, "does not decode into the registry row struct: "+err.Error())
	}
	return probs
}
