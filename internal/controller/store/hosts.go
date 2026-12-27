package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/probe"
)

var _ model.Store = (*Store)(nil)

const hostCols = `hid, registry_name, ssh_alias, tailnet_ip, magicdns, tag, state, verified_at,
 verify_digest, agent_version, heartbeat_at, state_since, state_reason, iperf3_peer, iperf3_mbps, iperf3_at,
 iperf3_prev_mbps, iperf3_prev_at, state_notify,
 deploy_state, deploy_sha, deploy_committed_at, deploy_timer, deploy_last_trigger, deploy_observed_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanHost(r rowScanner) (model.Host, error) {
	var h model.Host
	var ver, hb, ipeer, iat, ipat sql.NullString
	var dState, dSha, dCommit, dTimer, dTrig, dObs sql.NullString
	var imbps, ipmbps sql.NullFloat64
	var since string
	var notify int
	if err := r.Scan(&h.Hid, &h.RegistryName, &h.SSHAlias, &h.TailnetIP, &h.MagicDNS, &h.Tag, &h.State,
		&ver, &h.VerifyDigest, &h.AgentVersion, &hb, &since, &h.StateReason, &ipeer, &imbps, &iat, &ipmbps, &ipat, &notify,
		&dState, &dSha, &dCommit, &dTimer, &dTrig, &dObs); err != nil {
		return model.Host{}, err
	}
	h.QuietDrain = notify == 0
	var err error
	if h.VerifiedAt, err = parseNullTS(ver); err != nil {
		return model.Host{}, err
	}
	if h.LastHeartbeat, err = parseNullTS(hb); err != nil {
		return model.Host{}, err
	}
	if h.StateSince, err = parseTS(since); err != nil {
		return model.Host{}, err
	}
	at, err := parseNullTS(iat)
	if err != nil {
		return model.Host{}, err
	}
	if imbps.Valid && at != nil {
		h.Iperf3 = &model.Iperf3Sample{Peer: ipeer.String, Mbps: imbps.Float64, At: *at}
		pat, err := parseNullTS(ipat)
		if err != nil {
			return model.Host{}, err
		}
		if ipmbps.Valid && pat != nil {
			v := ipmbps.Float64
			h.Iperf3.PrevMbps, h.Iperf3.PrevAt = &v, pat
		}
	}
	if h.Deploy, err = scanDeploy(dState, dSha, dCommit, dTimer, dTrig, dObs); err != nil {
		return model.Host{}, err
	}
	return h, nil
}

func getHost(ctx context.Context, q queryer, hid string) (model.Host, error) {
	h, err := scanHost(q.QueryRowContext(ctx, "SELECT "+hostCols+" FROM fleet_hosts WHERE hid=?", hid))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Host{}, fmt.Errorf("host %q: %w", hid, model.ErrNotFound)
	}
	return h, err
}

func validHostState(s string) bool {
	switch s {
	case model.HostUnverified, model.HostActive, model.HostDraining, model.HostMobile, model.HostOffline:
		return true
	}
	return false
}

func validAxis(a string) bool {
	switch a {
	case probe.AxisCPU, probe.AxisMem, probe.AxisGPU, probe.AxisHost, probe.AxisNet, probe.AxisSt:
		return true
	}
	return false
}

// EnsureHost inserts the host as unverified/unknown if absent; an existing
// row only has registry_name and ssh_alias refreshed.
func (s *Store) EnsureHost(ctx context.Context, rh model.RegistryHost, now time.Time) error {
	if rh.Hid == "" {
		return fmt.Errorf("store: EnsureHost: empty hid")
	}
	return s.withTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET registry_name=?, ssh_alias=? WHERE hid=?`,
			rh.RegistryName, rh.SSHAlias, rh.Hid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		_, err = q.ExecContext(ctx, `INSERT INTO fleet_hosts (hid, registry_name, ssh_alias, tag, state, state_since, state_reason)
VALUES (?,?,?,?,?,?,?)`, rh.Hid, rh.RegistryName, rh.SSHAlias, model.TagUnknown, model.HostUnverified, ts(now), "registry")
		return err
	})
}

// SetVerification records (or, with nil verifiedAt, clears) the verify receipt.
func (s *Store) SetVerification(ctx context.Context, hid string, verifiedAt *time.Time, digest string, now time.Time) error {
	return s.withTx(ctx, func(q queryer) error {
		var res sql.Result
		var err error
		if verifiedAt == nil {
			res, err = q.ExecContext(ctx, `UPDATE fleet_hosts SET verified_at=NULL, verify_digest='' WHERE hid=?`, hid)
		} else {
			res, err = q.ExecContext(ctx, `UPDATE fleet_hosts SET verified_at=?, verify_digest=? WHERE hid=?`, ts(*verifiedAt), digest, hid)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("host %q: %w", hid, model.ErrNotFound)
		}
		return nil
	})
}

