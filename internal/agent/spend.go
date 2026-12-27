package agent

// Provider spend collector. A placement launched with a
// spend_binding gets a per-placement binding record and a report file path
// under the agent state dir. The job writes the provider's own native output to
// that path (exported to the child as FLEET_SPEND_REPORT); the daemon projects
// it through accounting.Project, the same importer the controller runs, and
// submits it to POST /v1/hosts/{hid}/spend.
//
// Nothing here reads an auth file, an environment value or a prompt. The report
// file is the job's own output, opened without following symlinks, and only the
// last matching provider result is decoded; the raw file is never sent or kept.
// A missing, unmatched or dollar-less report submits nothing: UNKNOWN stays null.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/accounting"
)

const (
	// SpendReportEnv names the file the job writes its native provider report to.
	SpendReportEnv = "FLEET_SPEND_REPORT"
	// SpendEvery is the non-final submit cadence while the scope is running.
	SpendEvery = 15 * time.Minute

	SchemaSpendBinding = "fleet.spend-binding.v1"
	SchemaSpendSent    = "fleet.spend-sent.v1"

	spendDir        = "spend"
	bindingSuffix   = ".binding.json"
	sentSuffix      = ".sent.json"
	reportSuffix    = ".report"
	spendRetain     = 7 * 24 * time.Hour // finished or unresolved placements are forgotten after this
	spendTailBytes  = 64 << 20           // only the tail of a long stream-json log is scanned
	spendLineBuffer = 64 << 10
)

// SpendRecord is written at launch, before the scope exists. It carries
// identity only: no command, environment or path from the request.
type SpendRecord struct {
	Schema      string             `json:"schema"`
	PlacementID string             `json:"placement_id"`
	Kind        string             `json:"kind"`
	Unit        string             `json:"unit"`
	Slice       string             `json:"slice"`
	Binding     accounting.Binding `json:"binding"`
	CreatedAt   time.Time          `json:"created_at"`
}

// spendSent records the last accepted submission so a restart never repeats it.
type spendSent struct {
	Schema     string    `json:"schema"`
	ObservedAt time.Time `json:"observed_at"`
	Digest     string    `json:"digest"` // sha256[:16] of the projected native object
	Final      bool      `json:"final"`
	SentAt     time.Time `json:"sent_at"`
}

// SpendReportPath is where the job's native provider report for one placement lives.
func SpendReportPath(stateDir, placementID string) string {
	return filepath.Join(stateDir, spendDir, placementID+reportSuffix)
}

func spendFile(stateDir, id, suffix string) string {
	return filepath.Join(stateDir, spendDir, id+suffix)
}

func writeFileAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".spend.tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(append(b, '\n'))
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(name)
		return errors.Join(werr, cerr)
	}
	if err := os.Chmod(name, 0o600); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// RegisterSpend records a launched placement's binding. It is idempotent for an
// identical binding and refuses to rebind a placement to another session.
func RegisterSpend(stateDir string, s LaunchSpec, now time.Time) error {
	if s.SpendBinding == nil {
		return nil
	}
	if !filepath.IsAbs(stateDir) {
		return errors.New("spend state dir must be absolute")
	}
	if !placementRe.MatchString(s.PlacementID) {
		return errors.New("invalid placement id")
	}
	if err := s.SpendBinding.Validate(); err != nil {
		return err
	}
	path := spendFile(stateDir, s.PlacementID, bindingSuffix)
	if prev, err := loadSpendRecord(path, s.PlacementID); err == nil {
		if prev.Binding != *s.SpendBinding {
			return errors.New("placement already bound to a different provider session")
		}
		return nil
	}
	return writeFileAtomic(path, SpendRecord{
		Schema: SchemaSpendBinding, PlacementID: s.PlacementID, Kind: s.Kind, Unit: s.Unit(),
		Slice: s.PlacementSlice(), Binding: *s.SpendBinding, CreatedAt: now.UTC(),
	})
}

