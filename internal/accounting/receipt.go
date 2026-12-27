package accounting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	ExitSchema   = "fleet.job-exit.v1"
	ReceiptBatch = 64
)

var placementIdentity = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{3,63}$`)

type ExitReceipt struct {
	Schema       string    `json:"schema"`
	PlacementID  string    `json:"placement_id"`
	Unit         string    `json:"unit"`
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at"`
	ExitCode     int       `json:"exit_code"`
	ArtifactURL  *string   `json:"artifact_url"`
	CPUSeconds   *float64  `json:"cpu_s"`
	PeakRSSBytes *int64    `json:"peak_rss_bytes"`
	IOBytes      *int64    `json:"io_bytes"`
	// Gate (additive) is set only for a gate job; omitted otherwise, so a
	// receipt of any other job is byte-identical to before.
	Gate *Gate `json:"gate,omitempty"`
	// Signal (additive) is the signal the job's command died of ("SIGHUP",
	// "SIGTERM", ...), written once by job-exec; empty when the command exited
	// on its own, so its exit code (even 129) is its own. Part of the fenced
	// core, and omitted when empty so older receipts are byte-identical.
	Signal string `json:"signal,omitempty"`
	// ScopeResult (additive) is systemd's Result of the job's scope when the
	// agent sent the receipt while the scope was listed failed ("timeout" =
	// RuntimeMaxSec, i.e. max_runtime_s; "oom-kill"). It is an observation at
	// send time, not part of the fenced core, like the usage counters.
	ScopeResult string `json:"scope_result,omitempty"`
}

var (
	signalName  = regexp.MustCompile(`^(SIG[A-Z0-9]{2,8})?$`)
	scopeResult = regexp.MustCompile(`^[a-z0-9-]{0,32}$`)
)

func ValidateArtifactURL(value *string) error {
	if value == nil {
		return nil
	}
	u, err := url.Parse(*value)
	if err != nil || len(*value) > 2048 || (u.Scheme != "https" && u.Scheme != "s3") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("artifact URL must be unsigned https or s3")
	}
	return nil
}

func (r ExitReceipt) Validate() error {
	if r.Schema != ExitSchema || !placementIdentity.MatchString(r.PlacementID) || r.Unit != "job-"+r.PlacementID+".scope" {
		return errors.New("exit receipt identity mismatch")
	}
	if r.StartedAt.IsZero() || r.EndedAt.IsZero() || r.EndedAt.Before(r.StartedAt) || r.ExitCode < 0 || r.ExitCode > 255 {
		return errors.New("invalid job exit status or time")
	}
	if r.CPUSeconds != nil && (*r.CPUSeconds < 0 || math.IsNaN(*r.CPUSeconds) || math.IsInf(*r.CPUSeconds, 0)) || r.PeakRSSBytes != nil && *r.PeakRSSBytes < 0 || r.IOBytes != nil && *r.IOBytes < 0 {
		return errors.New("invalid exit counters")
	}
	if !signalName.MatchString(r.Signal) || !scopeResult.MatchString(r.ScopeResult) {
		return errors.New("invalid exit signal or scope result")
	}
	if err := r.Gate.Validate(); err != nil {
		return err
	}
	return ValidateArtifactURL(r.ArtifactURL)
}

// WriteReceipt durably publishes a receipt without replacing a previous result.
// The spool contains only safe accounting fields, never command/output/env data.
func WriteReceipt(dir string, r ExitReceipt) error {
	if err := r.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".receipt-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	path := filepath.Join(dir, r.PlacementID+".json")
	if err = os.Link(f.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		old, e := readReceiptFile(path)
		if e != nil {
			return e
		}
		prior, _ := json.Marshal(old)
		if !bytes.Equal(prior, b) {
			return errors.New("conflicting job exit receipt")
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readReceiptFile(path string) (ExitReceipt, error) {
	var r ExitReceipt
	info, err := os.Lstat(path)
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16384 {
		return r, errors.New("invalid receipt file")
	}
	f, err := os.Open(path)
	if err != nil {
		return r, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 16385))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&r); err != nil {
		return r, errors.New("invalid receipt JSON")
	}
	if err = dec.Decode(new(any)); err != io.EOF {
		return r, errors.New("extra receipt data")
	}
	return r, r.Validate()
}

// ReadReceipts is bounded per heartbeat. Successfully acknowledged receipts must
// be removed by the caller, so older files cannot starve later arrivals.
func ReadReceipts(dir string) ([]ExitReceipt, error) {
	f, err := os.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(ReceiptBatch)
	if err != nil && err != io.EOF {
		return nil, err
	}
	out := []ExitReceipt{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		r, err := readReceiptFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read job receipt: %w", err)
		}
		if e.Name() != r.PlacementID+".json" {
			return nil, errors.New("receipt filename mismatch")
		}
		out = append(out, r)
	}
	return out, nil
}