// SetHostState sets state, state_since=now and state_reason, and resets the
// quiet-drain flag (state_notify=1): only SetHostDrain sets it to 0.
func (s *Store) SetHostState(ctx context.Context, hid, state, reason string, now time.Time) error {
	if !validHostState(state) {
		return fmt.Errorf("host state %q: %w", state, model.ErrBadState)
	}
	return s.withTx(ctx, func(q queryer) error {
		res, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1 WHERE hid=?`,
			state, ts(now), reason, hid)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("host %q: %w", hid, model.ErrNotFound)
		}
		return nil
	})
}

// SetHostDrain drains an active host with the quiet flag from notify (nil =
// notify), or, on a host already draining, changes only that flag and only when
// notify is non-nil: state_since and the reason stay, so the notifier's
// per-transition record is not reset. Any other state is model.ErrBadState.
func (s *Store) SetHostDrain(ctx context.Context, hid, reason string, notify *bool, now time.Time) error {
	return s.withTx(ctx, func(q queryer) error {
		h, err := getHost(ctx, q, hid)
		if err != nil {
			return err
		}
		flag := 1
		if notify != nil && !*notify {
			flag = 0
		}
		switch h.State {
		case model.HostDraining:
			if notify == nil {
				return nil
			}
			_, err = q.ExecContext(ctx, `UPDATE fleet_hosts SET state_notify=? WHERE hid=?`, flag, hid)
		case model.HostActive:
			_, err = q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=? WHERE hid=?`,
				model.HostDraining, ts(now), reason, flag, hid)
		default:
			return fmt.Errorf("host %q is %s: %w", hid, h.State, model.ErrBadState)
		}
		return err
	})
}

// probeDigest is the first 16 hex chars of sha256 over the canonical JSON of
// the report (encoding/json sorts map keys, so the encoding is stable).
func probeDigest(r probe.Report) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16], nil
}

func labelValue(l probe.Label) string {
	if l.State == probe.StateUnknown {
		return "unknown:" + l.Reason
	}
	return l.Value
}