func loadSpendRecord(path, wantID string) (SpendRecord, error) {
	var r SpendRecord
	b, err := os.ReadFile(path)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	spec := LaunchSpec{Kind: r.Kind, PlacementID: r.PlacementID, Slice: ""}
	if r.Schema != SchemaSpendBinding || r.PlacementID != wantID || !placementRe.MatchString(r.PlacementID) ||
		(r.Kind != KindAgent && r.Kind != KindJob) || r.Unit != spec.Unit() || r.Binding.Validate() != nil ||
		!strings.HasSuffix(r.Slice, ".slice") || strings.HasPrefix(r.Slice, "-") || strings.ContainsAny(r.Slice, " \t\n/") {
		return r, errors.New("invalid spend record")
	}
	return r, nil
}

func loadSpendSent(path string) (spendSent, bool) {
	var s spendSent
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &s) != nil || s.Schema != SchemaSpendSent {
		return spendSent{}, false
	}
	return s, true
}

// ReadSpendReport scans a job-written report file and returns the LAST native
// object that carries the bound identity (Claude type=result with the bound
// session_id; Codex threadUsage with the bound threadId), plus the file's
// modification time as the observation time. found is false when nothing
// matched. A truncated or foreign line is skipped, never an error. The raw file
// is not retained. The path is opened without following a symlink.
func ReadSpendReport(path string, b accounting.Binding) (native []byte, observed time.Time, found bool, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, time.Time{}, false, nil
		}
		return nil, time.Time{}, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, time.Time{}, false, errors.New("spend report is not a regular file")
	}
	observed = fi.ModTime().UTC()
	skipFirst := false
	if fi.Size() > spendTailBytes {
		if _, err := f.Seek(fi.Size()-spendTailBytes, io.SeekStart); err != nil {
			return nil, time.Time{}, false, err
		}
		skipFirst = true // starts mid-line
	}
	rd := bufio.NewReaderSize(f, spendLineBuffer)
	var whole []byte
	wholeOK := !skipFirst
	var line []byte
	overlong := false
	consider := func() {
		defer func() { line, overlong = line[:0], false }()
		if overlong {
			return
		}
		t := trimSpaceBytes(line)
		if len(t) == 0 {
			return
		}
		if wholeOK {
			if len(whole)+len(t)+1 > accounting.MaxReportBytes {
				wholeOK, whole = false, nil
			} else {
				whole = append(append(whole, t...), '\n')
			}
		}
		if t[0] != '{' {
			return
		}
		if r, perr := accounting.Project(b, t); perr == nil && r.Identified {
			native = append(native[:0], t...)
			found = true
		}
	}
	first := true
	for {
		part, isPrefix, rerr := rd.ReadLine()
		if rerr != nil {
			if rerr != io.EOF {
				return nil, time.Time{}, false, rerr
			}
			break // ReadLine already returned a final line that has no newline
		}
		if !overlong {
			if len(line)+len(part) > accounting.MaxReportBytes {
				overlong = true
			} else {
				line = append(line, part...)
			}
		}
		if isPrefix {
			continue
		}
		if first && skipFirst {
			line, overlong = line[:0], false // the tail window began mid-line
		} else {
			consider()
		}
		first = false
	}
	// A pretty-printed single document (Codex account/usage/read) has no matching
	// line; accept the whole file when it projects as exactly one document.
	if !found && wholeOK && len(whole) > 0 {
		t := trimSpaceBytes(whole)
		if r, perr := accounting.Project(b, t); perr == nil && r.Identified {
			native = append([]byte(nil), t...)
			found = true
		}
	}
	return native, observed, found, nil
}

func trimSpaceBytes(b []byte) []byte {
	i, j := 0, len(b)
	for i < j && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	for j > i && (b[j-1] == ' ' || b[j-1] == '\t' || b[j-1] == '\r' || b[j-1] == '\n') {
		j--
	}
	return b[i:j]
}

// sliceBusy reports whether a placement slice still holds tasks. A tmux pane
// can outlive the launch scope, so "scope absent" alone is not "work finished".
// A slice systemd no longer knows holds nothing. Anything unreadable is an error
// (unknown), never "idle".
func sliceBusy(ctx context.Context, r Runner, slice string) (bool, error) {
	out, err := r.Run(ctx, "systemctl", "--user", "show", slice, "-p", "Id,LoadState,TasksCurrent")
	if err != nil {
		return false, err
	}
	props := map[string]string{}
	for _, ln := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok {
			props[k] = v
		}
	}
	if props["LoadState"] == "not-found" {
		return false, nil
	}
	if props["Id"] != slice {
		return false, errors.New("slice identity mismatch")
	}
	n, perr := strconv.ParseUint(props["TasksCurrent"], 10, 64)
	if perr != nil {
		return false, errors.New("slice tasks unknown")
	}
	return n > 0, nil
}

