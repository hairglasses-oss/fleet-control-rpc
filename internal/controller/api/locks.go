package api

import (
	"context"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// JobGater is implemented by a Store that keeps job exit receipts and can
// return a gate job's gate block. Optional: without it GET
// /v1/placements/{id} shows no gate.
type JobGater interface {
	JobGate(ctx context.Context, placementID string) (*accounting.Gate, error)
}

// RepoLocker is implemented by a Store that can answer who holds
// lock:repo:<name>. It is optional: a Store without it enforces no repo lock.
type RepoLocker interface {
	RepoLockHolder(ctx context.Context, repo string, now time.Time) (string, error)
}

// ScopeClaimer is implemented by a Store that can list held write-scope
// claims. It is optional: a Store without it enforces no scope claims.
type ScopeClaimer interface {
	ScopeClaims(ctx context.Context, now time.Time) ([]model.ScopeClaim, error)
}
