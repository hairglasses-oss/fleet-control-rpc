package store

import (
	"context"
	"database/sql"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/agent"
	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

// pressureColumns hold the PSI "some" averages of the host's last heartbeat.
// NULL means the agent did not report the value (never stored as 0).
var pressureColumns = [][2]string{
	{"psi_cpu_avg10", "REAL"},
	{"psi_cpu_avg60", "REAL"},
	{"psi_mem_avg10", "REAL"},
	{"psi_io_avg10", "REAL"},
}

func nullFloat(p *float64) sql.NullFloat64 {
	if p == nil || *p != *p || *p < 0 || *p > 100 {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}

// storePressure overwrites the host's PSI columns with this heartbeat's
// reading. A heartbeat without one clears them: the previous reading must not
// outlive the heartbeat it came with.
func storePressure(ctx context.Context, q queryer, hid string, p *agent.Pressure) error {
	var c10, c60, m10, i10 sql.NullFloat64
	if p != nil {
		c10, c60, m10, i10 = nullFloat(p.CPUSomeAvg10), nullFloat(p.CPUSomeAvg60), nullFloat(p.MemSomeAvg10), nullFloat(p.IOSomeAvg10)
	}
	_, err := q.ExecContext(ctx, `UPDATE fleet_hosts SET psi_cpu_avg10=?, psi_cpu_avg60=?, psi_mem_avg10=?, psi_io_avg10=? WHERE hid=?`,
		c10, c60, m10, i10, hid)
	return err
}

func readPressure(ctx context.Context, q queryer, hid string) (model.Pressure, error) {
	var c10, c60, m10, i10 sql.NullFloat64
	if err := q.QueryRowContext(ctx, `SELECT psi_cpu_avg10, psi_cpu_avg60, psi_mem_avg10, psi_io_avg10 FROM fleet_hosts WHERE hid=?`, hid).
		Scan(&c10, &c60, &m10, &i10); err != nil {
		return model.Pressure{}, err
	}
	ptr := func(n sql.NullFloat64) *float64 {
		if !n.Valid {
			return nil
		}
		v := n.Float64
		return &v
	}
	return model.Pressure{CPUSomeAvg10: ptr(c10), CPUSomeAvg60: ptr(c60), MemSomeAvg10: ptr(m10), IOSomeAvg10: ptr(i10)}, nil
}
