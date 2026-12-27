package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Host-local auto-next view. The files live only on the host where fcp runs
// (default $HOME/.local/state/auto-next/all, one <sid>.json per session). This code
// only reads them: it never renames, writes or removes anything there.

type flagT = flag.Flag

const (
	defaultAutonextRel = ".local/state/auto-next/all"
	stallAfter         = 3 * time.Minute
	maxRecordBytes     = 1 << 20

	healthOK      = "OK"
	healthStall   = "STALL"
	healthUnknown = "UNKNOWN"
	healthExpired = "EXPIRED"
)

// autonextRecord is the subset of the state file this view reads. A key that is
// missing stays empty or nil: unknown is never defaulted.
type autonextRecord struct {
	State          string
	ExpiresAt      string
	LastTickAt     string
	HoldExtendedMs *float64
}

func parseAutonext(b []byte) (*autonextRecord, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, false
	}
	str := func(k string) string {
		var s string
		if raw, ok := m[k]; ok && json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	r := &autonextRecord{State: str("state"), ExpiresAt: str("expires_at"), LastTickAt: str("last_tick_at")}
	if raw, ok := m["hold_extended_ms"]; ok {
		var f float64
		if json.Unmarshal(raw, &f) == nil {
			r.HoldExtendedMs = &f
		}
	}
	return r, true
}

// autonextRow is one computed row; it is also the --json shape.
type autonextRow struct {
	SID       string  `json:"sid"`
	State     string  `json:"state"`
	TickAgeS  *int64  `json:"tick_age_s"`
	Health    string  `json:"health"`
	Window    string  `json:"window"`
	ExpiresAt *string `json:"expires_at"`
	Source    string  `json:"source"` // json, tmp or none (file unreadable)
	TickAge   string  `json:"-"`
}

var pacific = func() *time.Location {
	l, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.FixedZone("PST", -8*3600)
	}
	return l
}()

func pacificTime(t, now time.Time) string {
	lt := t.In(pacific)
	s := lt.Format("3:04 PM MST")
	if lt.Format("2006-01-02") != now.In(pacific).Format("2006-01-02") {
		s = lt.Format("Jan 2") + " " + s
	}
	return s
}

// computeRow applies the health rule. Order: an unreadable file or expiry is
// UNKNOWN; a passed expiry is EXPIRED; a missing last_tick_at is UNKNOWN (never
// STALL, never OK); STALL needs state armed or holding and a tick older than 3 minutes.
func computeRow(sid string, rec *autonextRecord, src string, now time.Time) autonextRow {
	row := autonextRow{SID: sid, State: unknown, Health: healthUnknown, Source: src, TickAge: unknown, Window: unknown}
	if rec == nil {
		return row
	}
	row.State = qs(rec.State)
	exp, expOK := parseTS(rec.ExpiresAt)
	tick, tickOK := parseTS(rec.LastTickAt)
	if tickOK {
		a := now.Sub(tick)
		if a < 0 {
			a = 0
		}
		s := int64(a / time.Second)
		row.TickAgeS = &s
		row.TickAge = a.Round(time.Second).String()
	}
	if expOK {
		e := exp.UTC().Format(time.RFC3339Nano)
		row.ExpiresAt = &e
		row.Window = row.State + " until " + pacificTime(exp, now)
		if rec.HoldExtendedMs != nil && *rec.HoldExtendedMs > 0 {
			row.Window += fmt.Sprintf(" +%dm hold", int64(*rec.HoldExtendedMs+59999)/60000)
		}
	}
	switch {
	case !expOK:
		row.Health = healthUnknown
	case !now.Before(exp):
		row.Health = healthExpired
	case !tickOK:
		row.Health = healthUnknown
	case (rec.State == "armed" || rec.State == "holding") && now.Sub(tick) > stallAfter:
		row.Health = healthStall
	default:
		row.Health = healthOK
	}
	return row
}

type autonextView struct {
	dir  string
	rows []autonextRow
	byID map[string]autonextRow
	err  error
}

