// Package evidence appends one redacted JSON line per placement state to a
// per-day log. Lines are never rewritten.
package evidence

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

const redacted = "<redacted>"

// Log appends to placement-YYYYMMDD.log files under Dir.
type Log struct {
	Dir string
	Now func() time.Time
}

type line struct {
	At        string          `json:"at"`
	Placement model.Placement `json:"placement"`
}

func (l *Log) now() time.Time {
	if l.Now == nil {
		return time.Time{}
	}
	return l.Now().UTC()
}

func (l *Log) path(day time.Time) string {
	return l.pathFor("placement", day)
}

func (l *Log) pathFor(kind string, day time.Time) string {
	return filepath.Join(l.Dir, kind+"-"+day.UTC().Format("20060102")+".log")
}

// redact returns a copy of p with Env values and the agent's appended K=V
// list (after the "env" element of Launch.Argv) masked. Cmd is kept.
func redact(p model.Placement) model.Placement {
	if p.Request.Env != nil {
		env := make(map[string]string, len(p.Request.Env))
		for k := range p.Request.Env {
			env[k] = redacted
		}
		p.Request.Env = env
	}
	if p.Launch != nil {
		lr := *p.Launch
		lr.Argv = redactArgv(lr.Argv)
		lr.SliceArgv = append([]string(nil), lr.SliceArgv...)
		p.Launch = &lr
	}
	return p
}

func redactArgv(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	seenEnv := false
	for i, a := range out {
		if !seenEnv {
			if a == "env" {
				seenEnv = true
			}
			continue
		}
		if k, _, ok := strings.Cut(a, "="); ok {
			out[i] = k + "=" + redacted
		}
	}
	return out
}

// Append writes one line for p. It never rewrites an existing line.
func (l *Log) Append(p model.Placement) error {
	now := l.now()
	b, err := json.Marshal(line{At: now.Format(time.RFC3339Nano), Placement: redact(p)})
	if err != nil {
		return fmt.Errorf("evidence: marshal %s: %w", p.PlacementID, err)
	}
	return l.write(l.path(now), b)
}

// kindPattern is the only shape of event kind AppendEvent will put in a file name.
var kindPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)

// AppendEvent writes one {"at": ..., "event": v} line to <kind>-YYYYMMDD.log
// under Dir (UTC date, like placement files). The caller owns the content of v
// and must not put a secret in it; nothing here redacts it.
func (l *Log) AppendEvent(kind string, v any) error {
	if !kindPattern.MatchString(kind) || kind == "placement" {
		return fmt.Errorf("evidence: event kind %q is not allowed", kind)
	}
	now := l.now()
	b, err := json.Marshal(struct {
		At    string `json:"at"`
		Event any    `json:"event"`
	}{At: now.Format(time.RFC3339Nano), Event: v})
	if err != nil {
		return fmt.Errorf("evidence: marshal %s event: %w", kind, err)
	}
	return l.write(l.pathFor(kind, now), b)
}

// write appends b and a newline to path, creating Dir and the file as needed.
func (l *Log) write(path string, b []byte) error {
	if err := os.MkdirAll(l.Dir, 0o755); err != nil {
		return fmt.Errorf("evidence: mkdir %s: %w", l.Dir, err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("evidence: open: %w", err)
	}
	b = append(b, '\n')
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("evidence: write: %w", err)
	}
	return f.Close()
}

// Count returns the number of lines in day's file; 0 when it is absent.
func (l *Log) Count(day time.Time) (int, error) {
	b, err := os.ReadFile(l.path(day))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("evidence: read: %w", err)
	}
	return bytes.Count(b, []byte{'\n'}), nil
}