// ApplyHostReport applies a probe publication: tag, facts, labels and seats.
func (s *Store) ApplyHostReport(ctx context.Context, rep agent.HostReport, now time.Time) error {
	digest, err := probeDigest(rep.Report)
	if err != nil {
		return err
	}
	tag := rep.Tag
	if tag != model.TagAgentHost && tag != model.TagMobile {
		tag = model.TagUnknown
	}
	return s.withTx(ctx, func(q queryer) error {
		h, err := getHost(ctx, q, rep.Hid)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET tag=? WHERE hid=?`, tag, rep.Hid); err != nil {
			return err
		}
		for fact, col := range map[string]string{"agent_version": "agent_version", "magicdns": "magicdns", "tailnet_ip": "tailnet_ip"} {
			if v, ok := rep.Report.Facts[fact]; ok {
				if _, err := q.ExecContext(ctx, "UPDATE fleet_hosts SET "+col+"=? WHERE hid=?", v, rep.Hid); err != nil {
					return err
				}
			}
		}
		if err := applyHostFacts(ctx, q, rep.Hid, rep.Report.Facts, now); err != nil {
			return err
		}
		if err := applyGitSync(ctx, q, rep.Hid, rep.Report.Facts, now); err != nil {
			return err
		}
		if err := applyCodexWall(ctx, q, rep.Hid, rep.Report.Facts, now); err != nil {
			return err
		}
		if err := applySessMem(ctx, q, rep.Hid, rep.Report.Facts, now); err != nil {
			return err
		}
		if err := applyFailedUnits(ctx, q, rep.Hid, rep.Report.Facts, now); err != nil {
			return err
		}
		if err := applyToolCaps(ctx, q, rep.Hid, rep.Report.Facts, now); err != nil {
			return err
		}
		// The newest observed iperf3 sample, plus the one it replaced when both
		// are on the same non-empty peer (a peer change starts a new path, so
		// prev is cleared). An unknown or skipped run, or a cached result older
		// than the stored one, leaves both in place to age out. SQLite evaluates
		// every SET expression against the row as it was before the update.
		if mbps, at, ok := iperf3Sample(rep.Report.Facts, now); ok {
			peer := iperf3Peer(rep.Report.Facts)
			res, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET
 iperf3_prev_mbps=CASE WHEN iperf3_peer=? AND ?<>'' THEN iperf3_mbps END,
 iperf3_prev_at=CASE WHEN iperf3_peer=? AND ?<>'' THEN iperf3_at END,
 iperf3_peer=?, iperf3_mbps=?, iperf3_at=?
 WHERE hid=? AND (iperf3_at IS NULL OR iperf3_at < ?)`,
				peer, peer, peer, peer, peer, mbps, ts(at), rep.Hid, ts(at))
			if err != nil {
				return err
			}
			// Only a sample the UPDATE accepted is new: a heartbeat re-sending
			// the stored one, or an older cached result, matches no row and
			// adds nothing to the per-path history.
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n > 0 {
				if err := recordIperf3Sample(ctx, q, rep.Hid, peer, mbps, at, now); err != nil {
					return err
				}
			}
		}
		if err := applyDeployFacts(ctx, q, rep.Hid, rep.Report.Facts, rep.Report.ObservedAt, now); err != nil {
			return err
		}
		isMobile := tag == model.TagMobile
		alwaysOn := false
		for _, l := range rep.Report.Labels {
			if l.Axis == "host" && l.State != probe.StateUnknown {
				switch l.Value {
				case "mobile":
					isMobile = true
				case "alwayson":
					alwaysOn = true
				}
			}
		}
		state, reason := h.State, h.StateReason
		if isMobile && h.State == model.HostActive {
			if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1 WHERE hid=?`,
				model.HostMobile, ts(now), MobileReason, rep.Hid); err != nil {
				return err
			}
			state, reason = model.HostMobile, MobileReason
		} else if !isMobile && alwaysOn && h.State == model.HostMobile && h.StateReason == MobileReason &&
			tag == model.TagAgentHost && h.VerifiedAt != nil && now.Sub(h.StateSince) >= MobileClearAfter {
			// The only way out of a probe-set mobile state. Until recently there
			// was none: node-3 read mobile from one 8:56:30 PM PST probe and stayed
			// out of placement though every later probe read host=alwayson.
			// Only a mobile this signal set is lifted, and only after it has
			// held MobileClearAfter, so a host flapping on and off AC is not
			// toggled every probe.
			if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1 WHERE hid=?`,
				model.HostActive, ts(now), mobileClearReason, rep.Hid); err != nil {
				return err
			}
			state, reason = model.HostActive, mobileClearReason
		}
		if err := applyRelayDrain(ctx, q, rep.Hid, tag, state, reason, netLabel(rep.Report.Labels), now); err != nil {
			return err
		}

		// Labels: replace the whole set.
		if _, err := q.ExecContext(ctx, `DELETE FROM fleet_host_labels WHERE hid=?`, rep.Hid); err != nil {
			return err
		}
		var pairs []string
		for _, l := range rep.Report.Labels {
			if !validAxis(l.Axis) {
				return fmt.Errorf("store: label axis %q is not one of cpu mem gpu host net st", l.Axis)
			}
			v := labelValue(l)
			if _, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO fleet_host_labels (hid, axis, value, observed_at, probe_digest)
VALUES (?,?,?,?,?)`, rep.Hid, l.Axis, v, ts(rep.Report.ObservedAt), digest); err != nil {
				return err
			}
			pairs = append(pairs, l.Axis+"="+v)
		}
		sort.Strings(pairs)
		classSet := strings.Join(pairs, ",")

		// Seats: republish slots 0..Count-1, retire or drop the rest.
		count := rep.Report.Seats.Count
		if count < 0 {
			count = 0
		}
		if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET seats_total=? WHERE hid=?`, count, rep.Hid); err != nil {
			return err
		}
		for slot := 0; slot < count; slot++ {
			if _, err := q.ExecContext(ctx, `INSERT INTO fleet_host_seats (hid, slot_index, class_set, published_at, retired)
VALUES (?,?,?,?,0)
ON CONFLICT(hid, slot_index) DO UPDATE SET class_set=excluded.class_set, published_at=excluded.published_at, retired=0`,
				rep.Hid, slot, classSet, ts(now)); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, `UPDATE fleet_host_seats SET retired=1
WHERE hid=? AND slot_index>=? AND EXISTS (SELECT 1 FROM fleet_host_leases l WHERE l.hid=fleet_host_seats.hid AND l.slot_index=fleet_host_seats.slot_index)`,
			rep.Hid, count); err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, `DELETE FROM fleet_host_seats
WHERE hid=? AND slot_index>=? AND NOT EXISTS (SELECT 1 FROM fleet_host_leases l WHERE l.hid=fleet_host_seats.hid AND l.slot_index=fleet_host_seats.slot_index)`,
			rep.Hid, count)
		return err
	})
}

// Host returns one host row.
func (s *Store) Host(ctx context.Context, hid string) (model.Host, error) {
	return getHost(ctx, s.db, hid)
}