func (c *cli) resolveAutonextDir() string {
	if c.autonextDir != "" {
		return c.autonextDir
	}
	if v := strings.TrimSpace(c.getenv(envAutonextDir)); v != "" {
		return v
	}
	if h := strings.TrimSpace(c.getenv("HOME")); h != "" {
		return filepath.Join(h, defaultAutonextRel)
	}
	return ""
}

// readAutonext reads every <sid>.json (falling back to <sid>.json.tmp when the
// first is missing or unparsable). A directory that cannot be listed leaves err set
// and no rows: the caller shows UNKNOWN or a blank, never an empty-and-fine view.
func (c *cli) readAutonext() autonextView {
	v := autonextView{dir: c.resolveAutonextDir(), byID: map[string]autonextRow{}}
	if v.dir == "" {
		v.err = fmt.Errorf("no auto-next directory (set --autonext-dir or %s)", envAutonextDir)
		return v
	}
	ents, err := os.ReadDir(v.dir)
	if err != nil {
		v.err = err
		return v
	}
	seen := map[string]bool{}
	var sids []string
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		stem := strings.TrimSuffix(strings.TrimSuffix(n, ".tmp"), ".json")
		if stem == n || stem == "" || (strings.HasSuffix(n, ".tmp") && !strings.HasSuffix(n, ".json.tmp")) {
			continue
		}
		if !seen[stem] {
			seen[stem] = true
			sids = append(sids, stem)
		}
	}
	sort.Strings(sids)
	now := c.now()
	for _, sid := range sids {
		var rec *autonextRecord
		src := "none"
		for _, cand := range []struct{ suffix, name string }{{".json", "json"}, {".json.tmp", "tmp"}} {
			b, err := readCapped(filepath.Join(v.dir, sid+cand.suffix))
			if err != nil {
				continue
			}
			if r, ok := parseAutonext(b); ok {
				rec, src = r, cand.name
				break
			}
		}
		r := computeRow(sid, rec, src, now)
		v.rows = append(v.rows, r)
		v.byID[sid] = r
	}
	return v
}

func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxRecordBytes {
		return nil, fmt.Errorf("record too large")
	}
	return b, nil
}

func cmdAutonext(c *cli, args []string) error {
	fs := newFlagSet("autonext", c.stderr)
	c.globalFlags(fs)
	all := fs.Bool("all", false, "also show expired rows")
	pos, _, _, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("autonext takes no arguments")
	}
	if c.grpc {
		return usageErr("--grpc is not supported for verb \"autonext\" (supported: healthz, hosts, placements, placement, run)")
	}
	v := c.readAutonext()
	if v.err != nil {
		return &exitErr{code: exitUnknown, msg: "fcp: UNKNOWN: cannot read the auto-next directory: " + v.err.Error()}
	}
	var shown []autonextRow
	for _, r := range v.rows {
		if *all || r.Health != healthExpired {
			shown = append(shown, r)
		}
	}
	if shown == nil {
		shown = []autonextRow{}
	}
	if c.json {
		b, _ := json.MarshalIndent(map[string]any{
			"schema": "fcp.autonext.v1", "host_local": true, "dir": v.dir,
			"generated_at": c.now().UTC().Format(time.RFC3339), "rows": shown,
		}, "", "  ")
		_, _ = fmt.Fprintln(c.stdout, string(b))
		return nil
	}
	_, _ = fmt.Fprintf(c.stdout, "auto-next state files on THIS host only (%s)\n", clean(v.dir))
	tw := table(c.stdout)
	row(tw, "SID", "STATE", "TICK_AGE", "HEALTH", "WINDOW")
	for _, r := range shown {
		sid := r.SID
		if rs := []rune(sid); len(rs) > 8 {
			sid = string(rs[:8])
		}
		row(tw, sid, r.State, r.TickAge, r.Health, r.Window)
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintf(c.stdout, "%d shown of %d files (UNKNOWN is not OK: last_tick_at is missing from older records)\n", len(shown), len(v.rows))
	return nil
}
