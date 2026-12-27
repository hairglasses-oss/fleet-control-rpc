package place

import (
	"context"
	"fmt"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// VerificationStore is the slice of the controller store SyncVerification
// needs.
type VerificationStore interface {
	Snapshots(ctx context.Context) ([]model.HostSnapshot, error)
	SetVerification(ctx context.Context, hid string, verifiedAt *time.Time, digest string, now time.Time) error
	SetHostState(ctx context.Context, hid, state, reason string, now time.Time) error
}

// SyncVerification brings each host's verified_at, verify_digest and the
// unverified/active state in line with its verify receipt (verified_at
// comes from the receipt). read returns the receipt for a host id under the
// controller's receipt policy.
//
//   - receipt OK:  record verified_at and digest if they differ; a host in
//     state unverified becomes active.
//   - receipt not OK: clear verified_at if set; an active host becomes
//     unverified with the receipt's reason.
//
// Draining, mobile and offline hosts keep their state: those transitions
// belong to drain, tagging and heartbeats. Nothing is written when nothing
// changed. It returns one line per change, for the controller log.
func SyncVerification(ctx context.Context, st VerificationStore, read func(hid string) Receipt, now time.Time) ([]string, error) {
	snaps, err := st.Snapshots(ctx)
	if err != nil {
		return nil, fmt.Errorf("verify sync: snapshots: %w", err)
	}
	var lines []string
	for _, s := range snaps {
		h := s.Host
		rc := read(h.Hid)
		if rc.OK {
			if h.VerifiedAt == nil || !h.VerifiedAt.Equal(rc.VerifiedAt) || h.VerifyDigest != rc.Digest {
				at := rc.VerifiedAt
				if err := st.SetVerification(ctx, h.Hid, &at, rc.Digest, now); err != nil {
					return lines, fmt.Errorf("verify sync: %s: %w", h.Hid, err)
				}
				lines = append(lines, fmt.Sprintf("verify: %s verified_at=%s digest=%s", h.Hid, at.Format(time.RFC3339), rc.Digest))
			}
			if h.State == model.HostUnverified {
				reason := "receipt PASS"
				if rc.Waiver != "" {
					reason = "receipt " + rc.Waiver
				}
				if err := st.SetHostState(ctx, h.Hid, model.HostActive, reason, now); err != nil {
					return lines, fmt.Errorf("verify sync: %s: %w", h.Hid, err)
				}
				lines = append(lines, fmt.Sprintf("verify: %s unverified -> active (%s)", h.Hid, reason))
			}
			continue
		}
		reason := rc.Reason
		if reason == "" {
			reason = "receipt not ok"
		}
		if h.VerifiedAt != nil {
			if err := st.SetVerification(ctx, h.Hid, nil, "", now); err != nil {
				return lines, fmt.Errorf("verify sync: %s: %w", h.Hid, err)
			}
			lines = append(lines, fmt.Sprintf("verify: %s verified_at cleared (%s)", h.Hid, reason))
		}
		if h.State == model.HostActive {
			if err := st.SetHostState(ctx, h.Hid, model.HostUnverified, "receipt: "+reason, now); err != nil {
				return lines, fmt.Errorf("verify sync: %s: %w", h.Hid, err)
			}
			lines = append(lines, fmt.Sprintf("verify: %s active -> unverified (%s)", h.Hid, reason))
		}
	}
	return lines, nil
}
