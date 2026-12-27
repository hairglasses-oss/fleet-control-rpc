package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// migrateQueue adds fleet_placements.queue_json (queued
// admission). The column is nullable and no existing
// statement names it, so a controller built before it keeps working on the
// same file: it sees a QUEUED row with an empty decision.chosen and leaves it
// alone.
func migrateQueue(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(fleet_placements)`)
	if err != nil {
		return err
	}
	has := false
	err = collect(rows, func() error {
		var id, nn, pk int
		var name, typ string
		var def any
		if err := rows.Scan(&id, &name, &typ, &nn, &def, &pk); err != nil {
			return err
		}
		has = has || name == "queue_json"
		return nil
	})
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE fleet_placements ADD COLUMN queue_json TEXT`)
	return err
}

// UpdateQueue rewrites the queue block of a QUEUED placement, and its decision
// when dec is non-nil, in one transaction. It is the claim that makes a queue
// pass safe: it applies only while the row is still QUEUED and its stored
// attempts equals wantAttempts, so of two passes that read the same row only
// one wins. ErrNotFound: no such row. ErrBadState: not QUEUED (cancelled, timed
// out or already placed). ErrConflict: attempts moved on, or no queue block.
func (s *Store) UpdateQueue(ctx context.Context, id string, wantAttempts int, q model.QueueBlock, dec *model.Decision) error {
	qb, err := json.Marshal(q)
	if err != nil {
		return err
	}
	var db []byte
	if dec != nil {
		if db, err = json.Marshal(dec); err != nil {
			return err
		}
	}
	return s.withTx(ctx, func(tx queryer) error {
		state, cur, err := queueRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if state != model.PlQueued {
			return fmt.Errorf("placement %q is %s: %w", id, state, model.ErrBadState)
		}
		if cur == nil || cur.Attempts != wantAttempts {
			return fmt.Errorf("placement %q queue attempts moved: %w", id, model.ErrConflict)
		}
		if dec != nil {
			_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET queue_json=?, decision_json=? WHERE placement_id=?`, string(qb), string(db), id)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET queue_json=? WHERE placement_id=?`, string(qb), id)
		}
		return err
	})
}

// EndQueued ends a QUEUED placement that has a queue block in state (FAILED or
// CANCELLED) with the queue's reason, and clears nothing else: a queued row has
// no lease. ErrBadState names the current state in its message when the row is
// not QUEUED; ErrConflict when it carries no queue block.
func (s *Store) EndQueued(ctx context.Context, id, state, reason string, now time.Time) error {
	if state != model.PlFailed && state != model.PlCancelled {
		return fmt.Errorf("store: EndQueued to %q: %w", state, model.ErrBadState)
	}
	return s.withTx(ctx, func(tx queryer) error {
		cur, qb, err := queueRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if cur != model.PlQueued {
			return fmt.Errorf("placement %q is %s: %w", id, cur, model.ErrBadState)
		}
		if qb == nil {
			return fmt.Errorf("placement %q has no queue block: %w", id, model.ErrConflict)
		}
		qb.EndedReason = reason
		b, err := json.Marshal(qb)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE fleet_placements SET state=?, ended_at=?, queue_json=? WHERE placement_id=? AND state='QUEUED'`,
			state, ts(now), string(b), id)
		return err
	})
}

// queueRow reads a placement's state and queue block (nil when it has none).
func queueRow(ctx context.Context, q queryer, id string) (string, *model.QueueBlock, error) {
	var state string
	var raw sql.NullString
	err := q.QueryRowContext(ctx, `SELECT state, queue_json FROM fleet_placements WHERE placement_id=?`, id).Scan(&state, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, fmt.Errorf("placement %q: %w", id, model.ErrNotFound)
	}
	if err != nil {
		return "", nil, err
	}
	if !raw.Valid || raw.String == "" {
		return state, nil, nil
	}
	var qb model.QueueBlock
	if err := json.Unmarshal([]byte(raw.String), &qb); err != nil {
		return "", nil, fmt.Errorf("store: placement %q queue_json: %w", id, err)
	}
	return state, &qb, nil
}
