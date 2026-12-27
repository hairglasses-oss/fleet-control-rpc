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

// migrateProviders creates the table holding each host's provider-walled
// record. It is additive and idempotent: a table of its own,
// no column added to an existing table, so a controller rolled back to a
// build that does not know it keeps opening the same database and simply
// never reads or writes the table.
func migrateProviders(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS fleet_host_providers (
  hid         TEXT PRIMARY KEY REFERENCES fleet_hosts(hid),
  doc_json    TEXT NOT NULL,
  received_at TEXT NOT NULL
)`)
	return err
}

// PutProviders folds one validated report into the host's stored record
// (model.MergeProviders: slots replaced per provider named, handoffs retained
// and merged by id) inside one transaction, so two reports cannot interleave
// their read and write.
func (s *Store) PutProviders(ctx context.Context, hid string, body model.ProvidersBody, now time.Time) error {
	return s.withTx(ctx, func(q queryer) error {
		var prev *model.ProvidersRecord
		var raw string
		err := q.QueryRowContext(ctx, `SELECT doc_json FROM fleet_host_providers WHERE hid=?`, hid).Scan(&raw)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			var p model.ProvidersRecord
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				return fmt.Errorf("store: undecodable provider record for %s: %w", hid, err)
			}
			prev = &p
		}
		next := model.MergeProviders(prev, body, now)
		b, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, `INSERT INTO fleet_host_providers (hid, doc_json, received_at) VALUES (?,?,?)
ON CONFLICT(hid) DO UPDATE SET doc_json=excluded.doc_json, received_at=excluded.received_at`, hid, string(b), ts(now))
		return err
	})
}

// AllProviders returns every stored record by hid. It only reads. A row that
// does not decode is skipped, which reads as never reported (unknown), never
// as a wall.
func (s *Store) AllProviders(ctx context.Context) (map[string]model.ProvidersRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT hid, doc_json FROM fleet_host_providers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]model.ProvidersRecord{}
	for rows.Next() {
		var hid, raw string
		if err := rows.Scan(&hid, &raw); err != nil {
			return nil, err
		}
		var rec model.ProvidersRecord
		if json.Unmarshal([]byte(raw), &rec) != nil {
			continue
		}
		out[hid] = rec
	}
	return out, rows.Err()
}

var _ model.ProviderStore = (*Store)(nil)