func snapshot(ctx context.Context, q queryer, hid string) (model.HostSnapshot, error) {
	h, err := getHost(ctx, q, hid)
	if err != nil {
		return model.HostSnapshot{}, err
	}
	snap := model.HostSnapshot{Host: h, Labels: map[string]model.Label{}}
	if err := q.QueryRowContext(ctx, `SELECT load1, nproc, seats_total FROM fleet_hosts WHERE hid=?`, hid).
		Scan(&snap.Load1, &snap.NProc, &snap.SeatsTotal); err != nil {
		return model.HostSnapshot{}, err
	}
	if snap.Pressure, err = readPressure(ctx, q, hid); err != nil {
		return model.HostSnapshot{}, err
	}
	rows, err := q.QueryContext(ctx, `SELECT axis, value, observed_at, probe_digest FROM fleet_host_labels WHERE hid=? ORDER BY axis`, hid)
	if err != nil {
		return model.HostSnapshot{}, err
	}
	if err := collect(rows, func() error {
		var l model.Label
		var obs string
		if err := rows.Scan(&l.Axis, &l.Value, &obs, &l.ProbeDigest); err != nil {
			return err
		}
		t, err := parseTS(obs)
		if err != nil {
			return err
		}
		l.ObservedAt = t
		snap.Labels[l.Axis] = l
		return nil
	}); err != nil {
		return model.HostSnapshot{}, err
	}
	rows, err = q.QueryContext(ctx, `SELECT slot_index, class_set, published_at, retired FROM fleet_host_seats WHERE hid=? ORDER BY slot_index`, hid)
	if err != nil {
		return model.HostSnapshot{}, err
	}
	if err := collect(rows, func() error {
		sd := model.Seat{Hid: hid}
		var pub string
		var retired int
		if err := rows.Scan(&sd.SlotIndex, &sd.ClassSet, &pub, &retired); err != nil {
			return err
		}
		t, err := parseTS(pub)
		if err != nil {
			return err
		}
		sd.PublishedAt = t
		sd.Retired = retired != 0
		snap.Seats = append(snap.Seats, sd)
		return nil
	}); err != nil {
		return model.HostSnapshot{}, err
	}
	snap.Leases, err = unreleasedLeases(ctx, q, hid)
	if err != nil {
		return model.HostSnapshot{}, err
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM fleet_host_seats s
WHERE s.hid=? AND `+availableSeatPredicate, hid).Scan(&snap.SeatsFree); err != nil {
		return model.HostSnapshot{}, err
	}
	return snap, nil
}

// Snapshot reads everything placement needs about one host in one transaction.
func (s *Store) Snapshot(ctx context.Context, hid string) (model.HostSnapshot, error) {
	var out model.HostSnapshot
	err := s.withTx(ctx, func(q queryer) (err error) {
		out, err = snapshot(ctx, q, hid)
		return err
	})
	return out, err
}

// Snapshots returns a snapshot of every host ordered by hid.
func (s *Store) Snapshots(ctx context.Context) ([]model.HostSnapshot, error) {
	var out []model.HostSnapshot
	err := s.withTx(ctx, func(q queryer) error {
		rows, err := q.QueryContext(ctx, `SELECT hid FROM fleet_hosts ORDER BY hid`)
		if err != nil {
			return err
		}
		var hids []string
		if err := collect(rows, func() error {
			var h string
			if err := rows.Scan(&h); err != nil {
				return err
			}
			hids = append(hids, h)
			return nil
		}); err != nil {
			return err
		}
		for _, h := range hids {
			sn, err := snapshot(ctx, q, h)
			if err != nil {
				return err
			}
			out = append(out, sn)
		}
		return nil
	})
	return out, err
}

// MarkOffline moves active or draining hosts with no recent heartbeat to
// offline and returns their hids.
func (s *Store) MarkOffline(ctx context.Context, now time.Time) ([]string, error) {
	var changed []string
	err := s.withTx(ctx, func(q queryer) error {
		rows, err := q.QueryContext(ctx, `SELECT hid, heartbeat_at FROM fleet_hosts WHERE state IN (?,?) ORDER BY hid`,
			model.HostActive, model.HostDraining)
		if err != nil {
			return err
		}
		type cand struct {
			hid string
			hb  sql.NullString
		}
		var cands []cand
		if err := collect(rows, func() error {
			var c cand
			if err := rows.Scan(&c.hid, &c.hb); err != nil {
				return err
			}
			cands = append(cands, c)
			return nil
		}); err != nil {
			return err
		}
		for _, c := range cands {
			hb, err := parseNullTS(c.hb)
			if err != nil {
				return err
			}
			if hb != nil && now.Sub(*hb) <= model.HostOfflineAfter {
				continue
			}
			if _, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET state=?, state_since=?, state_reason=?, state_notify=1 WHERE hid=?`,
				model.HostOffline, ts(now), "no heartbeat", c.hid); err != nil {
				return err
			}
			changed = append(changed, c.hid)
		}
		return nil
	})
	return changed, err
}
