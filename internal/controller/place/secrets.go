package place

import (
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// secretReason is the eligibility verdict for a request whose env carries
// op:// references; "" when the host can resolve them or the request
// has none. The host agent resolves references with `op-sa run`, so the host
// must report its op-sa route ready (secret.op_sa.ready=yes) in fresh tool
// facts. Absent, stale or unknown facts reject: an unproven route is not
// evidence the route works, and the agent would refuse the launch anyway.
func secretReason(snap model.HostSnapshot, req model.Request, now time.Time) string {
	if !(agent.LaunchSpec{Env: req.Env}).HasSecretRefs() {
		return ""
	}
	t := snap.Tools
	switch {
	case t == nil:
		return "op:// env: secret facts absent"
	case !t.Fresh(now):
		return "op:// env: secret facts stale " + ageString(now.Sub(t.ReceivedAt))
	case t.OpSA != model.ToolYes:
		return "op:// env: op-sa not ready (have " + t.OpSA + ": " + t.OpSAReason + ")"
	}
	return ""
}