// SpendTick is the outcome of one collector pass.
type SpendTick struct {
	Bound     int // binding records seen
	Submitted int
	Final     int // of Submitted, how many were final
}

func digestOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// TickSpend submits provider spend for every bound placement. A scope that is
// still present (or whose placement slice still holds tasks) gets a non-final
// reading at most once per distinct report; once the scope and slice are idle
// the last report is submitted once with final=true. A submit that is not
// acknowledged is retried on the next pass; an acknowledged one is recorded so a
// restart repeats nothing. No unit list or no report means no submit.
func (a *Agent) TickSpend(ctx context.Context) (SpendTick, error) {
	var tick SpendTick
	if a.Client == nil {
		return tick, nil
	}
	matches, err := filepath.Glob(filepath.Join(a.StateDir, spendDir, "*"+bindingSuffix))
	if err != nil || len(matches) == 0 {
		return tick, err
	}
	units, err := ListUnits(ctx, a.Runner)
	if err != nil {
		return tick, err
	}
	live := map[string]UnitState{}
	for _, u := range units {
		live[u.Unit] = u
	}
	now := a.now().UTC()
	var firstErr error
	note := func(id string, err error) {
		if firstErr == nil {
			firstErr = fmt.Errorf("spend %s: %w", id, err)
		}
		a.logSpend(id, "error: "+err.Error())
	}
	for _, m := range matches {
		id := strings.TrimSuffix(filepath.Base(m), bindingSuffix)
		rec, err := loadSpendRecord(m, id)
		if err != nil {
			note(id, err)
			continue
		}
		tick.Bound++
		sentPath := spendFile(a.StateDir, id, sentSuffix)
		sent, haveSent := loadSpendSent(sentPath)
		if haveSent && sent.Final {
			if now.Sub(sent.SentAt) > spendRetain {
				a.forgetSpend(id)
			}
			continue
		}
		final := false
		if u, present := live[rec.Unit]; present {
			if u.Foreign {
				continue // not ours: unknown, never final
			}
		} else {
			busy, berr := sliceBusy(ctx, a.Runner, rec.Slice)
			if berr != nil {
				note(id, berr)
				continue
			}
			final = !busy
		}
		native, observed, found, rerr := ReadSpendReport(spendFile(a.StateDir, id, reportSuffix), rec.Binding)
		if rerr != nil {
			note(id, rerr)
			continue
		}
		if !found {
			if final && now.Sub(rec.CreatedAt) > spendRetain {
				a.logSpend(id, "no provider report; spend stays UNKNOWN; record dropped")
				a.forgetSpend(id)
			}
			continue
		}
		if reading, perr := accounting.Project(rec.Binding, native); perr != nil || reading.USD == nil {
			continue // identified but no dollars: UNKNOWN, never zero
		}
		if observed.After(now) {
			observed = now
		}
		digest := digestOf(native)
		if haveSent && sent.Digest == digest && sent.ObservedAt.Equal(observed) && sent.Final == final {
			continue
		}
		report := accounting.Report{Final: final, Binding: rec.Binding, PlacementID: id, ObservedAt: observed, Native: native}
		if err := a.Client.PostSpend(ctx, a.Hid, report); err != nil {
			note(id, err)
			continue
		}
		if err := writeFileAtomic(sentPath, spendSent{Schema: SchemaSpendSent, ObservedAt: observed, Digest: digest, Final: final, SentAt: now}); err != nil {
			note(id, err)
		}
		tick.Submitted++
		if final {
			tick.Final++
		}
		a.logSpend(id, fmt.Sprintf("submitted final=%t", final))
	}
	return tick, firstErr
}

func (a *Agent) forgetSpend(id string) {
	for _, suffix := range []string{bindingSuffix, sentSuffix, reportSuffix} {
		os.Remove(spendFile(a.StateDir, id, suffix))
	}
}

func (a *Agent) logSpend(id, msg string) {
	if a.Log != nil {
		a.logMu.Lock()
		defer a.logMu.Unlock()
		fmt.Fprintf(a.Log, "spend %s %s\n", id, msg)
	}
}
