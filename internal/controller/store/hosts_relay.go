package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

// The relay trigger (the fleet standard, Preemption and drain: "a host
// entering host=mobile (unplugged, lid event, tailscale status relay for 10
// min) is drained"). Until recently it was a Grafana alert only.
const (
	// RelayDrainAfter is how long an observed net=relay must persist before an
	// active agent-host is drained.
	RelayDrainAfter = 10 * time.Minute
	// RelayDrainReason is the state_reason a relay drain writes. Only a drain
	// carrying exactly this reason is ever undrained automatically, so an
	// operator's drain (POST /v1/hosts/<hid>/drain) is never lifted by a probe.
	RelayDrainReason = "net=relay 10m"
	// RelayUndrainProbes is how many consecutive direct (or lan) reports lift a
	// relay drain.
	RelayUndrainProbes = 2
	// relayUndrainReason is written when a relay drain is lifted.
	relayUndrainReason = "net direct again after relay drain"
	// MobileReason is the state_reason a probe-set mobile state carries; only
	// a mobile state with exactly this reason is ever lifted automatically.
	MobileReason = "probe tag mobile"
	// MobileClearAfter is how long a probe-set mobile state holds before a
	// report reading host=alwayson (verified agent-host) returns it to active.
	MobileClearAfter = 5 * time.Minute
	// mobileClearReason is written when a probe-set mobile state is lifted.
	mobileClearReason = "probe host alwayson again after mobile"
)

// netLabel returns the observed net value, or "" when the report has no
// observed net label (unknown or absent: neither starts nor clears a streak).
func netLabel(labels []probe.Label) string {
	for _, l := range labels {
		if l.Axis == probe.AxisNet && l.State == probe.StateObserved {
			return l.Value
		}
	}
	return ""
}

// applyRelayDrain updates the per-host relay finance-pc for one report and
// drains or undrains the host. state and reason are the host's after this
// report's own transitions (the mobile one). A drain tells sessions (state_notify=1).
func applyRelayDrain(ctx context.Context, q queryer, hid, tag, state, reason, net string, now time.Time) error {
	var since sql.NullString
	var streak int
	if err := q.QueryRowContext(ctx, `SELECT net_relay_since, net_direct_streak FROM fleet_hosts WHERE hid=?`, hid).Scan(&since, &streak); err != nil {
		return err
	}
	switch net {
	case "relay":
		if !since.Valid {
			if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET net_relay_since=?, net_direct_streak=0 WHERE hid=?`, ts(now), hid); err != nil {
				return err
			}
			return nil
		}
		if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET net_direct_streak=0 WHERE hid=?`, hid); err != nil {
			return err
		}
		start, err := parseTS(since.String)
		if err != nil {
			return err
		}
		if tag == model.TagAgentHost && state == model.HostActive && now.Sub(start) >= RelayDrainAfter {
			_, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1 WHERE hid=?`,
				model.HostDraining, ts(now), RelayDrainReason, hid)
			return err
		}
		return nil
	case "direct", "lan":
		streak++
		if state == model.HostDraining && reason == RelayDrainReason && streak >= RelayUndrainProbes {
			_, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1, net_relay_since=NULL, net_direct_streak=0 WHERE hid=?`,
				model.HostActive, ts(now), relayUndrainReason, hid)
			return err
		}
		_, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET net_relay_since=NULL, net_direct_streak=? WHERE hid=?`, streak, hid)
		return err
	}
	return nil
}
