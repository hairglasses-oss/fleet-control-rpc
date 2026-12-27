package api

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Receipt file names, written beside the live store by
// deploy/fleet-controller/backup-controller-db.sh (backup-latest.json) and
// restore-drill.sh --boot (backup-drill-latest.json).
const (
	BackupReceiptFile = "backup-latest.json"
	DrillReceiptFile  = "backup-drill-latest.json"
)

// Freshness limits: the hourly backup is stale after two missed runs, the weekly
// drill after one missed run plus a day.
const (
	backupFreshFor = 2 * time.Hour
	drillFreshFor  = 8 * 24 * time.Hour
)

// receiptSkew is how far ahead of the controller clock a receipt time may be
// before the receipt is called invalid (two hosts, one NTP error apart).
const receiptSkew = 5 * time.Minute

// maxReceiptBytes bounds the read: a receipt is a few hundred bytes.
const maxReceiptBytes = 64 << 10

// States of a store-backup receipt block.
const (
	receiptObserved = "observed"
	receiptAbsent   = "absent"
	receiptError    = "error"
)

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// receiptCommon is state, age and staleness shared by both blocks. AgeS is null
// unless state is observed: an absent or unreadable receipt is never age 0.
// Stale is true when observed and older than its limit, and also when the
// receipt is absent or unreadable (no verified copy is at least as bad as an
// old one); read state to tell the cases apart.
type receiptCommon struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	AgeS  *int64 `json:"age_s"`
	Stale bool   `json:"stale"`
}

// backupView is the newest verified backup (backup-latest.json). Every receipt
// field is null unless state is observed.
type backupView struct {
	receiptCommon
	Generation *string    `json:"generation"`
	SHA256     *string    `json:"sha256"`
	Bytes      *int64     `json:"bytes"`
	CreatedAt  *time.Time `json:"created_at"`
	Integrity  *string    `json:"integrity"`
	Uploaded   *bool      `json:"uploaded"`
	Offhost    *string    `json:"offhost"`
}

// drillView is the newest passing boot drill (backup-drill-latest.json).
type drillView struct {
	receiptCommon
	Generation     *string    `json:"generation"`
	SHA256         *string    `json:"sha256"`
	DrilledAt      *time.Time `json:"drilled_at"`
	Boot           *bool      `json:"boot"`
	TablesCompared *int       `json:"tables_compared"`
	Hosts          *int       `json:"hosts"`
	BinarySHA256   *string    `json:"binary_sha256"`
}

// storeBackupView is GET /v1/fleet's store_backup. Both blocks are null only
// when the controller was started with no receipt directory (nothing known).
type storeBackupView struct {
	Backup *backupView `json:"backup"`
	Drill  *drillView  `json:"drill"`
}

// readReceipt reads one receipt file into raw JSON. found is false when the
// file does not exist; any other failure is an error text for the block.
func readReceipt(path string) (raw []byte, found bool, errText string) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, ""
		}
		return nil, true, "unreadable: " + reasonOf(err)
	}
	if !fi.Mode().IsRegular() {
		return nil, true, "unreadable: not a regular file"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, true, "unreadable: " + reasonOf(err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxReceiptBytes+1))
	if err != nil {
		return nil, true, "unreadable: " + reasonOf(err)
	}
	if len(b) > maxReceiptBytes {
		return nil, true, "invalid: receipt larger than 64 KiB"
	}
	return b, true, ""
}

// reasonOf returns the OS reason without the path.
func reasonOf(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// ageOf validates a receipt time against now: a time further ahead than the
// skew is invalid. A time inside the skew reads as age 0.
func ageOf(at, now time.Time) (int64, string) {
	d := now.Sub(at)
	if d < -receiptSkew {
		return 0, "invalid: timestamp is in the future"
	}
	if d < 0 {
		d = 0
	}
	return int64(d / time.Second), ""
}

func badBlock(c *receiptCommon, state, text string) {
	c.State, c.Error, c.AgeS, c.Stale = state, text, nil, true
}

// backupOf renders backup-latest.json from dir at now.
func backupOf(dir string, now time.Time) *backupView {
	v := &backupView{}
	raw, found, et := readReceipt(filepath.Join(dir, BackupReceiptFile))
	switch {
	case et != "":
		badBlock(&v.receiptCommon, receiptError, et)
		return v
	case !found:
		badBlock(&v.receiptCommon, receiptAbsent, "")
		return v
	}
	var in struct {
		Schema     *int       `json:"schema"`
		Generation *string    `json:"generation"`
		SHA256     *string    `json:"sha256"`
		Bytes      *int64     `json:"bytes"`
		CreatedAt  *time.Time `json:"created_at"`
		Integrity  *string    `json:"integrity"`
		Uploaded   *bool      `json:"uploaded"`
		Offhost    *string    `json:"offhost"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		badBlock(&v.receiptCommon, receiptError, "invalid: "+reasonOf(err))
		return v
	}
	switch {
	case in.Schema == nil || *in.Schema != 1:
		badBlock(&v.receiptCommon, receiptError, "invalid: schema is not 1")
	case in.Generation == nil || strings.TrimSpace(*in.Generation) == "":
		badBlock(&v.receiptCommon, receiptError, "invalid: generation missing")
	case in.SHA256 == nil || !sha256Re.MatchString(*in.SHA256):
		badBlock(&v.receiptCommon, receiptError, "invalid: sha256 is not 64 hex")
	case in.Bytes == nil || *in.Bytes <= 0:
		badBlock(&v.receiptCommon, receiptError, "invalid: bytes missing or not positive")
	case in.CreatedAt == nil:
		badBlock(&v.receiptCommon, receiptError, "invalid: created_at missing")
	case in.Integrity == nil || *in.Integrity != "ok":
		badBlock(&v.receiptCommon, receiptError, "invalid: integrity is not ok")
	case in.Uploaded == nil || !*in.Uploaded:
		badBlock(&v.receiptCommon, receiptError, "invalid: uploaded is not true")
	default:
		age, bad := ageOf(*in.CreatedAt, now)
		if bad != "" {
			badBlock(&v.receiptCommon, receiptError, bad)
			return v
		}
		at := in.CreatedAt.UTC()
		v.State, v.AgeS, v.Stale = receiptObserved, &age, now.Sub(at) > backupFreshFor
		v.Generation, v.SHA256, v.Bytes, v.CreatedAt = in.Generation, in.SHA256, in.Bytes, &at
		v.Integrity, v.Uploaded, v.Offhost = in.Integrity, in.Uploaded, in.Offhost
	}
	return v
}

// drillOf renders backup-drill-latest.json from dir at now.
func drillOf(dir string, now time.Time) *drillView {
	v := &drillView{}
	raw, found, et := readReceipt(filepath.Join(dir, DrillReceiptFile))
	switch {
	case et != "":
		badBlock(&v.receiptCommon, receiptError, et)
		return v
	case !found:
		badBlock(&v.receiptCommon, receiptAbsent, "")
		return v
	}
	var in struct {
		Schema         *int       `json:"schema"`
		Generation     *string    `json:"generation"`
		SHA256         *string    `json:"sha256"`
		DrilledAt      *time.Time `json:"drilled_at"`
		Boot           *bool      `json:"boot"`
		TablesCompared *int       `json:"tables_compared"`
		Hosts          *int       `json:"hosts"`
		BinarySHA256   *string    `json:"binary_sha256"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		badBlock(&v.receiptCommon, receiptError, "invalid: "+reasonOf(err))
		return v
	}
	switch {
	case in.Schema == nil || *in.Schema != 1:
		badBlock(&v.receiptCommon, receiptError, "invalid: schema is not 1")
	case in.Generation == nil || strings.TrimSpace(*in.Generation) == "":
		badBlock(&v.receiptCommon, receiptError, "invalid: generation missing")
	case in.SHA256 == nil || !sha256Re.MatchString(*in.SHA256):
		badBlock(&v.receiptCommon, receiptError, "invalid: sha256 is not 64 hex")
	case in.DrilledAt == nil:
		badBlock(&v.receiptCommon, receiptError, "invalid: drilled_at missing")
	case in.Boot == nil || !*in.Boot:
		badBlock(&v.receiptCommon, receiptError, "invalid: boot is not true")
	case in.TablesCompared == nil || *in.TablesCompared <= 0:
		badBlock(&v.receiptCommon, receiptError, "invalid: tables_compared missing or not positive")
	case in.Hosts == nil || *in.Hosts < 0:
		badBlock(&v.receiptCommon, receiptError, "invalid: hosts missing or negative")
	case in.BinarySHA256 == nil || !sha256Re.MatchString(*in.BinarySHA256):
		badBlock(&v.receiptCommon, receiptError, "invalid: binary_sha256 is not 64 hex")
	default:
		age, bad := ageOf(*in.DrilledAt, now)
		if bad != "" {
			badBlock(&v.receiptCommon, receiptError, bad)
			return v
		}
		at := in.DrilledAt.UTC()
		v.State, v.AgeS, v.Stale = receiptObserved, &age, now.Sub(at) > drillFreshFor
		v.Generation, v.SHA256, v.DrilledAt, v.Boot = in.Generation, in.SHA256, &at, in.Boot
		v.TablesCompared, v.Hosts, v.BinarySHA256 = in.TablesCompared, in.Hosts, in.BinarySHA256
	}
	return v
}

// storeBackupFor renders both receipts. An empty dir (the controller was given
// no receipt directory) is null/null: nothing is known, not even absent.
func (s *Server) storeBackupFor(now time.Time) *storeBackupView {
	if s.BackupReceiptDir == "" {
		return &storeBackupView{}
	}
	return &storeBackupView{Backup: backupOf(s.BackupReceiptDir, now), Drill: drillOf(s.BackupReceiptDir, now)}
}
